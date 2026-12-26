package identity

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// OwnerTypes is what each owner sub-command puts in the transaction; a prepared transaction is checked
// against it (modea/owner_tx.py::`TYPES`).
var OwnerTypes = map[string]string{
	"create-miner": "/dendra.jobs.v1.MsgCreateMiner",
	"update-miner": "/dendra.jobs.v1.MsgUpdateMiner",
	"delete-miner": "/dendra.jobs.v1.MsgDeleteMiner",
}

// OwnerTxFile is where the unsigned transaction is kept in the keys volume (miner.py::OWNER_TX_FILE).
var OwnerTxFile = map[string]string{"create-miner": "owner-create-miner.json", "update-miner": "owner-update-miner.json"}

// GasAdjustment is the kit's gas margin (modea/dendrad_argv.py::GAS_ADJUSTMENT).
const GasAdjustment = 1.6

// The owner mode's pauses (miner.py::OWNER_POLL_S, OWNER_REPRINT_S, their defaults).
const (
	OwnerPoll    = 30 * time.Second
	OwnerReprint = 1800 * time.Second
)

// ownerRun is one `dendrad` call of the owner mode: no keyring is opened, nothing is signed.
func ownerRun(stdin string, args ...string) (int, string, string) {
	out, stderr, err := chaincli.Command(stdin, args...)
	if err == nil {
		return 0, out, stderr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return exit.ExitCode(), out, stderr
	}
	return 127, out, stderr + err.Error()
}

// FirstLine is the first non-empty line, skipping the build warnings some dendrad binaries print on every
// call (modea/owner_tx.py::first_line).
func FirstLine(texts ...string) string {
	for _, t := range texts {
		for _, ln := range strings.Split(t, "\n") {
			s := strings.TrimSpace(ln)
			if s != "" && !strings.HasPrefix(s, "WARNING: sonic") {
				if len(s) > 300 {
					s = s[:300]
				}
				return s
			}
		}
	}
	return ""
}

// OwnerTxArgv is `dendrad tx jobs <sub>` from the owner's address: a simulation draft or the unsigned
// transaction at gas; positionals after `--` (modea/owner_tx.py::tx_argv). Only the simulation needs a node.
func OwnerTxArgv(sub string, positionals []string, owner, chainID string, nodeFlags []string, dryRun bool, gas uint64, extra []string) []string {
	args := []string{"tx", "jobs", sub}
	args = append(args, extra...)
	args = append(args, "--from", owner, "--chain-id", chainID, "--output", "json")
	if dryRun {
		args = append(append(args, "--dry-run"), nodeFlags...)
	} else {
		args = append(args, "--generate-only", "--gas", strconv.FormatUint(gas, 10))
	}
	return append(append(args, "--"), positionals...)
}

// GasFromSimulation is the simulated gas times the kit's margin, plus one, or false when it was not read
// (modea/owner_tx.py::gas_from_simulation, modea/chain_answers.py::simulation_gas_used).
func GasFromSimulation(text string) (uint64, bool) {
	d, err := wire.Parse([]byte(text))
	if err != nil {
		return 0, false
	}
	info := wire.Obj(d["gas_info"])
	if info == nil {
		return 0, false
	}
	used, ok := wire.ZeroUint(info, "gas_used")
	if !ok {
		return 0, false
	}
	return uint64(float64(used)*GasAdjustment) + 1, true
}

var digitsOnly = regexp.MustCompile(`^[0-9]+$`)

