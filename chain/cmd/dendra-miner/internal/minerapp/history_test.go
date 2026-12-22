//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// credit counts payments for a slot: pay in udndr by days before today.
func credit(h *history, slot int, id, balance string, pay map[int]uint64) {
	now := time.Now().UTC()
	oldest := 0
	l := &ledger{From: h.cursor(slot, id) + 1, At: now.Unix()}
	for ago := range pay {
		oldest = max(oldest, ago)
	}
	l.To, l.Start = l.From+100, now.AddDate(0, 0, -oldest).Unix()
	for ago := oldest; ago >= 0; ago-- {
		if n, ok := pay[ago]; ok {
			l.add(now.AddDate(0, 0, -ago).Unix(), n, 1)
		}
	}
	h.add(slot, id, paid{Balance: balance, Ledger: l})
}

func TestPartialRig(t *testing.T) {
	s := sampleRig(t, 4, false)
	put(t, filepath.Join(s.install.root, "gpu", "3"), "inspect", "unreadable")
	for slot := range 4 {
		credit(&s.install.history, slot, fmt.Sprintf("atlas-g%d", slot), "0", map[int]uint64{1: 1000000, 0: 500001})
	}
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	for _, want := range []string{"301 W of 660 W</span><small>3 of 4 cards read", "Rewards today (UTC)", "Total mining rewards", "1.500003 DNDR</span><small>3 of 4 cards read", "4.500003 DNDR</span><small>3 of 4 cards read", "1.1 / 16 GB", "Proven just now", "needs 1 DNDR"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestEarningsPage(t *testing.T) {
	s := sampleRig(t, 1, false)
	root := s.install.root
	run := s.install.run
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[len(args)-1] == "app-releases" {
			return []byte(`{"id":"atlas-g0","amount":"555000","due":"1924992000"}`), nil
		}
		return run(ctx, args...)
	}
	read := func() string { return exchange(s, "GET", "/?view=earnings", "", "", "", nil).Body.String() }
	if first := read(); !strings.Contains(first, "Waiting for the first reading") {
		t.Fatal("no first state")
	}
	s.install.history.add(0, "atlas-g0", paid{Balance: "1"})
	if b := read(); !strings.Contains(b, "did not return its list of payments") || strings.Count(b, "<dd>Not read</dd></div>\n    <div><dt>") < 3 {
		t.Fatal("a node without an index showed a zero")
	}
	past := time.Now().AddDate(0, 0, -5)
	s.install.history.add(0, "atlas-g0", paid{Ledger: &ledger{From: 1, To: 9, Start: past.Unix(), At: past.Unix(), Days: []ledgerDay{{past.Unix() / day, 456123, 3}}}})
	if b := read(); !strings.Contains(b, "Today (UTC)</dt><dd><small>Reading past payments") || !strings.Contains(b, "0.456123 DNDR") {
		t.Fatal("an unfinished count gave a figure for today")
	}
	s.install.history.add(0, "atlas-g0", paid{Balance: "2345678", Ledger: &ledger{From: 10, To: 90, At: time.Now().Unix(), Days: []ledgerDay{{time.Now().Unix() / day, 100000, 2}}}})
	body := read()
	pos := 0
	for _, part := range []string{"Today (UTC)", "0.1 DNDR", "Last 7 days", "0.556123 DNDR", "Total", "0.556123 DNDR", "since ", "Wallet balance", "2.345678 DNDR", "Waiting for release", "0.555 DNDR", "2031-01-01 00:00:00 UTC", "(so far)", "<td>2</td>", "<meter", "<td>0</td>", "<td>3</td>", "Look up a block or a job"} {
		n := strings.Index(body[pos:], part)
		if n < 0 {
			t.Fatalf("missing or misplaced %s", part)
		}
		pos += n + len(part)
	}
	put(t, root, "status", "{}")
	if b := read(); strings.Contains(b, "Waiting for release") || strings.Contains(b, "0.556123 DNDR") {
		t.Fatal("unverified miner inherited money")
	}
}

func TestInventoryIsolation(t *testing.T) {
	for _, fault := range []string{"duplicate", "mount", "name", "command", "service"} {
		s := sampleRig(t, 2, false)
		run := s.install.run
		s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
			data, err := run(ctx, args...)
			line := strings.Join(args, " ")
			if args[0] == "ps" {
				if fault == "duplicate" {
					data = fmt.Appendf(data, "\n%064x|dendra-miner-mainnet", 3)
				}
				if fault == "service" && (!strings.Contains(line, "label=com.docker.compose.service=miner") || !strings.Contains(line, "label=com.docker.compose.oneoff=False")) {
					t.Fatal("missing service filter")
				}
			}
			if args[0] == "inspect" {
				from, to := "", ""
				switch fault {
				case "mount":
					from, to = "/data/config/", "/other/"
				case "name":
					from, to = "/atlas-g0-miner-1", "/bad;command"
				case "command":
					from, to = `"atlas-g0"`, `"another"`
				}
				if from != "" {
					data = []byte(strings.Replace(string(data), from, to, 1))
				}
			}
			return data, err
		}
		body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
		want := "1 of 2"
		if fault == "service" {
			want = "2 of 2"
		}
		if !strings.Contains(body, want) {
			t.Fatalf("%s: expected %s", fault, want)
		}
	}
}

