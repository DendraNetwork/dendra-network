package identity

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	kitwallet "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The owner's registration signed on the machine, in memory, so that no word and no key reaches a file: the
// daemon prepared the unsigned create-miner or update-miner in the keys volume (OwnerPrepare); `dendra-miner wallet
// sign` reads it, checks every field against the settings and the chain, adds the transfer that opens this machine's
// account when it has none, and shows the whole before a word is typed. Only then the words are read, the key derived,
// the transaction signed and sent, and the key cleared. Nothing of the wallet is written.

// FeeCap is the most fee a transaction signed with the words may pay, in udndr: 1 DNDR. Above it the kit refuses and
// says so, before a word is asked; the owner can still sign offline (decision 5, the third way).
const FeeCap = 1_000_000

// Opening is what the wallet sends to this machine's key when its account does not exist yet: the chain creates an
// account on its first funds, and a key with no account cannot sign a commit. Work messages pay no fee
// (app/ante.go::freeWorkFeeChecker), so one udndr opens it.
const Opening = 1

// SignPlan is one owner transaction checked and priced, ready for the words.
type SignPlan struct {
	Sub               string
	MinerID, Owner    string
	Operator, Payout  string
	Stake             uint64
	Open              bool // a transfer of Opening udndr to the operator goes in the same transaction
	Msgs              []sdk.Msg
	Gas               uint64
	Fee               sdk.Coins
	ChainID           string
	Account, Sequence uint64
	OwnerBalance      int64
	Record            Registration
}

// ErrNothingToSign is the answer when the chain already records this machine's key as the operator with the payout the
// settings name: the miner mines, and no word is asked.
var ErrNothingToSign = errors.New("the chain already records this machine's key as the operator of the miner, with the payout the settings name: nothing to sign")

// MachineKeys are the addresses of the keys this machine's keyring holds, read from the names of the keyring's address
// files (no passphrase is needed for them): the operator the owner's transaction names must be one of them.
func MachineKeys(keyringDir string) []string {
	var out []string
	for _, sub := range []string{"keyring-file", "keyring-test"} {
		names, _ := filepath.Glob(filepath.Join(keyringDir, sub, "*.address"))
		for _, n := range names {
			raw, err := hex.DecodeString(strings.TrimSuffix(filepath.Base(n), ".address"))
			if err != nil || len(raw) != 20 {
				continue
			}
			if a, err := bech32.ConvertAndEncode(kitwallet.Prefix, raw); err == nil {
				out = append(out, a)
			}
		}
	}
	return out
}

func isMachineKey(list []string, a string) bool {
	for _, x := range list {
		if strings.EqualFold(x, a) {
			return true
		}
	}
	return false
}

// FeeOf is gas times the price, rounded up as the ante does; the price is chaincli.GasPrice's ("" is the testnet's
// zero price).
func FeeOf(gas uint64, price string) (sdk.Coins, error) {
	if price == "" {
		return sdk.NewCoins(), nil
	}
	p, err := sdkmath.LegacyNewDecFromStr(strings.TrimSuffix(price, "udndr"))
	if err != nil || !p.IsPositive() {
		return nil, fmt.Errorf("the gas price %q cannot be read", price)
	}
	amt := p.MulInt(sdkmath.NewIntFromUint64(gas)).Ceil().TruncateInt()
	return sdk.NewCoins(sdk.NewCoin("udndr", amt)), nil
}

