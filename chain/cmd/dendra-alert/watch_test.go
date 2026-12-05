package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The balance check and the disk check, through the settings, the check itself and a full pass (the fixture of
// main_test.go: webhook, state file, de-duplication). Nothing reaches a real network or a real disk: the bank is a
// server on loopback and statfs is a function the test injects.

// ------------------------------------------------------------------------------------------ addresses

// testAddr makes a dendra1 address with a valid bech32 checksum from 20 bytes that start at seed.
func testAddr(seed byte) string {
	var data []byte
	acc, bits := 0, 0
	for i := 0; i < 20; i++ {
		acc = acc<<8 | int(seed+byte(i))
		bits += 8
		for bits >= 5 {
			bits -= 5
			data = append(data, byte(acc>>bits)&31)
		}
	}
	if bits > 0 {
		data = append(data, byte(acc<<(5-bits))&31)
	}
	const hrp = "dendra"
	var values []byte
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]>>5)
	}
	values = append(values, 0)
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]&31)
	}
	values = append(append(values, data...), 0, 0, 0, 0, 0, 0)
	mod := bech32Polymod(values) ^ 1
	for i := 0; i < 6; i++ {
		data = append(data, byte(mod>>(5*(5-i)))&31)
	}
	var b strings.Builder
	b.WriteString(hrp + "1")
	for _, d := range data {
		b.WriteByte(bech32Charset[d])
	}
	return b.String()
}

var (
	accountsAddr = testAddr(1)
	workloadAddr = testAddr(77)
)

func TestTestAddrIsValid(t *testing.T) {
	for _, a := range []string{accountsAddr, workloadAddr} {
		if len(a) != 45 || !validBech32(a, "dendra") {
			t.Fatalf("the test address %q is not valid", a)
		}
	}
}

// ------------------------------------------------------------------------------------------- settings

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func baseEnv(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	m := map[string]string{"HOME": t.TempDir()}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestBalanceSettingsAcceptWholePairsOrNone(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv(t, nil)))
	if err != nil || len(c.balances) != 0 {
		t.Fatalf("no pair set must load with nothing watched: %v %+v", err, c.balances)
	}
	c, err = loadConfig(envOf(baseEnv(t, map[string]string{
		setAccountsAddr: accountsAddr, setAccountsMin: "500000", setWorkloadAddr: workloadAddr, setWorkloadMin: "6000000"})))
	if err != nil || len(c.balances) != 2 {
		t.Fatalf("both pairs: %v %+v", err, c.balances)
	}
	if b := c.balances[0]; b.label != "accounts" || b.addr != accountsAddr || b.min.String() != "500000" {
		t.Errorf("accounts: %+v", b)
	}
	if b := c.balances[1]; b.label != "workload" || b.addr != workloadAddr || b.min.String() != "6000000" {
		t.Errorf("workload: %+v", b)
	}
	c, err = loadConfig(envOf(baseEnv(t, map[string]string{setWorkloadAddr: workloadAddr, setWorkloadMin: "1" + strings.Repeat("0", 30)})))
	if err != nil || len(c.balances) != 1 || c.balances[0].label != "workload" || len(c.balances[0].min.String()) != 31 {
		t.Errorf("one pair, a threshold beyond 64 bits: %v %+v", err, c.balances)
	}
}

func TestBalanceSettingsRefusals(t *testing.T) {
	// Flip one character of the data: the checksum no longer verifies.
	flipped := accountsAddr[:20] + string(map[bool]byte{true: 'q', false: 'p'}[accountsAddr[20] != 'q']) + accountsAddr[21:]
	cases := []struct {
		name string
		env  map[string]string
		want string // the variable the message must name
	}{
		{"accounts address without threshold", map[string]string{setAccountsAddr: accountsAddr}, setAccountsMin},
		{"accounts threshold without address", map[string]string{setAccountsMin: "500000"}, setAccountsAddr},
		{"workload address without threshold", map[string]string{setWorkloadAddr: workloadAddr}, setWorkloadMin},
		{"workload threshold without address", map[string]string{setWorkloadMin: "6000000"}, setWorkloadAddr},
		{"address that is not bech32", map[string]string{setAccountsAddr: "dendra1notanaddress", setAccountsMin: "5"}, setAccountsAddr},
		{"address of another prefix", map[string]string{setWorkloadAddr: "cosmos" + workloadAddr[6:], setWorkloadMin: "5"}, setWorkloadAddr},
		{"address with a wrong checksum", map[string]string{setAccountsAddr: flipped, setAccountsMin: "5"}, setAccountsAddr},
		{"address in capitals", map[string]string{setWorkloadAddr: strings.ToUpper(workloadAddr), setWorkloadMin: "5"}, setWorkloadAddr},
		{"address too short", map[string]string{setAccountsAddr: accountsAddr[:44], setAccountsMin: "5"}, setAccountsAddr},
		{"address of a 32-byte key, checksum valid", map[string]string{setAccountsAddr: bech32Of("dendra", 52), setAccountsMin: "5"}, setAccountsAddr},
		{"address of a 19-byte key, checksum valid", map[string]string{setWorkloadAddr: bech32Of("dendra", 31), setWorkloadMin: "5"}, setWorkloadAddr},
		{"address with a trailing newline", map[string]string{setAccountsAddr: accountsAddr + "\n", setAccountsMin: "5"}, setAccountsAddr},
		{"threshold zero", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "0"}, setAccountsMin},
		{"threshold negative", map[string]string{setWorkloadAddr: workloadAddr, setWorkloadMin: "-5"}, setWorkloadMin},
		{"threshold fractional", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "1.5"}, setAccountsMin},
		{"threshold text", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "lots"}, setAccountsMin},
		{"threshold with a unit", map[string]string{setWorkloadAddr: workloadAddr, setWorkloadMin: "6000000udndr"}, setWorkloadMin},
		{"threshold with leading zeros", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "007"}, setAccountsMin},
		{"threshold with a plus", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "+7"}, setAccountsMin},
		{"threshold in hex", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "0x10"}, setAccountsMin},
		{"threshold of a thousand digits", map[string]string{setAccountsAddr: accountsAddr, setAccountsMin: "1" + strings.Repeat("0", 999)}, setAccountsMin},
		{"REST address that is not http", map[string]string{setRESTURL: "ftp://x"}, setRESTURL},
	}
	for _, c := range cases {
		_, err := loadConfig(envOf(baseEnv(t, c.env)))
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the message must name %s: %v", c.name, c.want, err)
		}
		// Half a pair is named as such, not as a malformed value.
		if strings.Contains(c.name, " without ") && !strings.Contains(err.Error(), "set both or neither") {
			t.Errorf("%s: the message must say the pair is half set: %v", c.name, err)
		}
	}
}