// OwnerAccount is (account_number, sequence) of an account the chain knows (modea/owner_tx.py::account).
// Inside an answer that was read and names this address an absent number is 0.
func OwnerAccount(address string, nodeFlags []string) (string, string, error) {
	rc, out, stderr := ownerRun("", append([]string{"query", "auth", "account", address, "--output", "json"}, nodeFlags...)...)
	if rc != 0 {
		if strings.Contains(out+stderr, "NotFound") {
			return "", "", fmt.Errorf("the chain knows no account %s yet: it has to receive funds before it can sign", address)
		}
		said := FirstLine(stderr, out)
		if said == "" {
			said = fmt.Sprintf("exit %d", rc)
		}
		return "", "", fmt.Errorf("the account %s could not be read: %s", address, said)
	}
	d, err := wire.Parse([]byte(out))
	var acct wire.Object
	if err == nil {
		acct = d
		if a, ok := d["account"]; ok {
			acct = wire.Obj(a)
		}
		for _, k := range []string{"value", "base_vesting_account", "base_account"} {
			if acct != nil {
				if inner := wire.Obj(acct[k]); inner != nil {
					acct = inner
				}
			}
		}
	}
	if acct == nil || !strings.EqualFold(pyStr(acct["address"]), address) {
		return "", "", fmt.Errorf("the answer for %s is not that account's record", address)
	}
	// Both are uint64 on the chain, and the SDK sets the top bit of every account number it draws
	// (x/auth/types/account_id.go::GenerateID): an int64 refuses every account born after genesis. A named
	// difference with the Python, whose int() also takes a sign, spaces, null or "" (read as 0), which the
	// binary never prints: those are refused here.
	an, ok1 := wire.ZeroUint(acct, "account_number")
	seq, ok2 := wire.ZeroUint(acct, "sequence")
	if !ok1 || !ok2 {
		return "", "", fmt.Errorf("the account %s carries an unreadable number or sequence", address)
	}
	return strconv.FormatUint(an, 10), strconv.FormatUint(seq, 10), nil
}

// CheckOwnerTx is "" when text is exactly one sub message from creator (about minerID when given), signed or
// unsigned as asked; otherwise why not (modea/owner_tx.py::check_tx).
func CheckOwnerTx(text, sub, creator, minerID string, signed bool) string {
	d, err := wire.Parse([]byte(text))
	if err != nil {
		return "not the JSON of a transaction"
	}
	var msgs []any
	if body := wire.Obj(d["body"]); body != nil {
		msgs, _ = body["messages"].([]any)
	}
	if len(msgs) != 1 || wire.Obj(msgs[0]) == nil {
		return fmt.Sprintf("%d message(s), exactly one expected", len(msgs))
	}
	m := wire.Obj(msgs[0])
	if m["@type"] != OwnerTypes[sub] {
		return fmt.Sprintf("a %v message, not %s", m["@type"], OwnerTypes[sub])
	}
	if !strings.EqualFold(pyStr(m["creator"]), creator) {
		return fmt.Sprintf("its signer is %v, not the owner %s", m["creator"], creator)
	}
	if minerID != "" && m["miner_id"] != minerID {
		return fmt.Sprintf("it is about the miner %v, not %s", m["miner_id"], minerID)
	}
	sigs, _ := d["signatures"].([]any)
	if signed && len(sigs) == 0 {
		return "it carries no signature"
	}
	if !signed && len(sigs) > 0 {
		return "it is already signed"
	}
	return ""
}

// OwnerPrepared is a prepared owner transaction (modea/owner_tx.py::prepare).
type OwnerPrepared struct {
	OK                      bool
	Why, ChainSaid          string
	Gas                     uint64
	Unsigned                string
	AccountNumber, Sequence string
	Generate                []string
}

// PrepareOwnerTx makes the three steps that need no key: the simulation of an unsigned draft from the
// owner's address, the unsigned transaction at that gas times the margin, the owner account's number and
// sequence. It signs nothing and sends nothing (modea/owner_tx.py::prepare).
func PrepareOwnerTx(sub string, positionals []string, owner, chainID string, nodeFlags, extra []string, minerID string) OwnerPrepared {
	if _, ok := OwnerTypes[sub]; !ok {
		return OwnerPrepared{Why: "not an owner transaction: " + sub}
	}
	produced := func(rc int, out, stderr string) string {
		if rc == 0 {
			return CheckOwnerTx(out, sub, owner, minerID, false)
		}
		if s := FirstLine(stderr, out); s != "" {
			return s
		}
		return fmt.Sprintf("exit %d", rc)
	}
	rc, draft, stderr := ownerRun("", OwnerTxArgv(sub, positionals, owner, chainID, nil, false, 0, extra)...)
	if why := produced(rc, draft, stderr); why != "" {
		return OwnerPrepared{Why: "the unsigned " + sub + " could not be produced: " + why}
	}
	sim := append([]string{"tx", "simulate", "-", "--from", owner, "--chain-id", chainID, "--dry-run", "--output", "json"}, nodeFlags...)
	rc, out, stderr := ownerRun(draft, sim...)
	gas, ok := uint64(0), false
	if rc == 0 {
		gas, ok = GasFromSimulation(out)
	}
	if !ok {
		said := FirstLine(stderr, out)
		if said == "" {
			said = fmt.Sprintf("exit %d, no gas estimate", rc)
		}
		return OwnerPrepared{Why: "the simulation of this " + sub + " was refused or could not be read", ChainSaid: said}
	}
	gen := OwnerTxArgv(sub, positionals, owner, chainID, nil, false, gas, extra)
	rc, out, stderr = ownerRun("", gen...)
	if why := produced(rc, out, stderr); why != "" {
		return OwnerPrepared{Why: "the unsigned " + sub + " could not be produced: " + why}
	}
	an, seq, err := OwnerAccount(owner, nodeFlags)
	if err != nil {
		return OwnerPrepared{Why: err.Error()}
	}
	return OwnerPrepared{OK: true, Gas: gas, Unsigned: strings.TrimSpace(out), AccountNumber: an, Sequence: seq, Generate: append([]string{"dendrad"}, gen...)}
}