func TestHostCommandBudget(t *testing.T) {
	s := sampleRig(t, 16, false)
	for slot := range 16 {
		credit(&s.install.history, slot, fmt.Sprintf("atlas-g%d", slot), "0", map[int]uint64{0: 200000})
	}
	orig := s.install.run
	var calls, inspect int
	var mu sync.Mutex
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		calls++
		if args[0] == "inspect" {
			inspect++
		}
		mu.Unlock()
		if args[0] == "ps" {
			time.Sleep(5 * time.Millisecond)
		}
		return orig(ctx, args...)
	}
	start := time.Now()
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	elapsed := time.Since(start)
	size := len(body)
	for _, name := range []string{"app.js", "app.css"} {
		size += exchange(s, "GET", "/"+name, "", "", "", nil).Body.Len()
	}
	t.Logf("cold rig: %v, %d bytes, %d Docker calls", elapsed, size, calls)
	raw, _ := os.ReadFile(filepath.Join(s.install.root, "sensors"))
	if !strings.Contains(body, "16 of 16") || inspect != 1 || strings.Count(string(raw), "read") != 1 || calls+1 > 20 || size > 80000 {
		t.Fatalf("%d commands including sensors, %d inspections", calls+strings.Count(string(raw), "read"), inspect)
	}
}

func TestPaymentHistory(t *testing.T) {
	start := time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)
	d := start.Unix() / day
	var h history
	row := func(from, to int64, at time.Time, days ...ledgerDay) paid {
		return paid{Balance: "2345678", Ledger: &ledger{From: from, To: to, Start: start.Unix(), At: at.Unix(), Days: days}}
	}
	h.add(0, "a", row(100, 200, start.AddDate(0, 0, 8), ledgerDay{d, 5, 1}, ledgerDay{d + 2, 9007199254740993, 2}, ledgerDay{d + 8, 7, 1}))
	now := start.AddDate(0, 0, 8)
	r := h.report(0, "a", now)
	if r.Total != "9007199254741005" || r.Today != "7" || r.Week != "9007199254741000" || r.Since != "2026-01-01 06:00 UTC" || r.Wallet != "2.345678 DNDR" || len(r.Days) != 9 || r.Days[0].Date != "2026-01-09 (so far)" || r.Days[1].Paid != "0 DNDR" || r.Days[6].Paid != "9007199254.740993 DNDR" || r.Days[6].Width != 10000 {
		t.Fatalf("%+v", r)
	}
	before := h.Slots[0]
	for name, bad := range map[string]paid{
		"again":    row(100, 200, now, ledgerDay{d, 5, 1}),
		"overlap":  row(200, 300, now, ledgerDay{d + 8, 5, 1}),
		"past":     row(201, 300, now.Add(-time.Hour)),
		"tomorrow": row(201, 300, now, ledgerDay{d + 9, 5, 1}),
		"old":      row(201, 300, now, ledgerDay{d - 1, 5, 1}),
		"overflow": row(201, 300, now, ledgerDay{d + 8, ^uint64(0), 1}),
		"reversed": row(201, 199, now),
	} {
		h.add(0, "a", bad)
		if got := h.Slots[0]; got.Total != before.Total || got.Cursor != 200 || got.Days[len(got.Days)-1] != before.Days[len(before.Days)-1] {
			t.Errorf("%s changed the count: %+v", name, got)
		}
	}
	h.add(0, "a", row(201, 300, now.Add(time.Hour), ledgerDay{d + 8, 3, 1}))
	if r := h.report(0, "a", now); r.Today != "10" || r.Days[0].Count != 2 || r.Missed != "" {
		t.Fatalf("%+v", r)
	}
	late := row(500, 600, now.Add(9*time.Hour), ledgerDay{d + 8, 1, 1})
	late.Ledger.Start = now.Add(5 * time.Hour).Unix()
	h.add(0, "a", late)
	if r := h.report(0, "a", now); r.Today != "11" || r.Missed != "2026-01-09 07:00 to 2026-01-09 11:00 UTC" {
		t.Fatalf("%+v", r)
	}
	if r := h.report(0, "a", now.AddDate(0, 0, 1)); r.Today != "" {
		t.Fatal("yesterday shown as today")
	}
	if h.report(0, "b", now).Since != "" || h.cursor(0, "b") != 0 {
		t.Fatal("another miner inherited money")
	}
	h.add(0, "b", row(1, 2, now))
	if r := h.report(0, "b", now); r.Total != "0" || r.Today != "0" {
		t.Fatalf("%+v", r)
	}
}