// PlanOwnerSign checks the transaction the daemon prepared for the owner and prices it. owner is the owner setting,
// payout the payout the settings name (run_verb.go::payoutOf), stakeMax the stake_max setting, keyringDir this
// machine's keyring. Every refusal says why; nothing is signed here.
func PlanOwnerSign(c *chaincli.Chain, keydir, keyringDir, owner, payout string, stakeMax uint64) (SignPlan, error) {
	p := SignPlan{Owner: owner, ChainID: c.ChainID}
	if owner == "" {
		return p, errors.New("no owner is set: the wallet signs the registration of an owner-mode miner only (the owner setting of dendra-miner.conf)")
	}
	if c.ChainID == "" {
		return p, errors.New("the chain id is not known: the network of the settings file names it")
	}
	mid, err := MinerID(owner)
	if err != nil {
		return p, fmt.Errorf("the owner %s is not an address of this chain", owner)
	}
	p.MinerID = mid
	r := Registry(c, mid)
	p.Record = r
	switch r.State {
	case RegistryAbsent:
		p.Sub = "create-miner"
	case RegistryPresent:
		p.Sub = "update-miner"
		if !strings.EqualFold(r.Creator, owner) {
			return p, errors.New("this miner was registered by a different wallet, not by the owner in the settings. Verify the owner settings and check " + hostcmd.Miner("stake read") + " before signing")
		}
	default:
		return p, fmt.Errorf("the registration of %s could not be read (%s): nothing is signed on a guess", mid, r.Why)
	}
	mine := MachineKeys(keyringDir)
	if len(mine) == 0 {
		return p, fmt.Errorf("no key of this machine was found in %s: start the miner once, so that it makes its key and prepares the registration", keyringDir)
	}
	if p.Sub == "update-miner" && isMachineKey(mine, r.Operator) && (payout == "" || strings.EqualFold(r.PayoutAddress, payout)) {
		return p, ErrNothingToSign
	}
	path := filepath.Join(keydir, OwnerTxFile[p.Sub])
	text, err := os.ReadFile(path)
	if err != nil {
		return p, fmt.Errorf("the daemon has not prepared the %s yet (%s is not there): it does, within a minute of its start, once the chain can be read", p.Sub, path)
	}
	if why := CheckOwnerTx(string(text), p.Sub, owner, mid, false); why != "" {
		return p, fmt.Errorf("the prepared %s is refused: %s", p.Sub, why)
	}
	msgs, err := kitwallet.Messages(text)
	if err != nil || len(msgs) != 1 {
		return p, fmt.Errorf("the prepared %s cannot be read as one message", p.Sub)
	}
	switch m := msgs[0].(type) {
	case *jobstypes.MsgCreateMiner:
		if p.Sub != "create-miner" {
			return p, errors.New("the prepared transaction is a create-miner, and the miner is already registered")
		}
		if m.Creator != owner || m.MinerId != mid {
			return p, errors.New("the prepared create-miner is not the owner's for this miner")
		}
		if m.Stake == 0 || m.Stake > stakeMax {
			return p, fmt.Errorf("the prepared create-miner bonds %d udndr, outside 0 < stake <= stake_max (%d)", m.Stake, stakeMax)
		}
		if !strings.EqualFold(m.PayoutAddress, payout) {
			return p, fmt.Errorf("the prepared create-miner pays %q, and the settings name %q", m.PayoutAddress, payout)
		}
		p.Operator, p.Payout, p.Stake = m.Operator, m.PayoutAddress, m.Stake
	case *jobstypes.MsgUpdateMiner:
		if p.Sub != "update-miner" {
			return p, errors.New("the prepared transaction is an update-miner, and the miner is not registered")
		}
		if m.Creator != owner || m.MinerId != mid {
			return p, errors.New("the prepared update-miner is not the owner's for this miner")
		}
		if m.Stake != 0 {
			return p, fmt.Errorf("the prepared update-miner changes the stake (%d udndr): the kit signs none that does", m.Stake)
		}
		if m.PayoutAddress != "" && !strings.EqualFold(m.PayoutAddress, payout) {
			return p, fmt.Errorf("the prepared update-miner pays %q, and the settings name %q", m.PayoutAddress, payout)
		}
		p.Operator, p.Payout = m.Operator, m.PayoutAddress
	default:
		return p, errors.New("the prepared transaction is not a create-miner or an update-miner")
	}
	if !isMachineKey(mine, p.Operator) {
		return p, fmt.Errorf("the prepared %s names an operator that is not a key of this machine. Check for a changed volume with "+hostcmd.Docker("volume ls")+" and verify "+hostcmd.Miner("selftest --only C3")+" before signing", p.Sub)
	}
	all := []sdk.Msg{msgs[0]}
	bal, read := Balance(c, p.Operator)
	if !read {
		return p, fmt.Errorf("the balance of this machine's key %s could not be read: nothing is signed on a guess", p.Operator)
	}
	if bal == 0 {
		p.Open = true
		all = append(all, &banktypes.MsgSend{FromAddress: owner, ToAddress: p.Operator, Amount: sdk.NewCoins(sdk.NewInt64Coin("udndr", Opening))})
	}
	p.Msgs = all
	price, err := chaincli.GasPrice(c.ChainID, os.Getenv(chaincli.GasPriceEnv))
	if err != nil {
		return p, fmt.Errorf("the transaction pays a fee and is not signed: %w", err)
	}
	draft, err := kitwallet.Unsigned(all, 0, nil)
	if err != nil {
		return p, err
	}
	sim := append([]string{"tx", "simulate", "-", "--from", owner, "--chain-id", c.ChainID, "--dry-run", "--output", "json"}, c.NodeFlags()...)
	rc, out, stderr := ownerRun(string(draft), sim...)
	gas, ok := uint64(0), false
	if rc == 0 {
		gas, ok = GasFromSimulation(out)
	}
	if !ok {
		said := FirstLine(stderr, out)
		if said == "" {
			said = fmt.Sprintf("exit %d, no gas estimate", rc)
		}
		return p, fmt.Errorf("the chain refused the simulation of this %s: %s", p.Sub, said)
	}
	p.Gas = gas
	if p.Fee, err = FeeOf(gas, price); err != nil {
		return p, err
	}
	if fee := p.Fee.AmountOf("udndr"); fee.GT(sdkmath.NewInt(FeeCap)) {
		return p, fmt.Errorf("the fee would be %s udndr, above the cap of %d udndr the words may sign: sign it offline instead ("+hostcmd.Miner("wallet recover")+" names the way)", fee, FeeCap)
	}
	an, seq, err := OwnerAccount(owner, c.NodeFlags())
	if err != nil {
		return p, err
	}
	if p.Account, err = strconv.ParseUint(an, 10, 64); err != nil {
		return p, errors.New("the owner's account number cannot be read")
	}
	if p.Sequence, err = strconv.ParseUint(seq, 10, 64); err != nil {
		return p, errors.New("the owner's sequence cannot be read")
	}
	b, read := Balance(c, owner)
	if !read {
		return p, fmt.Errorf("the balance of the wallet %s could not be read: nothing is signed on a guess", owner)
	}
	p.OwnerBalance = b
	need := p.Fee.AmountOf("udndr").Add(sdkmath.NewIntFromUint64(p.Stake))
	if p.Open {
		need = need.AddRaw(Opening)
	}
	if sdkmath.NewInt(b).LT(need) {
		return p, fmt.Errorf("the wallet %s holds %d udndr, and this %s needs %s udndr (stake, fee and opening): fund it first", owner, b, p.Sub, need)
	}
	return p, nil
}

