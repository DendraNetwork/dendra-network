package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The `keys` verb (G73 section 1.2): what modea/keyring.py::main answers, read from the keyring itself,
// never from a log, plus `add-second` (the explicit creation the M3 guard asks for) and `provision`, the
// identity resolution and one registration pass of the socle, run once.
func init() { verbs["keys"] = keysCLI }

// splitArgs separates the flags (with a value, or in bool) from the positionals, in any order, as
// argparse reads them.
func splitArgs(args []string, valued, bools map[string]bool) (map[string]string, []string, error) {
	flags, pos := map[string]string{}, []string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || a == "--" {
			pos = append(pos, a)
			continue
		}
		name, value, inline := strings.Cut(a[2:], "=")
		switch {
		case bools[name] && !inline:
			flags[name] = "true"
		case valued[name] && inline:
			flags[name] = value
		case valued[name] && i+1 < len(args):
			i++
			flags[name] = args[i]
		default:
			return nil, nil, fmt.Errorf("unknown or incomplete flag %s", a)
		}
	}
	return flags, pos, nil
}

func kv(w io.Writer, k, v string) { fmt.Fprintln(w, k+"="+strings.Join(strings.Fields(v), " ")) }

func printJSON(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func keysFail(err error, code int) int {
	msg := "keyring: " + err.Error()
	var k *identity.KeyringError
	if errors.As(err, &k) && k.Hint() != "" {
		msg += " -- " + k.Hint()
	}
	fmt.Fprintln(os.Stderr, msg)
	return code
}

func keysUsage() int {
	fmt.Fprintln(os.Stderr, "usage: dendra-miner keys address|status <keydir> | list | recovery <file> | forget-recovery <file> --address A --yes | vrf-pubkey <file> | add-second [--keydir D] --name N --yes | provision --id NAME [--keydir D] [--owner A] [--wallet A] [--stake-max N] [--slot S] [--state FILE] | plan <keydir> [--app-settings -] | migrate <keydir> --yes  (--keydir defaults to "+identity.DefaultKeyDir+")")
	return exitRefused
}

// The flags of the `keys` sub-commands: with a value, and in bool.
var (
	keysValued = map[string]bool{"address": true, "keydir": true, "name": true, "id": true, "owner": true, "wallet": true, "stake-max": true, "slot": true, "state": true, "app-settings": true}
	keysBools  = map[string]bool{"yes": true}
)

// keysKeyDir is the identity keys directory of add-second and provision: --keydir, else the kit's
// (identity.DefaultKeyDir, the default of run_verb.go), so that the command a refusal hints at runs as given.
func keysKeyDir(flags map[string]string) string {
	if d := flags["keydir"]; d != "" {
		return d
	}
	return identity.DefaultKeyDir
}

// addSecondTarget is the keys directory and the key name add-second creates, ok false for a usage error.
func addSecondTarget(flags map[string]string, pos []string) (string, string, bool) {
	return keysKeyDir(flags), flags["name"], len(pos) == 0 && safeKey.MatchString(flags["name"])
}

func keysCLI(args []string) int {
	if len(args) == 0 {
		return keysUsage()
	}
	flags, pos, err := splitArgs(args[1:], keysValued, keysBools)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return keysUsage()
	}
	one := func() (string, bool) { return strings.Join(pos, ""), len(pos) == 1 }
	runner, rerr := chaincli.NewRunner()
	if rerr == nil {
		chaincli.Use(runner)
	}
	switch args[0] {
	case "address":
		keydir, ok := one()
		if !ok {
			return keysUsage()
		}
		return keysAddress(keydir)
	case "status":
		keydir, ok := one()
		if !ok {
			return keysUsage()
		}
		return keysStatus(keydir)
	case "list":
		if len(pos) != 0 {
			return keysUsage()
		}
		kr, err := identity.OpenKeyring(identity.DefaultDir())
		if err != nil {
			return keysFail(err, exitFailed)
		}
		keys, err := kr.ListKeys()
		if err != nil {
			return keysFail(err, exitFailed)
		}
		printJSON(keys)
		return exitStopped
	case "recovery", "forget-recovery":
		file, ok := one()
		if !ok {
			return keysUsage()
		}
		return keysRecovery(args[0], file, flags)
	case "vrf-pubkey":
		file, ok := one()
		if !ok {
			return keysUsage()
		}
		pass, err := passphraseOnly()
		if err != nil {
			return keysFail(err, exitFailed)
		}
		raw, err := identity.LoadSecret(file, pass, identity.AADVRF, "")
		if err != nil {
			return keysFail(err, exitFailed)
		}
		sk, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		clear(raw)
		if err != nil || len(sk) != 64 {
			fmt.Fprintln(os.Stderr, "dendra-vrf: invalid sk")
			return exitFailed
		}
		fmt.Println(hex.EncodeToString(sk[32:]))
		clear(sk)
		return exitStopped
	case "add-second":
		keydir, name, ok := addSecondTarget(flags, pos)
		if !ok {
			return keysUsage()
		}
		if flags["yes"] != "true" {
			kv(os.Stdout, "result", "refused")
			kv(os.Stdout, "why", "add-second creates a second identity in this keyring: --yes is required")
			return exitRefused
		}
		kr, err := identity.OpenKeyring(identity.KeyringDirFor(keydir))
		if err != nil {
			return keysFail(err, exitRefused)
		}
		addr, err := kr.ObtainKey(name, identity.ObtainOptions{KeyDir: keydir, AllowSecond: true, Log: os.Stdout})
		if err != nil {
			return keysFail(err, exitRefused)
		}
		kv(os.Stdout, "name", name)
		kv(os.Stdout, "address", addr)
		return exitStopped
	case "provision":
		if len(pos) != 0 {
			return keysUsage()
		}
		return keysProvision(flags)
	case "plan":
		keydir, ok := one()
		if !ok {
			return keysUsage()
		}
		// `--app-settings -` reads the application's app.json on stdin; any other value gives none
		// (modea/keyring.py::main).
		var settings *string
		if v, given := flags["app-settings"]; given && v == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return keysFail(err, exitFailed)
			}
			s := string(b)
			settings = &s
		}
		identity.Plan(keydir, settings, os.Stdout)
		return exitStopped
	case "migrate":
		keydir, ok := one()
		if !ok {
			return keysUsage()
		}
		if flags["yes"] != "true" {
			return identity.MigrateRefusedWithoutYes(os.Stdout)
		}
		return identity.Migrate(keydir, os.Stdout)
	}
	return keysUsage()
}