// bech32Of writes a lowercase bech32 string under hrp with n groups of data and a checksum that verifies, so that
// only its length can be wrong.
func bech32Of(hrp string, n int) string {
	values := make([]byte, 0, len(hrp)*2+1+n+6)
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]>>5)
	}
	values = append(values, 0)
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]&31)
	}
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i*7+3) & 31
	}
	values = append(values, data...)
	mod := bech32Polymod(append(values, 0, 0, 0, 0, 0, 0)) ^ 1
	var b strings.Builder
	b.WriteString(hrp + "1")
	for _, d := range data {
		b.WriteByte(bech32Charset[d])
	}
	for i := 0; i < 6; i++ {
		b.WriteByte(bech32Charset[(mod>>uint(5*(5-i)))&31])
	}
	return b.String()
}

// The helper is right: a 20-byte key written by it is accepted, so the length cases above fail on the length alone.
func TestBech32OfWritesAValidAddress(t *testing.T) {
	if a := bech32Of("dendra", 32); !validBech32(a, "dendra") {
		t.Fatalf("bech32Of wrote %s, which validBech32 refuses", a)
	}
}

// A good pair next to a bad one refuses too: the bad pair is not left out.
func TestBalanceSettingsOneBadPairRefusesTheStart(t *testing.T) {
	_, err := loadConfig(envOf(baseEnv(t, map[string]string{
		setAccountsAddr: accountsAddr, setAccountsMin: "500000", setWorkloadAddr: workloadAddr})))
	if err == nil || !strings.Contains(err.Error(), setWorkloadMin) {
		t.Errorf("a good accounts pair must not hide a half workload pair: %v", err)
	}
}

func TestBalanceSettingsComeFromTheSettingsFileToo(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(home+"/.dendra-alert", 0o700); err != nil {
		t.Fatal(err)
	}
	text := setAccountsAddr + "=" + accountsAddr + "\n" + setAccountsMin + "=500000\n"
	if err := os.WriteFile(home+"/.dendra-alert/settings", []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(envOf(map[string]string{"HOME": home}))
	if err != nil || len(c.balances) != 1 {
		t.Fatalf("%v %+v", err, c.balances)
	}
}

func TestWatchSettingsAreDocumented(t *testing.T) {
	help := settingsHelp()
	for _, name := range []string{setRESTURL, setAccountsAddr, setAccountsMin, setWorkloadAddr, setWorkloadMin,
		setDiskPath, setDiskMaxPct, setDiskMinGiB} {
		if !strings.Contains(help, name) {
			t.Errorf("%s is not in the help", name)
		}
	}
}

// ------------------------------------------------------------------------------------------ the bank

type bankFake struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	route map[string]func() (int, string) // by address
	calls []string
}

func newBankFake(t *testing.T) *bankFake {
	t.Helper()
	b := &bankFake{t: t, route: map[string]func() (int, string){}}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.calls = append(b.calls, r.Method+" "+r.URL.RequestURI())
		b.mu.Unlock()
		const pre, post = "/cosmos/bank/v1beta1/balances/", "/by_denom"
		p := r.URL.Path
		if !strings.HasPrefix(p, pre) || !strings.HasSuffix(p, post) || r.URL.Query().Get("denom") != "udndr" {
			w.WriteHeader(404)
			return
		}
		b.mu.Lock()
		f := b.route[strings.TrimSuffix(strings.TrimPrefix(p, pre), post)]
		b.mu.Unlock()
		if f == nil {
			w.WriteHeader(404)
			return
		}
		code, body := f()
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *bankFake) amount(addr, amount string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.route[addr] = func() (int, string) {
		return 200, fmt.Sprintf(`{"balance":{"denom":"udndr","amount":%q}}`, amount)
	}
}

func (b *bankFake) body(addr string, code int, body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.route[addr] = func() (int, string) { return code, body }
}

// watch turns the check on for both keys on the fixture, against the fake bank.
func (f *fixture) watch(b *bankFake, extra map[string]string) {
	f.t.Helper()
	m := map[string]string{setRESTURL: b.srv.URL, setAccountsAddr: accountsAddr, setAccountsMin: "500000",
		setWorkloadAddr: workloadAddr, setWorkloadMin: "6000000"}
	for k, v := range extra {
		m[k] = v
	}
	f.checkOn("proof,interval", m)
}

