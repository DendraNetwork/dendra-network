package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The vectors of dendra/onchain-staging/dendra_wallet_vector_test.sh: the owner's words, this machine's key, another.
const (
	cliOwnerWords   = "legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth title"
	cliMachineWords = "zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo vote"
	cliOtherWords   = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
)

// cliTerm is a terminal whose answers are given.
type cliTerm struct {
	shown         bytes.Buffer
	lines, hidden []string
	asked         int
}

func (f *cliTerm) Write(p []byte) (int, error) { return f.shown.Write(p) }
func (f *cliTerm) Line(p string) (string, error) {
	f.shown.WriteString(p)
	if len(f.lines) == 0 {
		return "", nil
	}
	a := f.lines[0]
	f.lines = f.lines[1:]
	return a, nil
}
func (f *cliTerm) Hidden(p string) (string, error) {
	f.shown.WriteString(p)
	f.asked++
	if len(f.hidden) == 0 {
		return "", errors.New("closed")
	}
	a := f.hidden[0]
	f.hidden = f.hidden[1:]
	return a, nil
}

// onTerm makes the wallet verb run on term, with no rented-host flag.
func onTerm(t *testing.T, term *cliTerm) {
	t.Helper()
	saved := walletTerminal
	walletTerminal = func(func(string) string) (wallet.Terminal, func(), error) { return term, func() {}, nil }
	t.Cleanup(func() { walletTerminal = saved })
}

// signTree is a miner in owner mode as `wallet sign` finds it: its settings, its signed network, its key, the
// create-miner its daemon prepared, and a chain that has no record of it yet.
type signTree struct {
	conf, nets, keydir, keyring, fakeDir, owner string
}

