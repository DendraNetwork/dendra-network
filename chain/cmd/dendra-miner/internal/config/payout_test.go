package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func encodeAddr(t *testing.T, hrp string, raw []byte) string {
	t.Helper()
	a, err := bech32.ConvertAndEncode(hrp, raw)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// oneOff is addr with one data character replaced by another of the bech32 alphabet: the checksum no longer holds.
func oneOff(addr string) string {
	i := len("dendra1") + 5
	c := byte('q')
	if addr[i] == 'q' {
		c = 'p'
	}
	return addr[:i] + string(c) + addr[i+1:]
}

// paddedAddr is a 32-byte address whose last character also sets one of the four padding bits that the 5-bit groups
// leave over (BIP-173): the checksum holds, but the chain's decoder (ConvertBits without padding) refuses it. The
// checksum is computed here, by BIP-173's polymod, so that the bench does not lean on the decoder it checks.
func paddedAddr(raw []byte, pad byte) string {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	var data []byte
	acc, bits := 0, 0
	for _, b := range raw {
		acc = acc<<8 | int(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			data = append(data, byte(acc>>bits&31))
		}
	}
	data = append(data, byte(acc<<(5-bits)&31)|pad)
	hrp := "dendra"
	var values []byte
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]>>5)
	}
	values = append(values, 0)
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]&31)
	}
	values = append(append(values, data...), 0, 0, 0, 0, 0, 0)
	gen := []int{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := 1
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ int(v)
		for i := 0; i < 5; i++ {
			if top>>i&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	chk ^= 1
	out := hrp + "1"
	for _, d := range data {
		out += string(charset[d])
	}
	for i := 0; i < 6; i++ {
		out += string(charset[chk>>(5*(5-i))&31])
	}
	return out
}

// walletCases are the payout addresses both readers are compared on, each with whether the chain records it.
func walletCases(t *testing.T) []struct {
	name, value string
	ok          bool
} {
	key := encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 20))
	derived := encodeAddr(t, "dendra", bytes.Repeat([]byte{9}, 32))
	if twin := paddedAddr(bytes.Repeat([]byte{9}, 32), 0); twin != derived {
		t.Fatalf("the bench's encoder gives %s, the SDK's %s", twin, derived)
	}
	return []struct {
		name, value string
		ok          bool
	}{
		{"key", key, true},
		{"derived", derived, true},
		{"one-off", oneOff(key), false},
		{"one-off-derived", oneOff(derived), false},
		{"padding-set", paddedAddr(bytes.Repeat([]byte{9}, 32), 1), false},
		{"truncated", key[:len(key)-1], false},
		{"upper", strings.ToUpper(key), false},
		{"mixed", "D" + key[1:], false},
		{"other-chain", encodeAddr(t, "cosmos", bytes.Repeat([]byte{7}, 20)), false},
		{"short", encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 16)), false},
		{"long", encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 33)), false},
		{"module-jobs", encodeAddr(t, "dendra", authtypes.NewModuleAddress(jobstypes.ModuleName)), false},
		{"module-emission", encodeAddr(t, "dendra", authtypes.NewModuleAddress("emission")), false},
		{"module-fee", encodeAddr(t, "dendra", authtypes.NewModuleAddress("fee_collector")), false},
		{"not-bech32", "dendra1" + strings.Repeat("b", 38), false},
		{"no-separator", "dendra" + strings.Repeat("q", 39), false},
	}
}

// The miner reader takes a wallet the chain records, and refuses, with a reason, every address the chain would refuse
// or that would pay no one: one character off, another spelling, another chain, another length, a module account.
func TestWalletSettingIsThePayoutRule(t *testing.T) {
	for _, c := range walletCases(t) {
		why := PayoutAddressWhy(c.value)
		s, err := Parse("probe.conf", []byte("wallet="+c.value+"\n"))
		if (why == "") != c.ok || (err == nil) != c.ok {
			t.Errorf("%s %q: why %q, parse %v, want accepted %v", c.name, c.value, why, err, c.ok)
		}
		if c.ok && s.Wallet != c.value {
			t.Errorf("%s: read back %q", c.name, s.Wallet)
		}
	}
	if s, err := Parse("probe.conf", []byte("wallet=\n")); err != nil || s.Wallet != "" {
		t.Fatalf("an empty wallet is not the default: %v %q", err, s.Wallet)
	}
	if Defaults["wallet"] != "" {
		t.Fatalf("the default wallet is %q", Defaults["wallet"])
	}
}

// runEnv is installerTree.run with more environment.
func runEnv(t *testing.T, tr *installerTree, env []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(tr.root, "deploy", "mainnet-miner", "install.sh")}, args...)...)
	cmd.Env = append([]string{"PATH=" + tr.bin + ":" + os.Getenv("PATH"), "HOME=" + tr.home, "TMPDIR=" + tr.home, "CALLS=" + tr.calls}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, stdout.String(), stderr.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), stdout.String(), stderr.String()
	default:
		t.Fatalf("install.sh did not start: %v", err)
		return -1, "", ""
	}
}