func TestBalanceUnderEqualAndAbove(t *testing.T) {
	cases := []struct {
		name           string
		accounts, load string
		wantAccounts   bool
		wantWorkload   bool
		accountsSeenAs string
		workloadSeenAs string
	}{
		{"both above", "500001", "6000001", false, false, "", ""},
		{"both equal", "500000", "6000000", false, false, "", ""},
		{"accounts one under", "499999", "6000000", true, false, "holds 499,999 udndr, under its threshold of 500,000 udndr", ""},
		{"workload one under", "500000", "5999999", false, true, "", "holds 5,999,999 udndr, under its threshold of 6,000,000 udndr"},
		{"both under, a balance of zero", "0", "1", true, true, "holds 0 udndr, under its threshold of 500,000 udndr", "holds 1 udndr, under its threshold of 6,000,000 udndr"},
		{"far above, beyond 64 bits", "123456789012345678901234567890", "99999999999999999999999999999", false, false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.healthy()
			b := newBankFake(t)
			b.amount(accountsAddr, c.accounts)
			b.amount(workloadAddr, c.load)
			f.watch(b, nil)
			if code := f.run(); code != 0 {
				t.Fatalf("exit %d", code)
			}
			var gotA, gotW string
			for _, m := range f.messages() {
				switch {
				case strings.Contains(m, "firing balance-accounts"):
					gotA = m
				case strings.Contains(m, "firing balance-workload"):
					gotW = m
				default:
					t.Errorf("a message that is not a balance alert: %q", m)
				}
			}
			if (gotA != "") != c.wantAccounts || (gotW != "") != c.wantWorkload {
				t.Fatalf("accounts alert %v (want %v), workload alert %v (want %v): %q", gotA != "", c.wantAccounts, gotW != "", c.wantWorkload, f.messages())
			}
			if c.wantAccounts {
				contains(t, "accounts", gotA, "The accounts key "+accountsAddr+" "+c.accountsSeenAs+".")
			}
			if c.wantWorkload {
				contains(t, "workload", gotW, "The workload key "+workloadAddr+" "+c.workloadSeenAs+".")
			}
		})
	}
}

// A threshold beyond 64 bits is compared as a whole number: one under it fires, the threshold itself does not.
func TestBalanceComparisonIsBigIntSafe(t *testing.T) {
	huge := "1" + strings.Repeat("0", 30)
	under := strings.Repeat("9", 30)
	for _, c := range []struct {
		amount string
		fires  bool
	}{{huge, false}, {under, true}} {
		f := newFixture(t)
		f.healthy()
		b := newBankFake(t)
		b.amount(workloadAddr, c.amount)
		f.setConfig(map[string]string{setSkip: "proof,interval", setRESTURL: b.srv.URL, setWorkloadAddr: workloadAddr, setWorkloadMin: huge})
		f.run()
		if got := len(f.messages()) == 1; got != c.fires {
			t.Errorf("amount %s against %s: fired %v, want %v: %q", c.amount, huge, got, c.fires, f.messages())
		}
	}
}