// passphraseOnly is the passphrase, from its file or the environment, without a keyring
// (modea/keyring.py::read_passphrase): no length floor, which only an encrypted keyring applies.
func passphraseOnly() (string, error) {
	v, _, _, err := identity.ReadPassphrase()
	return v, err
}

// keysAddress is modea/keyring.py::address_report: identity=, at_rest=, address=, why=; 0 when the address
// was read, 3 when it was not, never an empty success.
func keysAddress(keydir string) int {
	d := identity.KeyringDirFor(keydir)
	mid := identity.ResolvedIdentity(keydir)
	state, err := identity.DiskState(d)
	if err != nil {
		kv(os.Stdout, "identity", mid)
		kv(os.Stdout, "address", "")
		kv(os.Stdout, "at_rest", "unread")
		kv(os.Stdout, "why", err.Error())
		return exitUnproven
	}
	kv(os.Stdout, "identity", mid)
	kv(os.Stdout, "at_rest", map[string]string{"test": "clear", "file": "encrypted", "none": "none", "both": "both"}[state])
	if mid == "" {
		kv(os.Stdout, "address", "")
		kv(os.Stdout, "why", "no identity resolved yet in "+keydir+" (the daemon writes "+identity.ResolvedIdentityName+" at its first start)")
		return exitUnproven
	}
	st, val := identity.KeyUnreadable, ""
	kr, err := identity.OpenKeyring(d)
	if err != nil {
		val = err.Error()
		var ke *identity.KeyringError
		if errors.As(err, &ke) && ke.Hint() != "" {
			val += " -- " + ke.Hint()
		}
	} else {
		st, val = kr.ReadKey(mid)
	}
	if st == identity.KeyPresent {
		kv(os.Stdout, "address", val)
		kv(os.Stdout, "why", "")
		return exitStopped
	}
	kv(os.Stdout, "address", "")
	kv(os.Stdout, "why", val)
	return exitUnproven
}

// keysStatus is modea/keyring.py::main `status`: keyring, identity, recovery phrase head, key files, payout
// record, as one JSON document.
func keysStatus(keydir string) int {
	d := identity.KeyringDirFor(keydir)
	ring := map[string]any{"dir": d}
	pass := ""
	if kr, err := identity.OpenKeyring(d); err != nil {
		ring["state"], ring["backend"], ring["passphrase"], ring["error"] = nil, nil, nil, err.Error()
	} else {
		pass = kr.OpenWith()
		ring["state"], ring["backend"], ring["passphrase"], ring["error"] = kr.State, kr.Backend, kr.Source, ""
	}
	mid := identity.ResolvedIdentity(keydir)
	files := map[string]string{}
	if mid != "" {
		files = identity.KeyFiles(keydir, mid)
	}
	var payout any
	if b, err := os.ReadFile(filepath.Join(keydir, "payout-declared.json")); err == nil {
		if p, err := wire.Parse(b); err == nil {
			payout = p
		}
	}
	printJSON(map[string]any{"keyring": ring, "identity": mid, "recovery": identity.RecoveryHead(filepath.Join(keydir, identity.RecoveryName), pass).Doc(),
		"files": files, "payout": payout})
	return exitStopped
}