func newSignTree(t *testing.T) *signTree {
	t.Helper()
	owner, _ := wallet.Address(strings.Fields(cliOwnerWords))
	operator, _ := wallet.Address(strings.Fields(cliMachineWords))
	mid, err := identity.MinerID(owner)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s := &signTree{conf: filepath.Join(dir, "dendra-miner.conf"), nets: filepath.Join(dir, "networks"),
		keydir: filepath.Join(dir, "keys"), keyring: filepath.Join(dir, "keys", "cosmos"), fakeDir: filepath.Join(dir, "bin"), owner: owner}
	for _, d := range []string{s.nets, filepath.Join(s.keyring, "keyring-file"), s.fakeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, body string, mode os.FileMode) {
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(s.conf, "network=net9\nmodels=m\nowner="+owner+"\nstake_max=10000000\n", 0o644)
	write(filepath.Join(s.nets, "net9.conf"), "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\nmin_gas_price=0.0025udndr\n", 0o644)
	netsigtest.Sign(t, s.nets, "net9")
	_, raw, _ := bech32.DecodeAndConvert(operator)
	write(filepath.Join(s.keyring, "keyring-file", hex.EncodeToString(raw)+".address"), "x", 0o600)
	js, err := wallet.Unsigned([]sdk.Msg{&jobstypes.MsgCreateMiner{Creator: owner, MinerId: mid, Operator: operator, Region: "eu",
		Stake: 5_000_000, EncPubkey: "enc", PayoutAddress: owner}}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(s.keydir, identity.OwnerTxFile["create-miner"]), string(js)+"\n", 0o600)
	hash := strings.Repeat("AB", 32)
	write(filepath.Join(s.fakeDir, "dendrad"), `#!/bin/sh
echo "$*" >> "$(dirname "$0")/calls.log"
case "$*" in
  status*) echo '{"node_info":{"network":"dendra-9"}}' ;;
  "query jobs get-miner"*) echo 'Error: rpc error: code = NotFound desc = no such miner' >&2; exit 1 ;;
  "query bank balances `+operator+`"*) echo '{"balances":[]}' ;;
  "query bank balances `+owner+`"*) echo '{"balances":[{"denom":"udndr","amount":"50000000"}]}' ;;
  "tx simulate"*) cat > /dev/null; echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "query auth account"*) echo '{"account":{"address":"`+owner+`","account_number":"9","sequence":"4"}}' ;;
  "tx broadcast"*) cat > "$(dirname "$0")/broadcast.json"; echo '{"code":0,"txhash":"`+hash+`"}' ;;
  "query tx"*) echo '{"txhash":"`+hash+`","height":"7","code":0}' ;;
  *) exit 9 ;;
esac
`, 0o700)
	t.Setenv("PATH", s.fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, k := range []string{"DENDRA_CHAIN_ID", "DENDRA_NODE", chaincli.GasPriceEnv} {
		t.Setenv(k, "")
	}
	return s
}

func (s *signTree) run(t *testing.T) int {
	t.Helper()
	env := func(k string) string {
		if k == "DENDRA_KEYRING_DIR" {
			return s.keyring
		}
		return ""
	}
	return walletSignCLI([]string{"--config", s.conf, "--networks", s.nets, "--keydir", s.keydir}, env)
}

func (s *signTree) broadcast() bool {
	b, _ := os.ReadFile(filepath.Join(s.fakeDir, "calls.log"))
	return strings.Contains(string(b), "tx broadcast")
}

// Decision 5: the words of the owner sign the registration, once the whole was shown and accepted.
func TestWalletSignWithTheOwnersWords(t *testing.T) {
	s := newSignTree(t)
	term := &cliTerm{lines: []string{"yes"}, hidden: strings.Fields(cliOwnerWords)}
	onTerm(t, term)
	if rc := s.run(t); rc != 0 {
		t.Fatalf("rc %d:\n%s", rc, term.shown.String())
	}
	if !s.broadcast() || !strings.Contains(term.shown.String(), "included at height 7") {
		t.Fatalf("not sent:\n%s", term.shown.String())
	}
	if !strings.Contains(term.shown.String(), "bonding 5000000 udndr") {
		t.Fatalf("the stake was not shown before the words:\n%s", term.shown.String())
	}
}

// No word is asked before the transaction is shown and accepted.
func TestWalletSignAsksBeforeTheWords(t *testing.T) {
	s := newSignTree(t)
	term := &cliTerm{lines: []string{"no"}, hidden: strings.Fields(cliOwnerWords)}
	onTerm(t, term)
	if rc := s.run(t); rc == 0 || term.asked != 0 || s.broadcast() {
		t.Fatalf("rc %d, %d words asked, sent %v", rc, term.asked, s.broadcast())
	}
}

// The words of another wallet sign nothing: the derived address must be the owner's.
func TestWalletSignRefusesAnotherWallet(t *testing.T) {
	s := newSignTree(t)
	term := &cliTerm{lines: []string{"yes"}, hidden: strings.Fields(cliOtherWords)}
	onTerm(t, term)
	if rc := s.run(t); rc != exitRefused || s.broadcast() {
		t.Fatalf("rc %d, sent %v:\n%s", rc, s.broadcast(), term.shown.String())
	}
	if !strings.Contains(term.shown.String(), "not the owner") {
		t.Fatal(term.shown.String())
	}
}

// Outside an interactive terminal every verb that shows or reads a word refuses: the test's input is a pipe.
func TestWalletRefusesAPipe(t *testing.T) {
	r, w, _ := os.Pipe()
	defer r.Close()
	defer w.Close()
	saved := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = saved }()
	none := func(string) string { return "" }
	savedFile := wallet.RentedHostFile
	wallet.RentedHostFile = filepath.Join(t.TempDir(), "absent")
	defer func() { wallet.RentedHostFile = savedFile }()
	if rc := walletCreateCLI(nil, none); rc != exitRefused {
		t.Fatalf("create: %d", rc)
	}
	if rc := walletSignCLI(nil, none); rc != exitRefused {
		t.Fatalf("sign: %d", rc)
	}
	var out bytes.Buffer
	if rc := walletRecoverCLI([]string{"--case", "wallet", "--config", filepath.Join(t.TempDir(), "none")}, none, &out); rc != 0 || !strings.Contains(out.String(), "not checked here") {
		t.Fatalf("recover: %d %s", rc, out.String())
	}
}

// Decision 4: on a rented host no wallet is created or typed, even on a terminal, by the variable or the file.
func TestWalletRefusesARentedHost(t *testing.T) {
	savedT, savedFile := wallet.IsTerminal, wallet.RentedHostFile
	defer func() { wallet.IsTerminal, wallet.RentedHostFile = savedT, savedFile }()
	opened := 0
	wallet.IsTerminal = func(_, _ *os.File) bool { opened++; return true }
	flagFile := filepath.Join(t.TempDir(), "rented-host")
	for _, form := range []string{"variable", "file"} {
		env := func(k string) string {
			if form == "variable" && k == wallet.RentedHostEnv {
				return "1"
			}
			return ""
		}
		wallet.RentedHostFile = filepath.Join(t.TempDir(), "absent")
		if form == "file" {
			if err := os.WriteFile(flagFile, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			wallet.RentedHostFile = flagFile
		}
		if rc := walletCreateCLI([]string{"--address-out", filepath.Join(t.TempDir(), "a")}, env); rc != exitRefused {
			t.Fatalf("%s: create %d", form, rc)
		}
		if rc := walletSignCLI(nil, env); rc != exitRefused {
			t.Fatalf("%s: sign %d", form, rc)
		}
		var out bytes.Buffer
		if rc := walletRecoverCLI([]string{"--case", "wallet", "--config", filepath.Join(t.TempDir(), "none")}, env, &out); rc != 0 || !strings.Contains(out.String(), "not the miner's own machine") {
			t.Fatalf("%s: recover %d %s", form, rc, out.String())
		}
	}
	if opened != 0 {
		t.Fatalf("the terminal was opened %d times on a rented host", opened)
	}
}

// Decision 7: the guided recovery covers the three losses, with this miner's own values in its commands.
func TestWalletRecoverCoversTheThreeCases(t *testing.T) {
	s, _ := recoveryTree(t, "wallet")
	for _, c := range []string{"machine", "passphrase"} {
		var out bytes.Buffer
		if rc := walletRecoverCLI([]string{"--case", c, "--config", s.conf, "--networks", s.nets, "--keydir", s.keydir}, os.Getenv, &out); rc != 0 {
			t.Fatalf("%s: %d", c, rc)
		}
		for _, want := range []string{"--network mainnet --owner " + s.owner, "docker exec -it dendra-miner-mainnet-miner-1 dendra-miner wallet sign", "stake"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("%s does not say %q:\n%s", c, want, out.String())
			}
		}
	}
	for _, k := range []struct {
		words string
		rc    int
		says  string
	}{{cliOwnerWords, 0, "the paper is right"}, {cliOtherWords, exitFailed, "not the owner"}} {
		term := &cliTerm{lines: []string{"yes"}, hidden: strings.Fields(k.words)}
		onTerm(t, term)
		var out bytes.Buffer
		if rc := walletRecoverCLI([]string{"--case", "wallet", "--config", s.conf}, os.Getenv, &out); rc != k.rc || !strings.Contains(term.shown.String(), k.says) {
			t.Fatalf("wallet case: rc %d\n%s", rc, term.shown.String())
		}
		if !strings.Contains(out.String(), "dendrad keys add wallet --recover") {
			t.Fatal(out.String())
		}
	}
}

// The recovery that checks the words confines the process before the first word is read, as create and sign do
// (walletConfine: not dumpable, no core file, the memory locked where the limit allows).
func TestWalletRecoverConfinesBeforeTheWords(t *testing.T) {
	s := newSignTree(t)
	term := &cliTerm{lines: []string{"yes"}, hidden: strings.Fields(cliOwnerWords)}
	onTerm(t, term)
	saved := walletConfine
	at := -1
	walletConfine = func(wallet.Terminal) { at = term.asked }
	t.Cleanup(func() { walletConfine = saved })
	var out bytes.Buffer
	if rc := walletRecoverCLI([]string{"--case", "wallet", "--config", s.conf}, os.Getenv, &out); rc != 0 {
		t.Fatalf("rc %d: %s", rc, term.shown.String())
	}
	if at != 0 {
		t.Fatalf("the process was confined after %d words were read (-1: never)", at)
	}
}