func TestBalanceUnreadableIsAnAlertNotAZero(t *testing.T) {
	cases := map[string]struct {
		code int
		body string
	}{
		"HTTP error":        {500, "unavailable"},
		"not JSON":          {200, "<html>"},
		"empty object":      {200, `{}`},
		"null balance":      {200, `{"balance":null}`},
		"no amount":         {200, `{"balance":{"denom":"udndr"}}`},
		"no denom":          {200, `{"balance":{"amount":"900000000"}}`},
		"another denom":     {200, `{"balance":{"denom":"uatom","amount":"900000000"}}`},
		"amount text":       {200, `{"balance":{"denom":"udndr","amount":"lots"}}`},
		"amount negative":   {200, `{"balance":{"denom":"udndr","amount":"-1"}}`},
		"amount fractional": {200, `{"balance":{"denom":"udndr","amount":"1.5"}}`},
		"amount empty":      {200, `{"balance":{"denom":"udndr","amount":""}}`},
		"amount null":       {200, `{"balance":{"denom":"udndr","amount":null}}`},
		"amount in hex":     {200, `{"balance":{"denom":"udndr","amount":"0x10"}}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.healthy()
			b := newBankFake(t)
			b.amount(accountsAddr, "9000000")
			b.body(workloadAddr, c.code, c.body)
			f.watch(b, nil)
			f.run()
			m := f.messages()
			if len(m) != 1 || !strings.Contains(m[0], "firing balance-workload") {
				t.Fatalf("messages: %q", m)
			}
			contains(t, name, m[0], "The balance of the workload key "+workloadAddr+" is ?: it cannot be read")
			if strings.Contains(m[0], "holds") {
				t.Errorf("an unreadable balance was written as a figure: %q", m[0])
			}
		})
	}
}

func TestBalanceAlertIsDeduplicatedRepeatedAndResolved(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	b := newBankFake(t)
	b.amount(accountsAddr, "400000")
	b.amount(workloadAddr, "7000000")
	f.watch(b, nil)
	f.run()
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing balance-accounts") {
		t.Fatalf("first pass: %q", m)
	}
	// The balance falls further: same alert, no new message (the fingerprint does not carry the figure).
	b.amount(accountsAddr, "300000")
	f.advance(5 * time.Minute)
	f.run()
	if len(f.messages()) != 1 {
		t.Fatalf("a second pass under the threshold must not post again: %q", f.messages())
	}
	// A reminder after the repeat interval, with the current figure.
	f.advance(13 * time.Hour)
	touchPayout(t, f) // the payout cron logged meanwhile, so that no other alert mixes in
	f.run()
	m := f.messages()
	if len(m) != 2 || !strings.Contains(m[1], "still firing balance-accounts") || !strings.Contains(m[1], "holds 300,000 udndr") {
		t.Fatalf("reminder: %q", m)
	}
	// Unreadable after low: the same key, changed, not resolved.
	touchPayout(t, f)
	b.body(accountsAddr, 500, "down")
	f.advance(5 * time.Minute)
	f.run()
	m = f.messages()
	if len(m) != 3 || !strings.Contains(m[2], "changed balance-accounts") || strings.Contains(m[2], "resolved") {
		t.Fatalf("low then unreadable: %q", m)
	}
	// Topped up: resolved.
	b.amount(accountsAddr, "500000")
	f.advance(5 * time.Minute)
	f.run()
	m = f.messages()
	if len(m) != 4 || !strings.Contains(m[3], "resolved balance-accounts") {
		t.Fatalf("recovery: %q", m)
	}
}

// touchPayout dates the payout log at the clock of the fixture: the payout check counts a log older than a few hours as silent.
func touchPayout(t *testing.T, f *fixture) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock); err != nil {
		t.Fatal(err)
	}
}

func TestBalanceCheckIsQuietWhenNothingIsWatched(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	b := newBankFake(t)
	f.setConfig(map[string]string{setSkip: "proof,interval", setRESTURL: b.srv.URL})
	f.run()
	if len(f.messages()) != 0 || len(b.calls) != 0 {
		t.Errorf("messages %q, bank calls %v", f.messages(), b.calls)
	}
	// Left out by the owner: no read, no message.
	f2 := newFixture(t)
	f2.healthy()
	b2 := newBankFake(t)
	b2.amount(accountsAddr, "1")
	f2.watch(b2, map[string]string{setSkip: "proof,interval,balance"})
	f2.run()
	if len(f2.messages()) != 0 || len(b2.calls) != 0 {
		t.Errorf("a skipped balance check read or posted: %q %v", f2.messages(), b2.calls)
	}
}

func TestBalanceRequestIsAGETOnTheUdndrBalance(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	b := newBankFake(t)
	b.amount(accountsAddr, "9000000")
	b.amount(workloadAddr, "9000000")
	f.watch(b, nil)
	f.run()
	want := map[string]bool{
		"GET /cosmos/bank/v1beta1/balances/" + accountsAddr + "/by_denom?denom=udndr": true,
		"GET /cosmos/bank/v1beta1/balances/" + workloadAddr + "/by_denom?denom=udndr": true,
	}
	if len(b.calls) != 2 {
		t.Fatalf("calls: %v", b.calls)
	}
	for _, c := range b.calls {
		if !want[c] {
			t.Errorf("unexpected request %s", c)
		}
	}
}

// ---------------------------------------------------------------------------------------------- disk

const (
	diskBS     = 4096
	diskGiBBlk = (1 << 30) / diskBS
)

// diskOf builds a file system of totalGiB with usedBlocks used; the rest is free and available.
func diskOf(totalGiB, usedBlocks uint64) diskStat {
	blocks := totalGiB * diskGiBBlk
	return diskStat{device: 1, blockSize: diskBS, blocks: blocks, free: blocks - usedBlocks, avail: blocks - usedBlocks}
}

// diskPct is a file system of 1000 GiB with exactly pct percent of its blocks used.
func diskPct(pct uint64) diskStat {
	blocks := uint64(1000) * diskGiBBlk
	return diskOf(1000, blocks/100*pct)
}

func (f *fixture) diskIs(st diskStat, err error) {
	st.device = 1
	f.app.statfs = func(string) (diskStat, error) { return st, err }
}

func diskApp(t *testing.T, extra map[string]string, st diskStat, err error) checkResult {
	t.Helper()
	cfg, e := loadConfig(envOf(baseEnv(t, extra)))
	if e != nil {
		t.Fatal(e)
	}
	a := newApp(cfg, os.Stderr)
	a.nodeRoot = t.TempDir()
	if extra[setDiskPath] == "" {
		a.cfg.diskPath = a.nodeRoot
	}
	st.device = 1
	a.statfs = func(path string) (diskStat, error) {
		if path != a.cfg.diskPath {
			t.Fatalf("disk fixture probed %q outside %q", path, a.cfg.diskPath)
		}
		return st, err
	}
	return a.checkDisk()
}

func TestDiskPercentThresholdUnderAtAbove(t *testing.T) {
	for _, c := range []struct {
		name string
		st   diskStat
		fire bool
	}{
		{"74 percent", diskPct(74), false},
		{"75 percent exactly", diskPct(75), true},
		{"76 percent", diskPct(76), true},
		{"one block over 74 percent rounds up to 75, as df does", diskOf(1000, 1000*diskGiBBlk/100*74+1), true},
		{"99 percent", diskPct(99), true},
	} {
		r := diskApp(t, nil, c.st, nil)
		if r.Err != nil || (len(r.Findings) == 1) != c.fire {
			t.Errorf("%s: findings %+v err %v, want fire=%v", c.name, r.Findings, r.Err, c.fire)
			continue
		}
		if c.fire && r.Findings[0].Fingerprint != "early" {
			t.Errorf("%s: fingerprint %q, want early (plenty of space is free)", c.name, r.Findings[0].Fingerprint)
		}
	}
}

func TestDiskFreeFloorUnderAtAbove(t *testing.T) {
	// A limit of 100 percent isolates the floor: the disk is 90 percent used in each case.
	env := map[string]string{setDiskMaxPct: "100"}
	total := uint64(100)
	for _, c := range []struct {
		name  string
		avail uint64 // blocks
		fire  bool
	}{
		{"11 GiB free", 11 * diskGiBBlk, false},
		{"10 GiB free exactly", 10 * diskGiBBlk, false},
		{"one block under 10 GiB", 10*diskGiBBlk - 1, true},
		{"1 GiB free", diskGiBBlk, true},
		{"nothing free", 0, true},
	} {
		blocks := total * diskGiBBlk
		st := diskStat{blockSize: diskBS, blocks: blocks, free: c.avail, avail: c.avail}
		r := diskApp(t, env, st, nil)
		if r.Err != nil || (len(r.Findings) == 1) != c.fire {
			t.Errorf("%s: findings %+v err %v, want fire=%v", c.name, r.Findings, r.Err, c.fire)
			continue
		}
		if c.fire && r.Findings[0].Fingerprint != "urgent" {
			t.Errorf("%s: fingerprint %q, want urgent", c.name, r.Findings[0].Fingerprint)
		}
	}
	// The floor is a setting.
	st := diskStat{blockSize: diskBS, blocks: 100 * diskGiBBlk, free: 20 * diskGiBBlk, avail: 20 * diskGiBBlk}
	if r := diskApp(t, map[string]string{setDiskMaxPct: "100", setDiskMinGiB: "21"}, st, nil); len(r.Findings) != 1 {
		t.Errorf("a floor of 21 GiB must fire with 20 GiB free: %+v", r)
	}
	if r := diskApp(t, map[string]string{setDiskMaxPct: "100", setDiskMinGiB: "20"}, st, nil); len(r.Findings) != 0 {
		t.Errorf("a floor of 20 GiB must not fire with 20 GiB free: %+v", r)
	}
}

// Reserved blocks are not available: free is Bavail, not Bfree, as df shows it.
func TestDiskFreeIsWhatANonRootProcessCanUse(t *testing.T) {
	st := diskStat{blockSize: diskBS, blocks: 100 * diskGiBBlk, free: 12 * diskGiBBlk, avail: 9 * diskGiBBlk}
	r := diskApp(t, map[string]string{setDiskMaxPct: "100"}, st, nil)
	if len(r.Findings) != 1 || r.Findings[0].Fingerprint != "urgent" {
		t.Fatalf("9 GiB available with 12 GiB free must be urgent: %+v", r)
	}
	// df: used = blocks - bfree = 88 GiB; used / (used + avail) = 88 / 97 = 90.7, printed as 91.
	contains(t, "percent", r.Findings[0].Text, "is 91 % used with 9 GiB free")
}

func TestDiskMessageGivesPathPercentAndGiB(t *testing.T) {
	st := diskStat{blockSize: diskBS, blocks: 100 * diskGiBBlk, free: 10 * diskGiBBlk, avail: 10 * diskGiBBlk}
	// At 10 GiB free the percentage determines the alert.
	path := filepath.Join(t.TempDir(), "nodes")
	r := diskApp(t, map[string]string{setDiskPath: path}, st, nil)
	if len(r.Findings) != 1 {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{path, "90 %", "10 GiB"} {
		contains(t, "early message", r.Findings[0].Text, want)
	}
	if r.Findings[0].Fingerprint != "early" {
		t.Errorf("fingerprint %q", r.Findings[0].Fingerprint)
	}
	if !strings.Contains(r.Note, path) {
		t.Errorf("note %q", r.Note)
	}
	// Healthy: no finding, and the note carries the figures.
	ok := diskApp(t, nil, diskPct(10), nil)
	if len(ok.Findings) != 0 || !strings.Contains(ok.Note, "10 % used") {
		t.Errorf("healthy: %+v", ok)
	}
}

func TestDiskUnreadableIsAnAlertNotAZero(t *testing.T) {
	for name, c := range map[string]struct {
		st  diskStat
		err error
	}{
		"statfs fails":        {diskStat{}, errors.New("statfs /srv/dendra: no such file or directory")},
		"no block size":       {diskStat{blocks: 10, free: 5, avail: 5}, nil},
		"no blocks":           {diskStat{blockSize: 4096}, nil},
		"free over the total": {diskStat{blockSize: 4096, blocks: 10, free: 11, avail: 5}, nil},
		"available over free": {diskStat{blockSize: 4096, blocks: 10, free: 5, avail: 6}, nil},
	} {
		r := diskApp(t, nil, c.st, c.err)
		if len(r.Findings) != 1 || r.Findings[0].Fingerprint != "unreadable" || r.Err != nil {
			t.Errorf("%s: %+v", name, r)
			continue
		}
		contains(t, name, r.Findings[0].Text, "is ?:")
	}
}

func TestDiskSettingsDefaultsAndRefusals(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv(t, nil)))
	if err != nil || c.diskPath != "/srv/dendra" || c.diskMaxPct != 75 || c.diskMinGiB != 10 {
		t.Fatalf("defaults: %v %q %d %d", err, c.diskPath, c.diskMaxPct, c.diskMinGiB)
	}
	for _, b := range []struct{ name, val string }{
		{setDiskPath, "srv/dendra"}, {setDiskPath, "~/x"},
		{setDiskMaxPct, "0"}, {setDiskMaxPct, "101"}, {setDiskMaxPct, "-5"}, {setDiskMaxPct, "75.5"}, {setDiskMaxPct, "most"},
		{setDiskMinGiB, "0"}, {setDiskMinGiB, "-1"}, {setDiskMinGiB, "9.5"}, {setDiskMinGiB, "ten"},
		// Over 2^20 GiB the floor in bytes would wrap round and the urgent alert would fire on any disk, or none.
		{setDiskMinGiB, "1048577"}, {setDiskMinGiB, "17179869184"},
	} {
		_, err := loadConfig(envOf(baseEnv(t, map[string]string{b.name: b.val})))
		if err == nil || !strings.Contains(err.Error(), b.name) {
			t.Errorf("%s=%q: %v", b.name, b.val, err)
		}
	}
	if c, err := loadConfig(envOf(baseEnv(t, map[string]string{setDiskMinGiB: "1048576"}))); err != nil || c.diskMinGiB != 1<<20 {
		t.Errorf("the largest floor, 2^20 GiB, is taken: %v %d", err, c.diskMinGiB)
	}
}

// The real reader gives a file system that exists, and an error for one that does not.
func TestStatfsPathReadsTheRealDisk(t *testing.T) {
	st, err := statfsPath(t.TempDir())
	if err != nil {
		t.Skipf("statfs is not available here: %v", err)
	}
	if st.blockSize == 0 || st.blocks == 0 || st.avail > st.free || st.free > st.blocks {
		t.Errorf("figures that do not fit together: %+v", st)
	}
	if _, err := statfsPath(t.TempDir() + "/absent"); err == nil {
		t.Error("a path that does not exist must be an error")
	}
}

func TestDiskAlertGoesThroughThePass(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.diskIs(diskPct(80), nil)
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "firing disk") || !strings.Contains(m[0], "80 % used") {
		t.Fatalf("early alert: %q", m)
	}
	f.advance(5 * time.Minute)
	f.run()
	if len(f.messages()) != 1 {
		t.Fatalf("the same condition must not post again: %q", f.messages())
	}
	// Early to urgent: the fingerprint changes.
	f.diskIs(diskStat{blockSize: diskBS, blocks: 100 * diskGiBBlk, free: diskGiBBlk, avail: diskGiBBlk}, nil)
	f.advance(5 * time.Minute)
	f.run()
	if m = f.messages(); len(m) != 2 || !strings.Contains(m[1], "changed disk") || !strings.Contains(m[1], "Urgent") {
		t.Fatalf("urgent: %q", m)
	}
	// Unreadable is its own message, not a resolution.
	f.diskIs(diskStat{}, errors.New("statfs: input/output error"))
	f.advance(5 * time.Minute)
	f.run()
	if m = f.messages(); len(m) != 3 || !strings.Contains(m[2], "changed disk") || !strings.Contains(m[2], "is ?:") {
		t.Fatalf("unreadable: %q", m)
	}
	f.diskIs(diskPct(10), nil)
	f.advance(5 * time.Minute)
	f.run()
	if m = f.messages(); len(m) != 4 || !strings.Contains(m[3], "resolved disk") {
		t.Fatalf("resolved: %q", m)
	}
}

func TestDiskAlertChecksSignerDataMount(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	root := t.TempDir()
	signer := filepath.Join(root, "validator", "home")
	data := filepath.Join(signer, "data")
	for _, path := range []string{filepath.Join(root, "node", "home", "data"), data} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.app.cfg.diskPath = root
	snapshots := filepath.Join(data, "snapshots")
	db := filepath.Join(data, "state.db", "tables")
	for _, path := range []string{snapshots, db} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.app.mountInfo = filepath.Join(root, "mountinfo")
	table := fmt.Sprintf("1 0 0:1 / %s rw - tmpfs tmpfs rw\n2 0 0:2 / %s rw - tmpfs tmpfs rw\n", snapshots, db)
	if err := os.WriteFile(f.app.mountInfo, []byte(table), 0600); err != nil {
		t.Fatal(err)
	}
	for _, full := range []string{snapshots, db, data, signer} {
		if full == signer {
			if err := os.RemoveAll(data); err != nil {
				t.Fatal(err)
			}
		}
		f.app.statfs = func(path string) (diskStat, error) {
			if path == full {
				st := diskPct(100)
				st.device = 2
				return st, nil
			}
			st := diskPct(10)
			st.device = 1
			return st, nil
		}
		result := f.app.checkDisk()
		if len(result.Findings) != 1 || result.Findings[0].Fingerprint != "urgent" || !strings.Contains(result.Findings[0].Text, full+" is") {
			t.Errorf("a full filesystem at %s: %+v", full, result)
		}
		if full == snapshots {
			f.run()
			if messages := f.messages(); len(messages) != 1 || !strings.Contains(messages[0], "Urgent: "+snapshots) {
				t.Fatalf("snapshot disk webhook: %q", messages)
			}
		}
	}
}

func TestDiskAlertKeepsActiveDisk(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.diskIs(diskPct(100), nil)
	f.run()
	home := filepath.Join(f.app.cfg.diskPath, "node", "home")
	if err := os.MkdirAll(filepath.Join(home, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	f.run()
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing disk\n") {
		t.Fatalf("one continuous disk emergency: %q", m)
	}
	// A persisted path key from an earlier release also keeps its reminder history.
	st, _, err := loadState(f.app.cfg.dir, f.app.now())
	if err != nil {
		t.Fatal(err)
	}
	st.Alerts["disk:"+home] = st.Alerts["disk"]
	delete(st.Alerts, "disk")
	if err := saveState(f.app.cfg.dir, st); err != nil {
		t.Fatal(err)
	}
	f.run()
	if m := f.messages(); len(m) != 1 {
		t.Fatalf("migration posted %q", m)
	}
	f.diskIs(diskPct(10), nil)
	f.run()
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "resolved disk\n") {
		t.Fatal(m)
	}
}

// Compare the decisions made by the two checks at the percentage and byte boundaries.
func TestDiskThresholdsEqualTheHostCheck(t *testing.T) {
	host, err := filepath.Abs("../../../dendra/ops/hote/mainnet-host/dendra_host.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host); os.IsNotExist(err) {
		t.Skip("the host script is not beside this package")
	} else if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, c := range []struct {
		name string
		used uint64
		free uint64
		want string
	}{
		{"below warning", 74 << 30, 26 << 30, "ok"},
		{"at warning", 75 << 30, 25 << 30, "early"},
		{"above warning", 76 << 30, 24 << 30, "early"},
		{"below floor", 1 << 30, 10<<30 - 1, "urgent"},
		{"at floor", 1 << 30, 10 << 30, "ok"},
		{"above floor", 1 << 30, 10<<30 + 1, "ok"},
		{"urgent precedes early", 100 << 30, 1 << 30, "urgent"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := diskStat{blockSize: 1, blocks: c.used + c.free, free: c.free, avail: c.free}
			r := diskApp(t, nil, st, nil)
			alert := "ok"
			if r.Err != nil || len(r.Findings) > 1 {
				t.Fatalf("expected one disk decision, got %+v", r)
			}
			if len(r.Findings) == 1 {
				alert = r.Findings[0].Fingerprint
			}
			pct := (c.used*100 + st.blocks - 1) / st.blocks
			out, err := exec.Command("bash", "-c", `
source <(sed '$d' "$1")
NODE_HOME="$2"
role(){ echo validator; }
BENCH_DISK_FREE="$3"; BENCH_DISK_PCT="$4"
df(){ printf 'Avail Use%%\n%s %s%%\n' "$BENCH_DISK_FREE" "$BENCH_DISK_PCT"; }
r_ok(){ echo ok; }
r_warn(){ echo early; }
r_fail(){ case "$2" in *'under 10 GiB'*) echo urgent ;; *) printf 'failure: %s\n' "$2" ;; esac; }
check_disk
`, "host-disk", host, home, strconv.FormatUint(c.free, 10), strconv.FormatUint(pct, 10)).CombinedOutput()
			if shell := strings.TrimSpace(string(out)); err != nil || shell != alert || alert != c.want {
				t.Errorf("host=%q (%v), alert=%q, want %q", shell, err, alert, c.want)
			}
		})
	}
}

// Exercise the same run entry point as the timer with a private receiver, a
// simulated node, and clock ticks that cost no wall-clock time.
func TestMainnetWatchFiveMinuteCycle(t *testing.T) {
	f := newFixture(t)
	f.clock = f.clock.Truncate(24 * time.Hour)
	f.healthy()
	bank := newBankFake(t)
	bank.amount(accountsAddr, "100")
	params := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dendra/emission/v1/params" {
			fmt.Fprint(w, `{"params":{"model":"EMISSION_MODEL_PRESENCE","epoch_blocks":"100"}}`)
			return
		}
		bank.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(params.Close)
	receipt := filepath.Join(t.TempDir(), "last-pass")
	f.intervalOn(map[string]string{setNetwork: "mainnet", "DENDRA_ALERT_INTERVAL_TOLERANCE_PCT": "20",
		"DENDRA_ALERT_RECEIPT_FILE": receipt, setRESTURL: params.URL, setAccountsAddr: accountsAddr, setAccountsMin: "100",
		setPlanHeight: "501", setStallS: "300", setUnknownN: "1", setProject: "dendra-node", setService: "node", setRepeatH: "1"})
	f.status = func() (int, string) { t.Error("mainnet read the season programme"); return 500, "" }
	f.writeEnv("KIT_MIN=\nKIT_DEADLINE=\n")
	board := f.enableBoard()
	original := f.app.runCmd
	paid := true
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 5 && args[0] == "exec" && args[4] == "emission" && args[5] == "params" {
			return []byte(`{"params":{"model":"EMISSION_MODEL_PRESENCE","epoch_blocks":"100"}}`), nil
		}
		if len(args) > 0 && args[0] == "exec" {
			if len(args) < 6 || strings.Join(args[:5], " ") != "exec dendra-node-node-1 dendrad query block-results" {
				return nil, fmt.Errorf("unexpected command %v", args)
			}
			events := "[]"
			if paid {
				events = `[{"type":"emission_presence_epoch"}]`
			}
			return []byte(fmt.Sprintf(`{"height":%s,"finalize_block_events":%s}`, args[5], events)), nil
		}
		return original(ctx, name, args...)
	}
	passes := 0
	pass := func(want ...string) {
		passes++
		t.Helper()
		before := len(f.messages())
		if rc := f.run(); rc != 0 {
			t.Fatalf("watch exit %d", rc)
		}
		var got []string
		for _, m := range f.messages()[before:] {
			line, _, _ := strings.Cut(m, "\n")
			got = append(got, strings.TrimPrefix(line, "[dendra-alert] "))
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v, want %v", got, want)
		}
		b, err := os.ReadFile(receipt)
		if err != nil || strings.TrimSpace(string(b)) != strconv.FormatInt(f.clock.Unix(), 10) {
			t.Fatalf("missing completed pass at %s: %q, %v", f.clock, b, err)
		}
		f.advance(5 * time.Minute)
	}
	f.chainEvery(150, 5)
	pass()
	paid = false
	bank.amount(accountsAddr, "99")
	f.diskIs(diskPct(81), nil)
	f.chainEvery(202, 8)
	pass("firing payout-missed", "firing disk", "firing balance-accounts", "firing interval-drift")
	pass("firing blocks-stalled")
	for i := 0; i < 10; i++ {
		pass()
	}
	pass("still firing payout-missed", "still firing disk", "still firing balance-accounts", "still firing interval-drift")
	paid = true
	f.healthy()
	bank.amount(accountsAddr, "100")
	f.diskIs(diskPct(20), nil)
	f.chainEvery(302, 5)
	pass("resolved payout-missed", "resolved disk", "resolved balance-accounts", "resolved interval-drift", "resolved blocks-stalled")
	f.writeEnv("KIT_MIN=4\nKIT_DEADLINE=" + f.clock.Add(5*time.Minute).Format(time.RFC3339) + "\n")
	f.chainEvery(400, 5)
	pass("firing kit-adoption")
	f.chainEvery(460, 5)
	pass("resolved kit-adoption")
	f.chainEvery(500, 5)
	pass()
	dockerFor(f, "", "")
	f.rpc = func() (int, string) { return 503, "" }
	pass()
	f.diskIs(diskPct(81), nil)
	pass("firing disk")
	f.healthy()
	f.diskIs(diskPct(20), nil)
	f.chainEvery(550, 8)
	pass("resolved disk")
	f.chainEvery(1200, 4)
	pass() // exactly on the tolerance boundary
	f.chainEvery(1260, 3)
	pass("firing interval-drift")
	f.chainEvery(1320, 5)
	pass("resolved interval-drift")
	if len(board.summaries()) != 1 {
		t.Fatal("missing first board summary")
	}
	f.clock = f.clock.Truncate(4 * time.Hour).Add(4 * time.Hour)
	f.chainEvery(2000, 5)
	pass()
	if len(board.summaries()) != 2 {
		t.Fatal("missing four-hour summary")
	}
	patches := 0
	for _, req := range board.all() {
		if req.method == http.MethodPatch {
			patches++
		}
		if req.method == http.MethodPatch && req.path != board.base+"/messages/900000000000000001" {
			t.Fatalf("board message changed: %s", req.path)
		}
	}
	if patches != passes-1 {
		t.Fatalf("%d board edits in %d passes", patches, passes)
	}
}

func TestOutsideWitnessLosesAndRegainsHostClock(t *testing.T) {
	host, outside := newFixture(t), newFixture(t)
	host.healthy()
	outside.healthy()
	file := filepath.Join(t.TempDir(), "last-pass")
	host.setConfig(map[string]string{"DENDRA_ALERT_RECEIPT_FILE": file})
	outside.setConfig(map[string]string{"DENDRA_ALERT_WITNESS_FILE": file})
	observe := func(want string) {
		t.Helper()
		before := len(outside.messages())
		if rc := outside.run(); rc != 0 {
			t.Fatalf("witness exit %d", rc)
		}
		got := outside.messages()[before:]
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || !strings.Contains(got[0], want)) {
			t.Fatalf("witness got %q, want %q", got, want)
		}
	}
	observe("firing watch-silent")
	if host.run() != 0 {
		t.Fatal("host pass failed")
	}
	observe("resolved watch-silent")
	outside.status = func() (int, string) { t.Error("witness status read the host board"); return 500, "" }
	if rc := outside.app.cmdStatus(); rc != 0 {
		t.Fatalf("healthy witness status: %d", rc)
	}
	outside.advance(5 * time.Minute)
	observe("")
	outside.advance(5 * time.Minute)
	observe("network height is advancing")
	outside.advance(5 * time.Minute)
	observe("")
	outside.rpc = func() (int, string) { return 503, "" }
	observe("network height is unknown")
	if len(host.messages()) != 0 {
		t.Fatal("a stopped scheduler sent an alert")
	}
	host.clock = outside.clock
	host.hookCode = 500
	host.diskIs(diskPct(99), nil)
	if host.run() != 1 {
		t.Fatal("failed delivery counted as a completed pass")
	}
	observe("")
	host.hookCode = 204
	if host.run() != 0 {
		t.Fatal("retry failed")
	}
	observe("resolved watch-silent")
	outside.advance(-15 * time.Minute)
	observe("firing watch-silent")
}

func TestExpectedWorkloadMissingWhileNodeRuns(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.setConfig(map[string]string{"DENDRA_ALERT_EXPECTED_SERVICES": "dendra-accounts/accounts dendra-workload/workload"})
	original := f.app.runCmd
	running := "dendra-accounts/accounts\nother/workload\n"
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "docker" && len(args) == 3 && args[0] == "ps" && args[1] == "--format" {
			return []byte(running), nil
		}
		return original(ctx, name, args...)
	}
	if f.run() != 0 || len(f.messages()) != 1 || !strings.Contains(f.messages()[0], "firing service-dendra-workload/workload") {
		t.Fatalf("missing workload while the node runs: %q", f.messages())
	}
	running += "dendra-workload/workload\n"
	f.advance(5 * time.Minute)
	if f.run() != 0 || len(f.messages()) != 2 || !strings.Contains(f.messages()[1], "resolved service-dendra-workload/workload") {
		t.Fatalf("workload recovery: %q", f.messages())
	}
}

func TestVotedHaltBetweenTimerPasses(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	file := filepath.Join(t.TempDir(), "upgrade-info.json")
	f.setConfig(map[string]string{setNetwork: "mainnet", "DENDRA_ALERT_UPGRADE_INFO": file, setPlanHeight: "5000", setPlanGraceH: "1", setUnknownN: "1", setSkip: "payout,proof,interval"})
	f.chainEvery(4950, 5)
	if f.run() != 0 || len(f.messages()) != 0 {
		t.Fatal(f.messages())
	}
	f.advance(5 * time.Minute)
	dockerFor(f, "", "")
	f.rpc = func() (int, string) { return 503, "" }
	if err := os.WriteFile(file, []byte(`{"name":"upgrade","height":5000}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, f.clock, f.clock); err != nil {
		t.Fatal(err)
	}
	if f.run() != 0 || len(f.messages()) != 0 {
		t.Fatalf("node reached the voted halt between observations: %q", f.messages())
	}
	f.advance(time.Hour)
	if f.run() != 0 || len(f.messages()) != 2 {
		t.Fatalf("grace elapsed without a restart: %q", f.messages())
	}
	f.healthy()
	f.chainEvery(5010, 5)
	if f.run() != 0 || len(f.messages()) != 4 {
		t.Fatalf("restart after overdue halt: %q", f.messages())
	}
}