// For each wallet, given as --wallet or as DENDRA_PAYOUT_ADDRESS, the installer's plan and the miner's reader agree.
func TestInstallerAndMinerAgreeOnTheWallet(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	// This machine's key registers the miner (R273), so the wallet signs nothing and the case measures the payout
	// rule alone; in the owner mode a derived account cannot be the owner (TestInstallerOwnerIsTheWallet).
	base := []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off"}
	for _, c := range walletCases(t) {
		_, perr := Parse("probe.conf", []byte("wallet="+c.value+"\n"))
		rc, _, stderr := runEnv(t, tr, nil, append(base, "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", c.value)...)
		if (rc == 0) != (perr == nil) || (rc == 0) != c.ok {
			t.Errorf("--wallet %s %q: installer exit %d (%s), miner reader %v", c.name, c.value, rc, strings.TrimSpace(stderr), perr)
		}
		rc, _, stderr = runEnv(t, tr, []string{"DENDRA_PAYOUT_ADDRESS=" + c.value}, append(base, "--dir", filepath.Join(t.TempDir(), "x"))...)
		if (rc == 0) != c.ok {
			t.Errorf("DENDRA_PAYOUT_ADDRESS %s %q: installer exit %d (%s)", c.name, c.value, rc, strings.TrimSpace(stderr))
		}
	}
}

// The installer writes the wallet it was given, from --wallet first, else from DENDRA_PAYOUT_ADDRESS, else --owner,
// and no owner: this machine's key registers the miner (R273). In the owner mode (--owner-signs) it writes the owner
// too: --owner, else the wallet (R257). Its plan says who owns and who is paid. Without either it refuses
// (TestInstallerRefusesWithoutAWallet).
func TestInstallerWritesTheWallet(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	image := "registry.example.invalid/dendra/miner-go@sha256:" + installerDigest
	key := encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 20))
	other := encodeAddr(t, "dendra", bytes.Repeat([]byte{8}, 20))
	cases := []struct {
		name  string
		env   []string
		args  []string
		want  string
		owner string
		plan  string
	}{
		{"flag", nil, []string{"--wallet", key}, key, "", "paid to          " + key + " (from --wallet)"},
		{"env", []string{"DENDRA_PAYOUT_ADDRESS=" + key}, nil, key, "", "paid to          " + key + " (from DENDRA_PAYOUT_ADDRESS)"},
		{"flag-first", []string{"DENDRA_PAYOUT_ADDRESS=" + other}, []string{"--wallet", key}, key, "", "paid to          " + key + " (from --wallet)"},
		{"owner-is-the-wallet", nil, []string{"--owner", other}, other, "", "paid to          " + other + " (from --owner)"},
		{"owner-mode-flag", nil, []string{"--owner-signs", "--wallet", key}, key, key, "paid to          " + key},
		{"owner-and-wallet", nil, []string{"--owner-signs", "--owner", other, "--wallet", key}, key, other, "paid to          " + key},
		// Owner mode without a wallet: the kit writes the owner as payout_address when the chain would record it
		// (payoutOf), and the plan says so; an owner the chain would not record is refused (OwnerAddressWhy).
		{"owner", nil, []string{"--owner-signs", "--owner", other}, "", other, "paid to          the owner " + other},
	}
	for _, c := range cases {
		dir := filepath.Join(t.TempDir(), "inst")
		args := append([]string{"--network", "testnet", "--image", image, "--model", "testmodel:1b", "--judge", "off", "--dir", dir, "--yes"}, c.args...)
		rc, stdout, stderr := runEnv(t, tr, c.env, args...)
		if rc != 0 {
			t.Fatalf("%s: install.sh exit %d: %s", c.name, rc, stderr)
		}
		conf := filepath.Join(dir, "dendra-guard-test", "dendra-miner.conf")
		s, err := Load(conf)
		if err != nil {
			t.Fatalf("%s: the miner refuses the settings file: %v", c.name, err)
		}
		if s.Wallet != c.want {
			t.Fatalf("%s: wallet read back %q, want %q", c.name, s.Wallet, c.want)
		}
		raw, _ := os.ReadFile(conf)
		if c.want == "" && strings.Contains(string(raw), "wallet=") {
			t.Fatalf("%s: a wallet line was written:\n%s", c.name, raw)
		}
		if plan := stdout + stderr; !strings.Contains(plan, c.plan) {
			t.Fatalf("%s: the plan does not say %q:\n%s", c.name, c.plan, plan)
		}
		named := strings.Contains(stdout+stderr, "owner            "+c.owner+" (from ")
		if c.owner == "" {
			named = !strings.Contains(stdout+stderr, "owner            ")
		}
		if s.Owner != c.owner || !named {
			t.Fatalf("%s: owner read back %q, want %q, and the plan names it:\n%s", c.name, s.Owner, c.owner, stdout+stderr)
		}
	}
}