// Summary is what the wallet is asked to sign, shown before a word is typed.
func (p SignPlan) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "The wallet %s is asked to sign, on chain %s:\n", p.Owner, p.ChainID)
	if p.Sub == "create-miner" {
		fmt.Fprintf(&b, "  - the registration of the miner %s, bonding %d udndr from the wallet;\n", p.MinerID, p.Stake)
	} else {
		fmt.Fprintf(&b, "  - an update of the miner %s (no stake moves);\n", p.MinerID)
	}
	fmt.Fprintf(&b, "    its operator, the key of this machine that mines and signs the work: %s\n", p.Operator)
	switch {
	case p.Payout != "":
		fmt.Fprintf(&b, "    its income is paid to: %s\n", p.Payout)
	case p.Sub == "update-miner" && p.Record.PayoutAddress != "":
		fmt.Fprintf(&b, "    its income is paid, as the chain records now, to: %s\n", p.Record.PayoutAddress)
	case p.Sub == "update-miner":
		// The chain records no payout address and an update without one keeps none
		// (x/jobs/keeper/msg_server_miner.go::UpdateMiner): the income goes to the new operator (payee.go::PayeeOf).
		fmt.Fprintf(&b, "    its income is paid to the new operator, as the chain records no payout address: %s\n", p.Operator)
	default:
		fmt.Fprintf(&b, "    its income is paid to the operator\n")
	}
	if p.Open {
		fmt.Fprintf(&b, "  - a transfer of %d udndr to %s, which opens this machine's account on the chain;\n", Opening, p.Operator)
	}
	fmt.Fprintf(&b, "  - a fee of %s udndr (gas %d). The wallet holds %d udndr.\n", p.Fee.AmountOf("udndr"), p.Gas, p.OwnerBalance)
	return b.String()
}

// SignAndSend signs the plan with key and sends it; the answer of the broadcast and the height it was included at. The
// caller clears the key (kitwallet.Clear) whatever the outcome.
func SignAndSend(c *chaincli.Chain, p SignPlan, key kitwallet.PrivKey) (string, uint64, error) {
	signed, err := kitwallet.Signed(p.Msgs, p.Gas, p.Fee, key, p.ChainID, p.Account, p.Sequence)
	if err != nil {
		return "", 0, err
	}
	rc, out, stderr := ownerRun(string(signed), append([]string{"tx", "broadcast", "-", "--output", "json"}, c.NodeFlags()...)...)
	if rc != 0 {
		said := FirstLine(stderr, out)
		if said == "" {
			said = fmt.Sprintf("exit %d", rc)
		}
		return out, 0, fmt.Errorf("the chain refused the transaction: %s", said)
	}
	h, ok := c.Fate(out)
	if !ok {
		return out, h, fmt.Errorf("the transaction was not included with success: %s", FirstLine(out))
	}
	return out, h, nil
}