func TestPaymentFile(t *testing.T) {
	dir := t.TempDir()
	var h history
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for n := range int64(100 * 144) {
		at := start.Unix() + n*600
		h.add(0, "a", paid{Ledger: &ledger{From: n + 1, To: n + 1, Start: start.Unix(), At: at, Days: []ledgerDay{{at / day, 1, 1}}}})
	}
	if err := h.save(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "earnings.json")
	if info, e := os.Stat(path); e != nil || info.Mode().Perm() != 0600 || info.Size() > 12000 {
		t.Fatal("history mode or size")
	}
	good, _ := os.ReadFile(path)
	var copy history
	copy.load(dir)
	now := start.AddDate(0, 0, 99)
	if r := copy.report(0, "a", now); len(r.Days) != 90 || r.Week != "1008" || r.Total != "14400" || r.Today != "144" {
		t.Fatalf("%d days, %+v", len(r.Days), r.Total)
	}
	for _, bad := range []string{"{", "null", string(good) + strings.Repeat(" ", 2<<20), strings.Replace(string(good), `"Total":14400`, `"Total":7`, 1), strings.Replace(string(good), `"Count":144`, `"Count":0`, 1), strings.Replace(string(good), `"ID":"a"`, `"ID":"<a>"`, 1),
		strings.Replace(string(good), `"Wallets":null`, `"Wallets":{"`+payee+`":{"ID":"`+operator+`"}}`, 1), strings.Replace(string(good), `"ID":"a"`, `"Wallet":"x","ID":"a"`, 1)} {
		if bad == string(good) {
			t.Fatal("unchanged sample")
		}
		put(t, dir, "earnings.json", bad)
		copy.load(dir)
		if copy.report(0, "a", now).Since != "" {
			t.Fatal("damaged file accepted")
		}
	}
	put(t, dir, "real.json", string(good))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.json", path); err != nil {
		t.Fatal(err)
	}
	copy.load(dir)
	if copy.report(0, "a", now).Since != "" {
		t.Fatal("a link was followed")
	}
}