// OwnerSignArgv is the sign command for the owner's machine, offline (modea/owner_tx.py::sign_argv).
func OwnerSignArgv(src, owner, chainID, accountNumber, sequence, dst string) []string {
	return []string{"dendrad", "tx", "sign", src, "--from", owner, "--chain-id", chainID, "--offline",
		"--account-number", accountNumber, "--sequence", sequence, "--output-document", dst}
}

// OwnerBroadcastArgv is the broadcast of the signed transaction, read on stdin (modea/owner_tx.py::broadcast_argv).
func OwnerBroadcastArgv(nodeFlags []string) []string {
	return append([]string{"dendrad", "tx", "broadcast", "-"}, nodeFlags...)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// Shell quotes argv as shlex.quote does (modea/owner_tx.py::shell).
func Shell(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		switch {
		case a == "":
			out[i] = "''"
		case shellSafe.MatchString(a):
			out[i] = a
		default:
			out[i] = "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// OwnerBlock is the printed procedure for one owner transaction, complete: no placeholder to fill in
// (miner.py::_owner_block). The first and last commands are typed on this miner's machine, so hostcmd writes
// them: they name this card's own container and run in PowerShell too. The image is distroless
// (docker/Dockerfile.miner-go): Docker copies the file out, there is no cat to exec.
func OwnerBlock(keydir, sub string, p OwnerPrepared, owner, chainID, hostName, title string, nodeFlags []string) string {
	here := hostcmd.Here()
	signed := strings.ReplaceAll(hostName, ".json", ".signed.json")
	copyOut := here.CopyOut(filepath.Join(keydir, OwnerTxFile[sub]), hostName)
	// The node's address may carry a character a shell reads, so its words are written for the command they enter
	// (hostcmd.Words): on Windows that command already stands between quotes.
	broadcast := here.Feed("tx broadcast - "+hostcmd.Words(nodeFlags), signed)
	return strings.Join([]string{
		"         " + title,
		"         1. copy out the unsigned " + sub + " this daemon prepared (nothing was signed or sent):",
		"              " + copyOut,
		"            (produced by: " + Shell(p.Generate) + ")",
		"         2. sign it on the machine that holds the owner key, offline (dendrad of the release binaries;",
		"            add the --keyring-backend / --keyring-dir of that machine's keyring):",
		"              " + Shell(OwnerSignArgv(hostName, owner, chainID, p.AccountNumber, p.Sequence, signed)),
		"         3. broadcast it from this host, through the miner's container, in the folder of the signed file:",
		"              " + broadcast,
	}, "\n")
}

// OwnerPrepare prepares one owner transaction, keeps the unsigned file in the keys volume (private, atomic)
// and returns the printed procedure, or why it could not be prepared (miner.py::owner_prepare).
//
// The owner's transaction pays its fee (G51): it is signed offline, so the price goes into the unsigned
// file, as `--gas-prices` over the simulated gas (the CLI rounds gas times price up, as the ante does). The
// chain never exempts it: an update-miner is not a work message, and a create-miner the owner signs names a
// miner id derived from the machine's key, not from the signer (x/jobs/keeper/free_work.go::freeWorkMiner).
// Outside the running testnet a price that is not declared is a refusal (chaincli.GasPrice).
func OwnerPrepare(c *chaincli.Chain, keydir, sub string, positionals []string, owner, mid string, extra []string) (bool, string) {
	price, err := chaincli.GasPrice(c.ChainID, os.Getenv(chaincli.GasPriceEnv))
	if err != nil {
		return false, "         the " + sub + " pays a fee and is not prepared: " + err.Error()
	}
	if price != "" {
		extra = append(append([]string{}, extra...), "--gas-prices", price)
	}
	p := PrepareOwnerTx(sub, positionals, owner, c.ChainID, c.NodeFlags(), extra, mid)
	if !p.OK {
		said := ""
		if p.ChainSaid != "" {
			said = "\n         the chain said: " + p.ChainSaid
		}
		return false, "         " + p.Why + said
	}
	if err := wire.PrivateWrite(filepath.Join(keydir, OwnerTxFile[sub]), []byte(p.Unsigned+"\n")); err != nil {
		return false, "         the unsigned " + sub + " could not be written: " + err.Error()
	}
	title := fmt.Sprintf("%s for %s, signed by the owner %s (gas %d, from a simulation the chain accepted):", sub, mid, owner, p.Gas)
	return true, OwnerBlock(keydir, sub, p, owner, c.ChainID, sub+".json", title, c.NodeFlags())
}

// OwnerWait is the owner mode's wait: the machine never sends create-miner; it prepares the registration
// or an update-miner, prints them, and mines once the chain records its operator key and any named payout
// (miner.py::owner_wait). The faucet step of the Python is not ported: the mainnet has no faucet.
type OwnerWait struct {
	Chain                 *chaincli.Chain
	KeyDir, ID, Addr      string
	Owner, EncPub, VRFPub string
	// Payout is the wallet the prepared create-miner writes as payout_address (--payout-address): the setting wallet,
	// else the owner (run_verb.go::payoutOf). "" writes none, and the chain pays this machine's key.
	Payout string
	Role   string
	// PayoutNamed is true when the wallet setting names Payout. The owner, written when no wallet is named, goes into
	// the create-miner only: a record that already exists keeps the payout its owner chose, and no update-miner is
	// prepared to change it.
	PayoutNamed bool
	StakeMax    uint64
	Log         io.Writer

	printedAt, unreadSaidAt time.Time
	Prepared                *bool
}

// payoutFlags is --payout-address of the wallet, or nothing.
func (w *OwnerWait) payoutFlags() []string {
	if w.Payout == "" {
		return nil
	}
	return []string{"--payout-address", w.Payout}
}

// alignFlags is the --payout-address an update-miner of an existing record carries: the named wallet only.
func (w *OwnerWait) alignFlags() []string {
	if !w.PayoutNamed {
		return nil
	}
	return w.payoutFlags()
}

// OwnerPhase is the phase of the state document while the owner mode waits.
var OwnerPhase = map[string]string{RegistryPresent: "owner mode: operator mismatch", RegistryAbsent: "awaiting the owner's registration", RegistryUnread: "owner mode: registry unread"}

// Pass reads the record and says whether the operator and any explicitly named payout match.
func (w *OwnerWait) Pass(now time.Time) (bool, Registration, string) {
	r := Registry(w.Chain, w.ID)
	operatorMatches := strings.EqualFold(r.Operator, w.Addr)
	phase := OwnerPhase[r.State]
	if r.State == RegistryPresent && operatorMatches {
		if !w.PayoutNamed || strings.EqualFold(r.PayoutAddress, w.Payout) {
			if !strings.EqualFold(r.Creator, w.Owner) {
				logf(w.Log, "[daemon] INFO: %s is registered by %s, not by DENDRA_MINER_OWNER=%s. The chain decides who owns it: %s is the key that can delete it.", w.ID, r.Creator, w.Owner, r.Creator)
			}
			logf(w.Log, "[daemon] %s is registered by its owner %s and operated by this machine (%s): mining.", w.ID, r.Creator, w.Addr)
			logf(w.Log, "%s", PayeeLine(w.ID, r, w.Addr))
			return true, r, "registered"
		}
		phase = "owner mode: payout mismatch"
	}
	due := w.printedAt.IsZero() || now.Sub(w.printedAt) >= OwnerReprint
	unreadDue := w.unreadSaidAt.IsZero() || now.Sub(w.unreadSaidAt) >= OwnerReprint
	switch {
	case r.State == RegistryPresent && due:
		w.printedAt = now
		ok, text := OwnerPrepare(w.Chain, w.KeyDir, "update-miner", []string{w.ID, w.Addr, NoRegion, "0"}, w.Owner, w.ID, w.alignFlags())
		w.Prepared = &ok
		if operatorMatches {
			logf(w.Log, "[daemon] OWNER MODE -- the saved payout and the registered payout differ. Check the original wallet settings. Mining waits for the owner to confirm the payout. Check "+hostcmd.Miner("status --json")+" after signing.\n%s", text)
			break
		}
		operator := "different from this machine"
		if r.Operator == "" {
			operator = "missing"
		}
		logf(w.Log, "[daemon] OWNER MODE -- %s is registered, but its OPERATOR is %s. Mining is paused. Check "+hostcmd.Docker("volume ls")+" for a different volume. After the owner confirms this machine, verify with "+hostcmd.Miner("selftest --only C3")+".\n%s", w.ID, operator, text)
	case r.State == RegistryAbsent && due:
		minStake, read := w.minimumStake()
		stake, why := Stake(minStake, w.StakeMax)
		if !read {
			if unreadDue {
				w.unreadSaidAt = now
				logf(w.Log, "[daemon] OWNER MODE -- the role's minimum stake could not be read: the registration of %s is not prepared; read again in %.0f s. Check that the node is current with "+hostcmd.Miner("selftest --only C1,C2")+".", w.ID, OwnerPoll.Seconds())
			}
			break
		}
		if why != "" {
			if unreadDue {
				w.unreadSaidAt = now
				logf(w.Log, "[daemon] OWNER MODE -- the role's minimum stake is %d and stake_max is %d: no create-miner is prepared outside 0 < stake <= stake_max (%s). Check the requirement and cap with "+hostcmd.Miner("stake read")+". Review the saved cap before retrying.", minStake, w.StakeMax, why)
			}
			break
		}
		w.printedAt = now
		var extra []string
		if w.VRFPub != "" {
			extra = []string{"--vrf-pubkey", w.VRFPub}
		}
		extra = append(extra, w.payoutFlags()...)
		ok, text := OwnerPrepare(w.Chain, w.KeyDir, "create-miner", []string{w.ID, w.Addr, NoRegion, strconv.FormatInt(stake, 10), w.EncPub}, w.Owner, w.ID, extra)
		if b, ok := Balance(w.Chain, w.Addr); ok && b == 0 {
			logf(w.Log, "[daemon] this machine's key %s has no funds, so no account on chain: it cannot sign a commit until it receives some (any amount), by a transfer.", w.Addr)
		}
		if w.VRFPub == "" {
			text += "\n         Warning: prepared without a VRF key: this miner will\n         prove no availability until a key is anchored with rotate-miner-keys."
		}
		paid := "         operator : %s  (this machine's key: signs the commits, proofs and claims, and is paid)\n"
		if w.Payout != "" {
			paid = "         operator : %s  (this machine's key: signs the commits, proofs and claims)\n         paid     : " + w.Payout + "  (the payout_address this registration writes)\n"
		}
		logf(w.Log, "[daemon] OWNER MODE -- %s is registered by its owner, not by this machine.\n         owner    : %s  (pays the stake, alone updates or deletes the miner, gets the stake back)\n"+paid+"         This machine does not hold the owner key, so it does not send create-miner.\n%s\n         Mining waits for the chain to record the operator and any payout named in the settings.", w.ID, w.Owner, w.Addr, text)
		w.Prepared = &ok
	case r.State == RegistryUnread && unreadDue:
		w.unreadSaidAt = now
		logf(w.Log, "[daemon] OWNER MODE -- the registration of %s could not be read (%s); read again in %.0f s. Check the node and registration with "+hostcmd.Miner("selftest --only C3")+".", w.ID, r.Why, OwnerPoll.Seconds())
	}
	return false, r, phase
}

// Owner registrations bond the full role minimum. A judge-only machine has its own minimum.
func (w *OwnerWait) minimumStake() (int64, bool) {
	if w.Role != RoleJudge {
		return MinStake(w.Chain)
	}
	s, ok := ReadRoleStake(w.Chain, RoleJudge, 0)
	return int64(s.RoleMin), ok && s.RoleMin <= math.MaxInt64
}