func TestMainnetDashboardOnLoopback(t *testing.T) {
	f := newNetFake(t)
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	board, _, code := setupDashboard([]string{"--listen", server.Listener.Addr().String()}, f.mainnetEnv(nil), io.Discard)
	if code != 0 {
		t.Fatal("dashboard setup failed")
	}
	board.a.now = func() time.Time { return netNow }
	server.Config.Handler = board
	server.Start()
	resp, err := server.Client().Get(server.URL + "/api/network")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var report dashNetwork
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil || !report.Complete {
		t.Fatalf("mainnet dashboard: %v, %+v", err, report)
	}
	for _, line := range report.Lines {
		if line.Name == "season" && line.Value == "not applicable on this network" {
			return
		}
	}
	t.Fatal("mainnet dashboard did not identify the absent season")
}

func TestPayoutUsesTheScheduleInForceAtTheDueBlock(t *testing.T) {
	f := newFixture(t)
	f.app.cfg.restURL = httptestParams(t)
	f.app.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "exec dendra-chain-1 dendrad query block-results 200 --node tcp://127.0.0.1:26657 --output json":
			return []byte(`{"height":200,"finalize_block_events":[]}`), nil
		case "exec dendra-chain-1 dendrad query emission params --height 200 --node tcp://127.0.0.1:26657 --output json":
			return []byte(`{"params":{"model":"EMISSION_MODEL_PRESENCE","epoch_blocks":"300"}}`), nil
		}
		return nil, fmt.Errorf("unexpected %s %v", name, args)
	}
	r := f.app.checkEpochPayout(t.Context(), checkResult{fig: checkFigures{height: 210}})
	if r.Err != nil || len(r.Findings) != 0 || !r.paused {
		t.Fatalf("a new cadence backdated a payout: %+v", r)
	}
}

func httptestParams(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dendra/emission/v1/params" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"params":{"model":"EMISSION_MODEL_PRESENCE","epoch_blocks":"100"}}`)
	}))
	t.Cleanup(s.Close)
	return s.URL
}