// keysRecovery is modea/keyring.py::main `recovery` and `forget-recovery`.
func keysRecovery(cmd, file string, flags map[string]string) int {
	pass, err := passphraseOnly()
	if err != nil {
		return keysFail(err, exitFailed)
	}
	d, err := identity.ReadRecovery(file, pass)
	if errors.Is(err, os.ErrNotExist) {
		printJSON(map[string]any{"present": false})
		return exitUnproven
	}
	if err != nil {
		return keysFail(err, exitFailed)
	}
	text := func(k string) string { s, _ := d[k].(string); return s }
	if cmd == "recovery" {
		printJSON(map[string]string{"address": text("address"), "name": text("name"), "mnemonic": text("mnemonic")})
		return exitStopped
	}
	if flags["address"] == "" || text("address") != flags["address"] {
		printJSON(map[string]any{"removed": false, "why": "the phrase on the volume is not the one confirmed"})
		return exitRefused
	}
	if flags["yes"] != "true" {
		printJSON(map[string]any{"removed": false, "why": "forget-recovery deletes the only kept copy of the words: --yes is required, once they are written down"})
		return exitRefused
	}
	if err := os.Remove(file); err != nil {
		return keysFail(err, exitFailed)
	}
	_, gone := os.Stat(file)
	printJSON(map[string]any{"removed": os.IsNotExist(gone)})
	if os.IsNotExist(gone) {
		return exitStopped
	}
	return exitFailed
}

// provisionChain pins the chain id: the configured one, which the node only confirms (chaincli.PinChainID).
// The node and the chain id are the ones main.go::applyNetwork set from the network file the settings name,
// as `run` sets them (run_verb.go::legacyEnv); nothing else names them on an operator's machine.
func provisionChain() (string, string, error) {
	node := os.Getenv(config.NodeEnv)
	c := &chaincli.Chain{Node: node}
	served := ""
	if d, err := c.Read("status"); err == nil {
		for _, f := range []string{"node_info", "NodeInfo"} {
			if s := strings.TrimSpace(wire.Text(wire.Obj(d[f])["network"])); s != "" {
				served = s
				break
			}
		}
	}
	id, err := chaincli.PinChainID(os.Getenv(config.ChainIDEnv), served)
	return node, id, err
}