// A wallet of several words, a recovery phrase pasted in the wrong field, is refused and never printed, nor written.
func TestInstallerRefusesAPhraseWithoutPrintingIt(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	phrase := "zebra canyon velvet orbit"
	base := []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off"}
	for _, env := range [][]string{nil, {"DENDRA_PAYOUT_ADDRESS=" + phrase}} {
		args := append(base, "--dir", filepath.Join(t.TempDir(), "x"))
		if env == nil {
			args = append(args, "--wallet", phrase)
		}
		rc, stdout, stderr := runEnv(t, tr, env, args...)
		if rc == 0 || !strings.Contains(stderr, "recovery phrase") {
			t.Fatalf("a phrase was not refused (exit %d): %s", rc, stderr)
		}
		for _, w := range strings.Fields(phrase) {
			if strings.Contains(stdout+stderr, w) {
				t.Fatalf("the refusal prints a word of the phrase (%q):\n%s%s", w, stdout, stderr)
			}
		}
	}
	// Other secrets pasted in the field, and a phrase typed without quotes: refused, and no part of them printed.
	key := strings.Repeat("a1b2c3d4", 8)
	secrets := []struct {
		name   string
		args   []string
		pieces []string
	}{
		{"hex-key", []string{"--wallet", key}, []string{key[:16]}},
		{"0x-key", []string{"--wallet", "0x" + key}, []string{key[:16]}},
		{"commas", []string{"--wallet", "zebra,canyon,velvet,orbit"}, []string{"zebra", "canyon"}},
		{"no-break-spaces", []string{"--wallet", "zebra\u00a0canyon\u00a0velvet\u00a0orbit"}, []string{"zebra", "canyon"}},
		{"dashes", []string{"--wallet", "zebra-canyon-velvet-orbit"}, []string{"zebra", "canyon"}},
		{"unquoted", []string{"--wallet", "zebra", "canyon", "velvet", "orbit"}, []string{"zebra", "canyon", "velvet"}},
	}
	for _, c := range secrets {
		rc, stdout, stderr := runEnv(t, tr, nil, append(append([]string{}, base...), append([]string{"--dir", filepath.Join(t.TempDir(), "x")}, c.args...)...)...)
		if rc == 0 {
			t.Fatalf("%s: accepted", c.name)
		}
		for _, p := range c.pieces {
			if strings.Contains(stdout+stderr, p) {
				t.Fatalf("%s: the refusal prints %q:\n%s%s", c.name, p, stdout, stderr)
			}
		}
	}
	// An address one character off is still printed, so that the operator sees which one was refused.
	addr := oneOff(encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 20)))
	if rc, _, stderr := runEnv(t, tr, nil, append(append([]string{}, base...), "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", addr)...); rc == 0 || !strings.Contains(stderr, addr) {
		t.Fatalf("an address one character off: exit %d, %s", rc, stderr)
	}
}

// The installer's list of module accounts is the chain's: each name of x/jobs/types/payee.go::ChainModuleAccounts,
// in its order, at the address the SDK derives for it.
func TestInstallerModuleAccountsAreTheChains(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(installerRoot(t), "deploy", "mainnet-miner", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^PAYOUT_MODULES="([^"]*)"$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("install.sh has no PAYOUT_MODULES line")
	}
	var want []string
	for _, name := range jobstypes.ChainModuleAccounts {
		want = append(want, encodeAddr(t, "dendra", authtypes.NewModuleAddress(name)))
	}
	if got := strings.Fields(string(m[1])); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("install.sh lists\n%q\nthe chain declares\n%q", got, want)
	}
}

// The public registry of the project's accounts (chain/project-accounts.json) lists every module account of the
// chain as a protocol account, a module account, at the address derived from its name: the installer writes them all
// (PAYOUT_MODULES), and dendra/onchain-staging/dendra_project_accounts_guard.py refuses an address of the published
// code that the registry does not list. Each entry is derived here from x/jobs/types/payee.go::ChainModuleAccounts, so
// the registry copies no value that nothing reads.
func TestRegistryListsTheChainsModuleAccounts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(installerRoot(t), "chain", "project-accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Protocol []struct {
			Address, Kind string
		} `json:"protocol_accounts"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, e := range reg.Protocol {
		listed[e.Address] = e.Kind
	}
	for _, name := range jobstypes.ChainModuleAccounts {
		addr := encodeAddr(t, "dendra", authtypes.NewModuleAddress(name))
		if kind, ok := listed[addr]; !ok || kind != "module account" {
			t.Errorf("the module account of %s (%s) is not in the registry as a module account (kind %q)", name, addr, kind)
		}
	}
}