// Pay that names no card is shown once, whatever number of cards share the
// wallet, and moves with the wallet when its use changes.
func TestSharedWallet(t *testing.T) {
	now := time.Now().UTC()
	count := func(pay uint64) *ledger {
		return &ledger{From: 1, To: 9, Start: now.Unix() - 60, At: now.Unix(), Days: []ledgerDay{{now.Unix() / day, pay, 1}}}
	}
	s := sampleRig(t, 2, false)
	h := &s.install.history
	put := func(miners int, pay uint64) {
		h.Slots, h.Wallets = [64]series{}, nil
		for slot := range 2 {
			l := count(pay)
			if pay == 0 {
				l.Days = nil
			}
			h.add(slot, fmt.Sprintf("atlas-g%d", slot), paid{Wallet: payee, Miners: miners, Ledger: l})
		}
		h.addWallet(payee, count(24000))
	}
	page := func(path string) string {
		s.install.monitor.invalidate()
		return exchange(s, "GET", path, "", "", "", nil).Body.String()
	}
	put(2, 0)
	body := page("/")
	if strings.Contains(body, ">0 DNDR") || strings.Count(body, "Not split by card") != 6 || !strings.Contains(body, "Paid to a shared wallet</dt><dd><span class=\"quantity\">0.024 DNDR") {
		t.Fatal("a paid rig reads as zero, or the wallet is counted twice")
	}
	if b := page("/?view=earnings"); strings.Count(b, "Not split by card") != 4 || !strings.Contains(b, `Also paid to this card's wallet: <span class="quantity">0.024 DNDR</span>, of which 0.024 DNDR today`) {
		t.Fatal("the shared pay is not explained")
	}
	put(2, 6296)
	if b := page("/"); !strings.Contains(b, "0.012592 DNDR") || !strings.Contains(b, "0.024 DNDR") {
		t.Fatal("named pay lost beside the shared wallet")
	}
	// The list of miners could not be read: the last known use stays.
	h.add(0, "atlas-g0", paid{Wallet: payee})
	if r := h.report(0, "atlas-g0", now); r.Total != "6296" || r.Shared.Total != "24000" || r.Shared.Week != "24000" {
		t.Fatalf("%+v", r)
	}
	h.add(0, "atlas-g0", paid{Wallet: payee, Miners: 1})
	h.add(0, "atlas-g0", paid{Wallet: payee})
	if r := h.report(0, "atlas-g0", now); r.Total != "30296" || r.Today != "30296" || r.Week != "30296" || r.Shared.Total != "" || r.Days[0].Count != 2 {
		t.Fatalf("%+v", r)
	}
	// Until the wallet is read, a day without named pay is not a day without pay.
	h.Wallets = nil
	if r := h.report(0, "atlas-g0", now); r.Total != "6296" || r.Today != "" || r.Week != "" {
		t.Fatalf("%+v", r)
	}
	h.add(0, "atlas-g0", paid{Wallet: operator, Miners: 1})
	h.add(1, "atlas-g1", paid{Wallet: operator, Miners: 1})
	h.addWallet(payee, count(5))
	if len(h.Wallets) != 0 {
		t.Fatal("a wallet that no card uses was kept")
	}
	var again history
	put(2, 6296)
	if h.save(s.access) != nil {
		t.Fatal("save")
	}
	again.load(s.access)
	if r := again.report(1, "atlas-g1", now); r.Total != "6296" || r.Shared.Total != "24000" {
		t.Fatalf("%+v", r)
	}
}

// The app learns the wallets from the first answer and asks for them in the
// next one, the furthest behind first.
func TestWalletSampling(t *testing.T) {
	s := sampleRig(t, 2, false)
	run := s.install.run
	var asked [][]string
	started := "2020-01-01T00:00:00Z"
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 3 && args[3] == "app-sample" {
			asked = append(asked, args[4:])
			tip, _ := os.ReadFile(filepath.Join(s.install.root, "tip"))
			d := decode(tip)
			now := time.Now().Unix()
			d["sync_info"].(map[string]any)["latest_block_time"] = time.Unix(now, 0).UTC().Format(time.RFC3339)
			doc := map[string]any{"tip": d}
			for _, arg := range args[4:] {
				name, cursor, _ := strings.Cut(arg, ":")
				from, _ := strconv.ParseInt(cursor, 10, 64)
				row := paid{Ledger: &ledger{From: from + 1, To: from + 10, Start: now, At: now, Days: []ledgerDay{{now / day, 5, 1}}}}
				if !strings.HasPrefix(name, walletMark) {
					row.Wallet, row.Miners = payee, 2
				}
				doc[name] = row
			}
			return json.Marshal(doc)
		}
		raw, err := run(ctx, args...)
		return []byte(strings.ReplaceAll(string(raw), "2020-01-01T00:00:00Z", started)), err
	}
	if !s.install.sampleIncome(context.Background()) {
		t.Fatal("the wallet waits ten minutes")
	}
	if s.install.sampleIncome(context.Background()) {
		t.Fatal("a finished reading starts again at once")
	}
	if len(asked) != 2 || fmt.Sprint(asked) != "[[atlas-g0:0 atlas-g1:0] [@"+payee+":0 atlas-g0:10 atlas-g1:10]]" {
		t.Fatal(asked)
	}
	if r := s.install.history.report(0, "atlas-g0", time.Now()); r.Total != "10" || r.Shared.Total != "5" {
		t.Fatalf("%+v", r)
	}
	// A restarted container can hold another miner. Its status must be read
	// again, and one written before the restart is not that miner's.
	path := filepath.Join(s.install.root, "status")
	raw, _ := os.ReadFile(path)
	started = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	put(t, s.install.root, "status", strings.Replace(string(raw), "atlas-g0", "atlas-new", 1))
	s.install.sampleIncome(context.Background())
	if last := fmt.Sprint(asked[len(asked)-1]); !strings.Contains(last, "atlas-new:0") || strings.Contains(last, "atlas-g0") {
		t.Fatal(last)
	}
	started = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	before := len(asked)
	s.install.sampleIncome(context.Background())
	if len(asked) != before {
		t.Fatal("a status older than its container was used")
	}
}