// keysProvision runs the socle's identity resolution and one registration pass, then writes the state
// document's identity and registration blocks to --state: what miner.py::main does before its loop
// (identity, keys, owner mode, registration, operator, encryption and VRF keys compared with the chain).
func keysProvision(flags map[string]string) int {
	given, keydir := flags["id"], keysKeyDir(flags)
	if !safeKey.MatchString(given) {
		return keysUsage()
	}
	stakeMax := uint64(0)
	if v := flags["stake-max"]; v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return keysUsage()
		}
		stakeMax = n
	}
	// --wallet is the setting wallet's (config.PayoutAddressWhy): refused before any key is opened.
	wallet := flags["wallet"]
	if wallet != "" {
		if why := config.PayoutAddressWhy(wallet); why != "" {
			fmt.Fprintf(os.Stderr, "provision refused: --wallet %s is %s; nothing was opened or sent\n", config.ShownWallet(wallet), why)
			return exitRefused
		}
	}
	// DENDRA_SLOT as compose hands it, "0" when it is not set, as the Python miner reads it (identity_mismatch_text).
	slot := flags["slot"]
	if slot == "" {
		slot = "0"
		if v, ok := os.LookupEnv("DENDRA_SLOT"); ok {
			slot = v
		}
	}
	doc := map[string]any{"schema": 1}
	write := func() {
		if flags["state"] == "" {
			return
		}
		b, _ := json.Marshal(doc)
		_ = wire.PrivateWrite(flags["state"], b)
	}
	node, chainID, err := provisionChain()
	if err != nil {
		fmt.Fprintln(os.Stderr, "provision refused:", err)
		doc["phase"], doc["chain_error"] = "chain not pinned", err.Error()
		write()
		return exitRefused
	}
	owner := flags["owner"]
	if owner == "" {
		owner = os.Getenv("DENDRA_MINER_OWNER")
	}
	op, err := identity.Open(identity.Options{KeyDir: keydir, KeyringDir: identity.DefaultDir(), Given: given, Owner: owner,
		Node: node, ChainID: chainID, Log: os.Stdout})
	if err != nil {
		if op != nil && op.ID != "" {
			doc["miner_id"], doc["owner"], doc["address"] = op.ID, op.Owner, op.Address
		}
		var r *identity.Refusal
		errors.As(err, &r)
		kind := "keyring"
		if r != nil {
			kind = r.Kind
		}
		switch kind {
		case "owner":
			fmt.Printf("[daemon] OWNER MODE NOT STARTED -- %v\n", r.Err)
			doc["phase"], doc["owner_error"] = "owner mode not started", trimTo(r.Err.Error(), 300)
		case "vrf":
			fmt.Printf("[daemon] vrf key not opened -- %v\n", r.Err)
			doc["phase"], doc["vrf_error"] = "vrf key not opened", trimTo(r.Err.Error(), 300)
		default:
			inner := err
			if r != nil {
				inner = r.Err
			}
			hint := ""
			var ke *identity.KeyringError
			if errors.As(inner, &ke) {
				hint = ke.Hint()
			}
			fmt.Printf("[daemon] KEYS NOT OPENED -- %v\n         The miner stops here and creates no new key: a new key would be a new identity, with no\n         funds and no registration, while the stake stays on chain under the one it cannot open.\n", inner)
			if hint != "" {
				fmt.Printf("         %s\n", hint)
			}
			doc["phase"], doc["keys_error"] = "keys not opened", trimTo(inner.Error(), 300)
		}
		write()
		return exitRefused
	}
	defer op.Clear()
	doc["miner_id"], doc["owner"], doc["address"] = op.ID, op.Owner, op.Address
	reg := identity.Registration{}
	payout := payoutOf(wallet, op.Owner, os.Stdout)
	if op.Owner != "" {
		w := &identity.OwnerWait{Chain: op.Chain, KeyDir: keydir, ID: op.ID, Addr: op.Address, Owner: op.Owner, PayoutNamed: wallet != "",
			EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub, Payout: payout, StakeMax: stakeMax, Log: os.Stdout}
		mining, r, phase := w.Pass(time.Now())
		doc["phase"] = phase
		if !mining {
			doc["operator"] = r.Operator
			doc["prepared"] = nil
			if w.Prepared != nil {
				doc["prepared"] = *w.Prepared
			}
			fmt.Printf("[daemon] %s: the owner has not registered this miner with this machine as its operator yet; nothing was mined.\n", op.ID)
			write()
			return exitStopped
		}
		doc["owner"] = r.Creator
		reg = r
	}
	if reg.State == "" {
		reg = identity.Registry(op.Chain, op.ID)
	}
	if st, mismatch, read := identity.CheckOperator(reg, op.ID, op.Address, slot, "", os.Stdout); read {
		_ = st
		if mismatch != nil {
			doc["identity_mismatch"] = mismatch
		} else {
			doc["identity_mismatch"] = nil
		}
	}
	draining := false
	if _, err := os.Lstat(filepath.Join(keydir, "drain")); err == nil {
		draining = true
	}
	var rd identity.RegistrationDoc
	if op.Owner != "" {
		rd = identity.RegistrationDoc{State: identity.Registered, Reason: "owner"}
	} else {
		r := &identity.Registrar{Chain: op.Chain, ID: op.ID, Addr: op.Address, EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub, Payout: payout, StakeMax: stakeMax, Log: os.Stdout}
		rd = r.Step(time.Now(), draining)
	}
	doc["registration"] = rd
	after := identity.Registry(op.Chain, op.ID)
	if _, enc := identity.CheckEncKey(after, op.ID, op.Enc.Pub, "", strings.Join(op.Keyring.Flags(), " "), os.Stdout); enc != nil {
		doc["enc_key"] = map[string]string{"state": enc.State, "anchored": enc.Anchored, "local": enc.Local}
	}
	if notice := identity.VRFKeyNotice(op.ID, op.VRF.Pub, identity.AnchoredVRF(after)); notice != "" {
		fmt.Println(notice)
	}
	if rd.State != identity.Registered {
		fmt.Println(identity.NotRegisteredLine(op.ID, rd.Reason, time.Until(time.Unix(rd.RetryAt, 0))))
	}
	write()
	return exitStopped
}

func trimTo(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
