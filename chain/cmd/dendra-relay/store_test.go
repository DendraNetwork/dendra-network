package main

// Translated from test_relay_store.py: a sealed reveal must survive a relay restart. Cases (8) and
// (9) are the ones that turn red on a volatile store or a count-based eviction. A restart is a new
// relay over the same directory, which is what a fresh process is.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreRoundTrip(t *testing.T) {
	// test_relay_store.py (1): what is written reads back byte for byte.
	dir := filepath.Join(t.TempDir(), "a")
	s, err := openDiskStore(dir, storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write("reveal", "job1__judge5", []byte(`{"ct":"deadbeef"}`), "", 0); err != nil {
		t.Fatal(err)
	}
	back := s.load(0, 0)
	found := false
	for _, rec := range back["reveal"] {
		if rec.key == "job1__judge5" && string(rec.data) == `{"ct":"deadbeef"}` {
			found = true
		}
	}
	if !found {
		t.Fatalf("a stored reveal did not read back after reopening the store")
	}
}

func TestStoreFIFOOrderSurvivesRestart(t *testing.T) {
	// test_relay_store.py (2): eviction stays oldest first.
	s, err := openDiskStore(filepath.Join(t.TempDir(), "b"), storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	for i := 0; i < 5; i++ {
		if err := s.write("req", string(rune('k'+i)), []byte{byte(i)}, "", float64(base.Add(time.Duration(i)*time.Second).UnixNano())/1e9); err != nil {
			t.Fatal(err)
		}
	}
	loaded := s.load(0, 0)
	var order []string
	for _, rec := range loaded["req"] {
		order = append(order, rec.key)
	}
	if strings.Join(order, ",") != "k,l,m,n,o" {
		t.Fatalf("FIFO order rebuilt as %v", order)
	}
}

func TestStoreLoadDiscardsNothingOnCount(t *testing.T) {
	// test_relay_store.py (3): only age evicts, at load and at deposit.
	s, err := openDiskStore(filepath.Join(t.TempDir(), "c"), storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := s.write("res", "k"+string(rune('a'+i)), []byte("x"), "", 0); err != nil {
			t.Fatal(err)
		}
	}
	small, err := openDiskStore(s.root, storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	if kept := len(small.load(0, 0)["res"]); kept != 12 {
		t.Fatalf("%d reloaded out of 12: count-based truncation is still present", kept)
	}
	if c := small.count()["res"]; c != 12 {
		t.Fatalf("the disk keeps %d", c)
	}
	aged, err := openDiskStore(s.root, storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	keptAge := aged.load(1.0, float64(time.Now().Add(10_000*time.Second).UnixNano())/1e9)["res"]
	if len(keptAge) != 0 || aged.lastLoadExpired != 12 || aged.count()["res"] != 0 {
		t.Fatalf("an exceeded retention must purge: kept=%d expired=%d", len(keptAge), aged.lastLoadExpired)
	}
}

func TestStoreHostileKeysNeverReachTheFilesystem(t *testing.T) {
	// test_relay_store.py (4): the key decides nothing about the path; the names are digests.
	s, err := openDiskStore(filepath.Join(t.TempDir(), "d"), storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	hostile := []string{"../../../etc/passwd", "..", ".", "a/b/c", "%2e%2e%2fetc", "\x00nul", "\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9", strings.Repeat("k", 4000)}
	for i, k := range hostile {
		if err := s.write("reveal", k, []byte(fmt.Sprintf("v%d", i)), "", 0); err != nil {
			t.Fatalf("hostile key %q refused: %v", k, err)
		}
	}
	got := map[string][]byte{}
	for _, rec := range s.load(0, 0)["reveal"] {
		got[rec.key] = rec.data
	}
	for i, k := range hostile {
		if string(got[k]) != fmt.Sprintf("v%d", i) {
			t.Fatalf("hostile key %d did not round-trip", i)
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "reveal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, recSuffix) || len(name) != 68 {
			t.Fatalf("a file name echoes the key: %q", name)
		}
		for _, c := range name[:64] {
			if !strings.ContainsRune("0123456789abcdef", c) {
				t.Fatalf("a file name is not a digest: %q", name)
			}
		}
	}
}

func TestStoreUnwritableFailsClosed(t *testing.T) {
	// test_relay_store.py (5) and (10): no silent memory fallback.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("this is a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openDiskStore(filepath.Join(blocker, "sub"), storeKinds); err == nil {
		t.Fatalf("a non-writable store opened")
	} else if !strings.Contains(err.Error(), "not-a-dir") {
		t.Fatalf("the error does not name the offending path: %v", err)
	}
}

func TestStoreCorruptRecordIgnoredAndCounted(t *testing.T) {
	// test_relay_store.py (6): content is never guessed.
	dir := filepath.Join(t.TempDir(), "e")
	s, err := openDiskStore(dir, storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	s.write("reveal", "healthy", []byte("intact"), "", 0)
	s.write("reveal", "broken", []byte("does not matter"), "", 0)
	victim := filepath.Join(dir, "reveal", storeRecordName("reveal", "broken"))
	os.WriteFile(victim, []byte(`{"k": "broken", "n": 1, "b": "NOT-BASE64-{{{`), 0o600)
	s2, err := openDiskStore(dir, storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	res := s2.load(0, 0)["reveal"]
	healthy := false
	for _, rec := range res {
		if rec.key == "healthy" && string(rec.data) == "intact" {
			healthy = true
		}
		if rec.key == "broken" {
			t.Fatalf("the corrupt record was loaded")
		}
	}
	if !healthy {
		t.Fatalf("the healthy record did not load despite a corrupt neighbour")
	}
	if s2.lastLoadCorrupt != 1 {
		t.Fatalf("the corrupt record was counted %d times", s2.lastLoadCorrupt)
	}
}

func TestStoreRemove(t *testing.T) {
	// test_relay_store.py (7): a second remove does not raise.
	s, err := openDiskStore(filepath.Join(t.TempDir(), "f"), storeKinds)
	if err != nil {
		t.Fatal(err)
	}
	s.write("pub", "m1", []byte("aa"), "", 0)
	s.remove("pub", "m1")
	s.remove("pub", "m1")
	if c := s.count()["pub"]; c != 0 {
		t.Fatalf("remove left %d records", c)
	}
}

func TestRevealSurvivesRestart(t *testing.T) {
	// test_relay_store.py (8): the relay reloads its reveals at startup; a relay without the boot
	// starts empty and this fails, which is the executed proof.
	r := newTestRelay(t, nil)
	sealed := []byte(`{"client_eph_pk":"aa","nonce":"bb","ct":"cc"}`)
	if err := r.put("reveal", "job1784919287094__judge5", sealed); err != nil {
		t.Fatal(err)
	}
	if err := r.put("pub", "judge5", []byte(`{"pub":"dd"}`)); err != nil {
		t.Fatal(err)
	}
	restarted := newTestRelay(t, func(c *config) { c.storeDir = r.cfg.storeDir })
	if got := restarted.get("reveal", "job1784919287094__judge5"); string(got) != string(sealed) {
		t.Fatalf("the reveal did not survive the restart")
	}
	if got := restarted.get("pub", "judge5"); string(got) != `{"pub":"dd"}` {
		t.Fatalf("the other kinds did not survive the restart")
	}
}

func TestBudgetRefusesInsteadOfErasing(t *testing.T) {
	// test_relay_store.py (9): no eviction by count or size; the new deposit is the one refused.
	proof := []byte(`{"ct":"proof-audit-open"}`)
	r := newTestRelay(t, nil)
	one := costOf("traffic0", []byte{0})
	r.cfg.kindBudget = costOf("job-audit-OPEN", proof) + 2*one
	if err := r.put("reveal", "job-audit-OPEN", proof); err != nil {
		t.Fatal(err)
	}
	refusal := ""
	admitted := 0
	for i := 0; i < 5; i++ {
		err := r.put("reveal", fmt.Sprintf("traffic%d", i), []byte{byte(i)})
		if err == nil {
			admitted++
			continue
		}
		var full storeFullErr
		if asErr(err, &full) {
			refusal = err.Error()
			break
		}
		t.Fatalf("traffic deposit failed with %v", err)
	}
	if got := r.get("reveal", "job-audit-OPEN"); string(got) != string(proof) {
		t.Fatalf("the evidence of an open audit was destroyed by newer deposits")
	}
	if !strings.Contains(refusal, "refused rather than erasing") || admitted != 2 {
		t.Fatalf("admitted=%d refusal=%q", admitted, refusal)
	}
	restarted := newTestRelay(t, func(c *config) { c.storeDir = r.cfg.storeDir })
	if got := restarted.get("reveal", "job-audit-OPEN"); string(got) != string(proof) {
		t.Fatalf("the evidence is gone after a restart")
	}
}

func TestAgeEvictionMakesRoom(t *testing.T) {
	// test_relay_store.py (9d, 9e, 9e2): expired entries are evicted, erased from disk, and their
	// bytes are given back.
	r := newTestRelay(t, nil)
	unit := costOf("old0", []byte("x"))
	r.cfg.kindBudget = 3 * unit
	r.cfg.retention = 1000
	stale := float64(time.Now().Add(-5000*time.Second).UnixNano()) / 1e9
	for i := 0; i < 3; i++ {
		if err := r.put("reveal", fmt.Sprintf("old%d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
		r.store.mu.Lock()
		if e, ok := r.store.kinds["reveal"].entries[fmt.Sprintf("old%d", i)]; ok {
			e.ts = stale
		}
		r.store.mu.Unlock()
	}
	if err := r.put("reveal", "fresh", []byte("y")); err != nil {
		t.Fatalf("the expired entries did not make room: %v", err)
	}
	if r.get("reveal", "fresh") == nil {
		t.Fatalf("the fresh deposit is missing")
	}
	for i := 0; i < 3; i++ {
		if r.get("reveal", fmt.Sprintf("old%d", i)) != nil {
			t.Fatalf("the expired entry %d is still in RAM", i)
		}
	}
	if c := r.disk.count()["reveal"]; c != 1 {
		t.Fatalf("the disk holds %d reveal records, want 1", c)
	}
	r.store.mu.Lock()
	used := r.store.used["reveal"]
	r.store.mu.Unlock()
	if used != costOf("fresh", []byte("y")) {
		t.Fatalf("USED=%d, want the cost of the one entry", used)
	}
}

func TestBudgetUnitIsTheByte(t *testing.T) {
	// test_relay_store.py (13): a large deposit is refused by bytes while the store holds few
	// entries, a small one still fits, and every entry is charged its overhead.
	r := newTestRelay(t, nil)
	small := bytesOf('s', 100)
	unit := costOf("small0", small)
	r.cfg.kindBudget = 8 * unit
	for i := 0; i < 6; i++ {
		if err := r.put("req", fmt.Sprintf("small%d", i), small); err != nil {
			t.Fatal(err)
		}
	}
	bigErr := r.put("req", "big", bytesOf('B', 3*int(unit)))
	var full storeFullErr
	if !asErr(bigErr, &full) || r.get("req", "big") != nil {
		t.Fatalf("a large deposit was not refused by bytes")
	}
	if err := r.put("req", "small6", small); err != nil {
		t.Fatalf("a small deposit no longer fits: the refusal was about count, not weight")
	}
	r.store.mu.Lock()
	used := r.store.used["req"]
	r.store.mu.Unlock()
	if used != 7*unit || entryOverhead <= 0 {
		t.Fatalf("USED=%d, want 7 entries with their overhead", used)
	}
	// One-byte deposits are charged their overhead: fifty overheads admit fewer than fifty.
	r.cfg.kindBudget = used + 50*entryOverhead
	tinyOK := 0
	for i := 0; i < 200; i++ {
		if err := r.put("req", fmt.Sprintf("t%d", i), []byte("t")); err != nil {
			break
		}
		tinyOK++
	}
	if tinyOK <= 0 || tinyOK >= 50 {
		t.Fatalf("admitted %d of 200 one-byte deposits", tinyOK)
	}
}

func TestTotalRebuiltFromRecords(t *testing.T) {
	// test_relay_store.py (14): after a restart the bytes charged equal the records reloaded.
	r := newTestRelay(t, nil)
	for i := 0; i < 3; i++ {
		r.put("req", fmt.Sprintf("r%d", i), bytesOf('R', 200))
	}
	r.store.mu.Lock()
	expect := int64(0)
	for k, e := range r.store.kinds["req"].entries {
		expect += costOf(k, e.data)
	}
	r.store.mu.Unlock()
	restarted := newTestRelay(t, func(c *config) { c.storeDir = r.cfg.storeDir })
	restarted.store.mu.Lock()
	used := restarted.store.used["req"]
	restarted.store.mu.Unlock()
	if used != expect {
		t.Fatalf("USED=%d after restart, want %d: a stored counter drifted from the records", used, expect)
	}
}

func TestReplacementChargedDifference(t *testing.T) {
	// test_relay_store.py (15): a rotated pub costs what it holds now; an identical retry is free.
	r := newTestRelay(t, nil)
	if err := r.put("pub", "m1", bytesOf('p', 300)); err != nil {
		t.Fatal(err)
	}
	if err := r.put("pub", "m1", bytesOf('p', 50)); err != nil {
		t.Fatal(err)
	}
	r.store.mu.Lock()
	used := r.store.used["pub"]
	r.store.mu.Unlock()
	if used != costOf("m1", bytesOf('p', 50)) {
		t.Fatalf("a rotated pub was charged for both versions: %d", used)
	}
	small := bytesOf('s', 100)
	r.put("req", "small0", small)
	r.store.mu.Lock()
	before := r.store.used["req"]
	r.store.mu.Unlock()
	if err := r.put("req", "small0", small); err != nil {
		t.Fatalf("an identical retry on a write-once key was refused: %v", err)
	}
	r.store.mu.Lock()
	after := r.store.used["req"]
	r.store.mu.Unlock()
	if after != before {
		t.Fatalf("an identical retry was charged: %d -> %d", before, after)
	}
}

func TestConflictBeforeFull(t *testing.T) {
	// test_relay_store.py (16): a deposit that can never be accepted says 409, never 507.
	r := newTestRelay(t, nil)
	small := bytesOf('s', 100)
	r.put("req", "small0", small)
	r.store.mu.Lock()
	r.cfg.kindBudget = r.store.used["req"]
	r.store.mu.Unlock()
	err := r.put("req", "small0", append(append([]byte{}, small...), 'd'))
	var conflict conflictErr
	if !asErr(err, &conflict) {
		t.Fatalf("different bytes on a full sealed key answered %v, want a conflict", err)
	}
}

func TestReadKindBudgetFromEnv(t *testing.T) {
	// test_relay_store.py (17): the environment raises the budget, never lowers it, and every
	// value that would not raise it is reported.
	floor := kindBudgetFloor
	cases := map[string]struct {
		want  int64
		noted bool
	}{
		"":     {floor, false},
		"1":    {floor, true},
		"1024": {1024 << 20, false},
		"abc":  {floor, true},
		"nan":  {floor, true},
		"inf":  {floor, true},
		"-5":   {floor, true},
		"0":    {floor, true},
	}
	for raw, want := range cases {
		got, note := readKindBudget(raw)
		if got != want.want || (note != "") != want.noted {
			t.Fatalf("DENDRA_RELAY_KIND_BUDGET_MIB=%q -> %d noted=%v", raw, got, note != "")
		}
	}
	cfg := loadConfig(mapGetter{"DENDRA_RELAY_KIND_BUDGET_MIB": "1"}.Get, ".")
	if cfg.kindBudget != kindBudgetFloor || !strings.Contains(cfg.kindBudgetNote, "floor") {
		t.Fatalf("a budget below the floor took effect through the loader")
	}
}

func TestAlarmSaidOnceAndTakenBack(t *testing.T) {
	// test_relay_store.py (18): at 80% the kind is listed in /stats and the log says it once; under
	// 75% the log takes it back; the count bound is published.
	r := newTestRelay(t, nil)
	unit := costOf("a0", []byte("z"))
	r.cfg.kindBudget = 10 * unit
	out := captureStdout(t, func() {
		for i := 0; i < 7; i++ {
			r.put("res", fmt.Sprintf("a%d", i), []byte("z"))
		}
	})
	// Under the threshold nothing is in alarm, and nothing was printed.
	st := r.statsDoc()
	if gotAlarm(st, "res") || fillOf(st, "res") != 0.7 {
		t.Fatalf("under the threshold, alarm=%v fill=%v", gotAlarm(st, "res"), fillOf(st, "res"))
	}
	if strings.Contains(out, "store alarm") {
		t.Fatalf("the alarm was printed under the threshold: %q", out)
	}
	out = captureStdout(t, func() {
		r.put("res", "a7", []byte("z"))
		r.put("res", "a8", []byte("z"))
	})
	if strings.Count(out, "store alarm: kind res") != 1 {
		t.Fatalf("the alarm line was printed %d times", strings.Count(out, "store alarm: kind res"))
	}
	if strings.Contains(out, "a7") || strings.Contains(out, "a8") {
		t.Fatalf("the alarm line printed a key: %q", out)
	}
	st9 := r.statsDoc()
	if !gotAlarm(st9, "res") || fillOf(st9, "res") != 0.9 {
		t.Fatalf("at 80%%: alarm=%v fill=%v", gotAlarm(st9, "res"), fillOf(st9, "res"))
	}
	// Back under 75%: the log takes the alarm back.
	r.cfg.retention = 1000
	r.store.mu.Lock()
	old := float64(time.Now().Add(-5000*time.Second).UnixNano()) / 1e9
	for i := 0; i < 4; i++ {
		if e, ok := r.store.kinds["res"].entries[fmt.Sprintf("a%d", i)]; ok {
			e.ts = old
		}
	}
	r.store.mu.Unlock()
	back := captureStdout(t, func() { r.put("res", "b0", []byte("z")) })
	if !strings.Contains(back, "alarm over: kind res") {
		t.Fatalf("the log did not take the alarm back: %q", back)
	}
	if gotAlarm(r.statsDoc(), "res") {
		t.Fatalf("/stats still lists the kind in alarm")
	}
	// The count bound is the budget over the overhead, published and positive.
	entriesMax := int64Of(st9.vals["entries_max_per_kind"])
	budget := int64Of(st9.vals["budget_bytes_per_kind"])
	overhead := int64Of(st9.vals["entry_overhead_bytes"])
	if entriesMax != budget/overhead || entriesMax <= 0 {
		t.Fatalf("entries_max_per_kind=%d", entriesMax)
	}
}

// fillOf reads one kind's fill from a stats document.
func fillOf(st *orderedMap, kind string) float64 {
	f, _ := st.vals["fill"].(*orderedMap)
	if f == nil {
		return -1
	}
	v, _ := f.vals[kind].(float64)
	return v
}

// gotAlarm answers whether the kind is in the alarm list of a stats document.
func gotAlarm(st *orderedMap, kind string) bool {
	list, _ := st.vals["alarm"].([]string)
	for _, k := range list {
		if k == kind {
			return true
		}
	}
	return false
}

// int64Of reads an int64 value from a stats document.
func int64Of(v any) int64 {
	switch t := v.(type) {
	case int:
		return int64(t)
	case int64:
		return t
	}
	return -1
}

// captureStdout swaps the process stdout for a pipe while fn runs, and returns what it printed.
// The relay writes its alarm lines to the process stdout, so this is the only way to read them.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	rOut, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(rOut)
		done <- string(b)
	}()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestStartupAlarmLines(t *testing.T) {
	// test_relay_store.py (19c): a store reloaded above the alarm is named at startup, and the
	// first deposit does not say it a second time.
	r := newTestRelay(t, nil)
	unit := costOf("v0", bytesOf('V', 50))
	captureStdout(t, func() {
		for i := 0; i < 9; i++ {
			r.put("reveal", fmt.Sprintf("v%d", i), bytesOf('V', 50))
		}
	})
	r.cfg.kindBudget = 10 * unit
	if _, err := r.bootStore(); err != nil {
		t.Fatal(err)
	}
	lines := r.startupAlarmLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "kind reveal reloaded at 90% of its budget") {
		t.Fatalf("startup lines: %v", lines)
	}
	said := captureStdout(t, func() { r.put("reveal", "v9", bytesOf('V', 50)) })
	if strings.Contains(said, "store alarm") {
		t.Fatalf("the first deposit said the alarm a second time: %q", said)
	}
}

func TestRetentionCannotBeShortened(t *testing.T) {
	// test_relay_store.py (9f, 9g): the environment lengthens the retention, never shortens it
	// below the floor.
	cfg := loadConfig(mapGetter{"DENDRA_RELAY_RETENTION": "1"}.Get, ".")
	if cfg.retention < retentionFloor {
		t.Fatalf("RETENTION=%f went below the floor", cfg.retention)
	}
	cfg = loadConfig(mapGetter{"DENDRA_RELAY_RETENTION": "2592000"}.Get, ".")
	if cfg.retention != 30*86400 {
		t.Fatalf("RETENTION=%f, want the lengthened value", cfg.retention)
	}
}

func TestBrokenStoreRefusesToServe(t *testing.T) {
	// test_relay_store.py (10): without a writable store, the relay refuses to serve.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	os.WriteFile(blocker, []byte("file"), 0o600)
	r := newTestRelay(t, nil)
	r.cfg.storeDir = filepath.Join(blocker, "sub")
	if _, err := r.bootStore(); err == nil {
		t.Fatalf("the boot opened a store inside a file")
	}
	if err := r.put("reveal", "x", []byte("y")); err == nil {
		t.Fatalf("a deposit was accepted with no store")
	}
}

func TestNoStoreValueDisablesPersistence(t *testing.T) {
	// test_relay_store.py (11): no value of DENDRA_RELAY_STORE makes the relay volatile. The
	// loader folds every blank or exotic value onto the default directory, never onto nothing.
	for _, val := range []string{"", "0", "off", "none", "false", ":memory:"} {
		cfg := loadConfig(mapGetter{"DENDRA_RELAY_STORE": val}.Get, "/exe")
		if cfg.storeDir == "" {
			t.Fatalf("DENDRA_RELAY_STORE=%q left no store directory: the relay would be volatile", val)
		}
	}
}

// mapGetter is a getenv over a map; its Get method has the signature the loader takes.
type mapGetter map[string]string

func (m mapGetter) Get(k string) string { return m[k] }

func TestNoIdentifierLeaksThroughStats(t *testing.T) {
	// test_relay_hardening.py::test_NO_identifier_leaks_through_the_counters, held here too since
	// this file builds the fullest store: no fragment of a deposited key may appear in /stats.
	r := newTestRelay(t, nil)
	jid, mid := "job1785333936418", "miner7"
	r.put("pub", jid+"__"+mid, []byte(`{"pub":"ab"}`))
	var buf strings.Builder
	r.statsDoc().marshal(&buf)
	raw := buf.String()
	for _, leak := range []string{jid, mid, jid + "__" + mid} {
		if strings.Contains(raw, leak) {
			t.Fatalf("/stats carries an identifier (%s)", leak)
		}
	}
}