func TestContainerWait(t *testing.T) {
	bin := t.TempDir()
	put(t, bin, "docker", "#!/bin/sh\nexec sleep 5\n")
	if err := os.Chmod(filepath.Join(bin, "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	start := time.Now()
	if _, err := docker(context.WithValue(context.Background(), longRun{}, 200*time.Millisecond), "exec"); err == nil || time.Since(start) > 3*time.Second {
		t.Fatal("the wait given by the caller was ignored")
	}
	// The last page can take four searches, a header and a block, 3 s each.
	if sampleLimit < sampleBudget+6*3*time.Second+5*time.Second {
		t.Fatal("the app can cut a count that is about to answer")
	}
}

func TestProofAge(t *testing.T) {
	for ago, want := range map[int64]string{20: "Proven just now", 300: "Proven 5 min ago", 7140: "Proven 119 min ago", 7260: "Proven 2 h ago"} {
		b := map[string]any{"presence": map[string]any{"result": "proven", "at": fmt.Sprint(time.Now().Unix() - ago)}}
		if got := proof(b); got != want {
			t.Errorf("%d s: %q", ago, got)
		}
	}
}

func TestIdleSampling(t *testing.T) {
	s := sampleRig(t, 16, false)
	run := s.install.run
	calls, rounds := 0, 0
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		calls++
		if len(args) > 3 && args[3] == "app-sample" {
			rounds++
			if ctx.Value(longRun{}) != sampleLimit {
				t.Fatal("the count is cut before its own time runs out")
			}
			if len(args) != 20 {
				t.Fatal("missing identities")
			}
			tip, _ := os.ReadFile(filepath.Join(s.install.root, "tip"))
			d := decode(tip)
			d["sync_info"].(map[string]any)["latest_block_time"] = time.Now().UTC().Add(time.Duration(rounds-1) * time.Second).Format(time.RFC3339)
			doc := map[string]any{"tip": d}
			for _, arg := range args[4:] {
				id, cursor, _ := strings.Cut(arg, ":")
				if want := []string{"0", "10"}[rounds-1]; cursor != want {
					t.Fatalf("cursor %s, want %s", cursor, want)
				}
				at := time.Now().Unix() + int64(rounds) - 1
				if rounds == 1 && id == "atlas-g3" {
					at -= 3600 // This miner still has past blocks to read.
				}
				doc[id] = paid{Balance: "123456789", Ledger: &ledger{From: int64(rounds*10 - 9), To: int64(rounds * 10), Start: at, At: at, Days: []ledgerDay{{at / day, 1, 1}}}}
			}
			return json.Marshal(doc)
		}
		return run(ctx, args...)
	}
	if !s.install.sampleIncome(context.Background()) {
		t.Fatal("an unfinished reading was left for ten minutes")
	}
	cold := calls
	calls = 0
	if s.install.sampleIncome(context.Background()) {
		t.Fatal("a finished reading starts again at once")
	}
	t.Logf("idle: %d cold, %d warm", cold, calls)
	if calls != 3 || cold != 19 || rounds != 2 {
		t.Fatal("too many commands or missing read")
	}
	var h history
	h.load(s.access)
	for k := range 16 {
		r := h.report(k, fmt.Sprintf("atlas-g%d", k), time.Now())
		if r.Total != "2" || r.Wallet != "123.456789 DNDR" {
			t.Fatalf("g%d: %+v", k, r)
		}
	}
}
