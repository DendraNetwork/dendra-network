package presence

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeChain struct {
	answers map[string]Answer
	txs     [][]string
	txOut   string
	height  uint64
	ok      bool
}

func (f *fakeChain) Run(args ...string) Answer {
	key := strings.Join(args[:min(3, len(args))], " ")
	if a, found := f.answers[key]; found {
		return a
	}
	return Answer{Ran: true, Code: 1, Err: "Error: unexpected"}
}
func (f *fakeChain) NodeFlags() []string { return nil }
func (f *fakeChain) Tx(sub string, pos, flags []string) (string, error) {
	f.txs = append(f.txs, append(append([]string{sub}, pos...), flags...))
	return f.txOut, nil
}
func (f *fakeChain) Fate(string) (uint64, bool) { return f.height, f.ok }

const hash = "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"

func world(t *testing.T, challenge string, epoch, blocks, deadline, height int) (*fakeChain, *Prover, *[]string) {
	t.Helper()
	ok := func(s string) Answer { return Answer{Out: s, Ran: true} }
	f := &fakeChain{answers: map[string]Answer{
		"query jobs get-avail-challenge": ok(`{"challenge":"` + challenge + `","epoch":"` + strconv.Itoa(epoch) + `","avail_epoch_blocks":"` + strconv.Itoa(blocks) + `"}`),
		"query jobs params":              ok(`{"params":{"avail_deadline_blocks":"` + strconv.Itoa(deadline) + `"}}`),
		"status":                         ok(`{"sync_info":{"latest_block_height":"` + strconv.Itoa(height) + `"}}`),
	}, txOut: `{"txhash":"` + hash + `","code":0}`, height: 42, ok: true}
	logs := &[]string{}
	p := &Prover{ID: "dm1test", Dir: t.TempDir(), VSK: make([]byte, 64), Chain: f,
		Probe: func() Reading { return Reading{Answered, "", 0.1} },
		Prove: func(sk, alpha []byte) ([]byte, error) { return []byte("proof"), nil },
		Log:   func(s string) { *logs = append(*logs, s) }}
	return f, p, logs
}

func TestWindow(t *testing.T) {
	i := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		epoch, blocks int64
		deadline, h   *int64
		want          string
		next          *int64
	}{
		{0, 100, i(0), i(42), Open, i(100)}, {0, 100, i(42), i(42), Open, i(100)}, {0, 100, i(42), i(43), Closed, i(100)},
		{0, 100, i(0), i(100), Stale, i(100)}, {0, 100, nil, i(42), Unknown, i(100)}, {0, 100, i(0), nil, Unknown, i(100)},
		{0, 0, i(0), i(5), Unknown, nil}, {-1, 100, i(0), i(-5), Open, i(0)},
	} {
		got, next := Window(tc.epoch, tc.blocks, tc.deadline, tc.h)
		if got != tc.want || !reflect.DeepEqual(next, tc.next) {
			t.Fatalf("%+v: %s %v", tc, got, next)
		}
	}
}

func TestOnceProvesAndRemembers(t *testing.T) {
	f, p, logs := world(t, strings.Repeat("cd", 32), 0, 100, 0, 42)
	if got := p.Once(time.Unix(1000, 0), []string{"--kit-version", "17"}); got != strings.Repeat("cd", 32) {
		t.Fatal(got)
	}
	want := []string{"prove-availability", "dm1test", strings.Repeat("cd", 32), "70726f6f66", "--kit-version", "17"}
	if len(f.txs) != 1 || !reflect.DeepEqual(f.txs[0], want) {
		t.Fatal(f.txs)
	}
	b, _ := os.ReadFile(filepath.Join(p.Dir, RecordName))
	if string(b) != `{"challenge": "`+strings.Repeat("cd", 32)+`", "state": "proven", "epoch": 0, "height": 42, "txhash": "`+hash+`"}`+"\n" {
		t.Fatalf("%q", b)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "availability PROVEN (VRF) for challenge cdcdcdcdcdcd... (the served model answered a test request in 0.1 s)") {
		t.Fatal(*logs)
	}
}

func TestWindowClosedSaidOnceAndKept(t *testing.T) {
	f, p, logs := world(t, "aa11", 0, 100, 10, 42)
	for n := 0; n < 3; n++ {
		p.Once(time.Unix(int64(1000+60*n), 0), nil)
	}
	if len(f.txs) != 0 || len(*logs) != 1 || !strings.Contains((*logs)[0], "epoch 0 accepts proofs up to block 10, the chain is at 42") {
		t.Fatal(f.txs, *logs)
	}
	again := *p
	again.Last, again.saidFor = "", ""
	*logs = nil
	again.Once(time.Unix(2000, 0), nil)
	if len(f.txs) != 0 || len(*logs) != 0 {
		t.Fatal("a restart said or sent the closed window again", f.txs, *logs)
	}
}

func TestProbeRetryAndSaidOncePerChallenge(t *testing.T) {
	f, p, logs := world(t, "bb22", 0, 100, 0, 42)
	runs := 0
	p.Probe = func() Reading { runs++; return Reading{Silent, "the served model returned an empty answer", 0} }
	p.Once(time.Unix(1000, 0), nil)
	p.Once(time.Unix(1059, 0), nil)
	if runs != 1 {
		t.Fatal("probe retried before its pause", runs)
	}
	p.Once(time.Unix(1061, 0), nil)
	if runs != 2 || len(*logs) != 1 || len(f.txs) != 0 {
		t.Fatal(runs, *logs, f.txs)
	}
}

func TestRefusalsSettleOrRetry(t *testing.T) {
	for _, tc := range []struct {
		reason, state string
		settled       bool
	}{{"unauthorized", "", false}, {"failed: proof too late", WindowClosed, true}, {"failed: below min_kit_version", KitBelowFloor, true}} {
		f, p, _ := world(t, "cc33", 0, 100, 0, 42)
		f.txOut = `{"txhash":"` + hash + `","code":7,"raw_log":"` + tc.reason + `"}`
		f.ok = false
		f.height = 0 // a refused broadcast has no inclusion
		got := p.Once(time.Unix(1000, 0), []string{"--kit-version", "1"})
		if (got == "cc33") != tc.settled {
			t.Fatal(tc.reason, got)
		}
		rec := p.record()
		if s, _ := rec["state"].(string); s != tc.state {
			t.Fatal(tc.reason, rec)
		}
	}
}

func TestRecordedProofOnChainIsNotSentAgain(t *testing.T) {
	f, p, _ := world(t, "dd44", 0, 100, 0, 42)
	p.remember([]pair{{"challenge", "dd44"}, {"state", Proven}, {"epoch", int64(0)}, {"height", uint64(42)}, {"txhash", hash}})
	f.answers["query tx "+hash] = Answer{Out: `{"txhash":"` + hash + `","height":"42","code":7}`, Ran: true}
	p.Once(time.Unix(1000, 0), nil)
	if len(f.txs) != 1 {
		t.Fatal("a refused recorded proof was trusted")
	}
	f.answers["query tx "+hash] = Answer{Out: `{"txhash":"` + hash + `","height":"42"}`, Ran: true}
	p.Last = ""
	p.Once(time.Unix(1100, 0), nil)
	if len(f.txs) != 1 {
		t.Fatal("an accepted recorded proof was sent again")
	}
}

func TestUnreadChallenge(t *testing.T) {
	f, p, logs := world(t, "ee55", 0, 100, 0, 42)
	var notes []map[string]any
	p.Note = func(name string, v map[string]any) { notes = append(notes, v) }
	f.answers["query jobs get-avail-challenge"] = Answer{Out: "not JSON", Ran: true}
	p.Once(time.Unix(1000, 0), nil)
	f.answers["query jobs get-avail-challenge"] = Answer{Err: "Error: down", Ran: true, Code: 1}
	p.Once(time.Unix(1030, 0), nil)
	if len(notes) != 2 || notes[0]["result"] != "challenge unreadable" || notes[1]["result"] != "skipped" || len(*logs) != 2 {
		t.Fatal(notes, *logs)
	}
}

func TestMalformedChallengeIsReported(t *testing.T) {
	f, p, _ := world(t, "ee55", 0, 100, 0, 42)
	for _, tc := range []struct{ body, want string }{
		{`{}`, ""},
		{`{"challenge":""}`, ""},
		{`{"challenge":false}`, "skipped"},
		{`{"challenge":"ee55"}]`, "challenge unreadable"},
	} {
		var got string
		p.Note = func(_ string, v map[string]any) { got, _ = v["result"].(string) }
		f.answers["query jobs get-avail-challenge"] = Answer{Out: tc.body, Ran: true}
		p.Once(time.Unix(1000, 0), nil)
		if got != tc.want || len(f.txs) != 0 {
			t.Errorf("challenge %s: result %q, want %q and no transaction, got %d", tc.body, got, tc.want, len(f.txs))
		}
	}
}

func TestPassClockHoldAndAllowed(t *testing.T) {
	f, p, _ := world(t, "ff66", 0, 100, 0, 42)
	hold := "draining"
	p.Hold = func() string { return hold }
	p.Pass(time.Unix(1000, 0), true, nil)
	if len(f.txs) != 0 {
		t.Fatal("proved while draining")
	}
	hold = ""
	p.Allowed = func() (bool, string) { return false, "" }
	p.Pass(time.Unix(1001, 0), true, nil)
	if len(f.txs) != 0 {
		t.Fatal("proved for a miner the chain does not record")
	}
	p.Allowed = nil
	p.Pass(time.Unix(1010, 0), false, nil)
	if len(f.txs) != 0 {
		t.Fatal("the challenge was read before its clock")
	}
	p.Pass(time.Unix(1031, 0), false, func() []string { return []string{"--kit-version", "3"} })
	if len(f.txs) != 1 || f.txs[0][len(f.txs[0])-1] != "3" {
		t.Fatal(f.txs)
	}
}

func TestOffers(t *testing.T) {
	ok := func(s string) Answer { return Answer{Out: s, Ran: true} }
	base := []string{"tx", "jobs"}
	for _, tc := range []struct {
		a    Answer
		want int
	}{
		{ok("Usage:\n  dendrad tx jobs prove-availability [flags]\n\nFlags:\n      --kit-version uint\n"), 1},
		{ok("Usage:\n  dendrad tx jobs prove-availability [flags]\n\nFlags:\n      --from string\n"), 0},
		{ok("Usage:\n  dendrad tx jobs [command]\n"), 0},
		{ok("Usage:\n  something else\n"), -1},
		{ok("no usage here"), -1},
		{Answer{Ran: true, Code: 1}, -1},
	} {
		if got := Offers(tc.a, base, "prove-availability", "--kit-version"); got != tc.want {
			t.Fatalf("%q: %d", tc.a.Out, got)
		}
	}
}

func TestKitFlagsFollowEpochAndCLI(t *testing.T) {
	kit := uint64(17)
	answers := map[string]Answer{}
	run := func(args ...string) Answer {
		a, found := answers[strings.Join(args[:min(3, len(args))], " ")]
		if !found {
			return Answer{Ran: true, Code: 1}
		}
		return a
	}
	var said []string
	e := &Epoch{Run: run, Log: func(s string) { said = append(said, s) }}
	k := &KitCLI{Run: run, Log: func(s string) { said = append(said, s) }}
	e.Tick(time.Unix(0, 0), true)
	if got := KitFlags("dm1x", e, k, &kit); got != nil || e.Acting != "" {
		t.Fatal("flags before any epoch reading", got)
	}
	answers["query upgrade applied"] = Answer{Out: `{"height":"10"}`, Ran: true}
	answers["tx jobs prove-availability"] = Answer{Out: "Usage:\n  dendrad tx jobs prove-availability [flags]\n", Ran: true}
	e.Tick(time.Unix(130, 0), false)
	for n := 0; n < 2; n++ {
		if got := KitFlags("dm1x", e, k, &kit); got != nil {
			t.Fatal("flag sent with a CLI that lacks it", got)
		}
	}
	predates := 0
	for _, s := range said {
		if strings.Contains(s, "predates the plan") {
			predates++
		}
	}
	if predates != 1 {
		t.Fatal("predates not said exactly once", said)
	}
	k2 := &KitCLI{Run: func(args ...string) Answer {
		return Answer{Out: "Usage:\n  dendrad tx jobs prove-availability [flags]\n      --kit-version uint\n", Ran: true}
	}}
	if got := KitFlags("dm1x", e, k2, &kit); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) {
		t.Fatal(got)
	}
	delete(answers, "query upgrade applied")
	e.Tick(time.Unix(800, 0), false)
	if !e.Applied() || e.State != EpochUnknown {
		t.Fatal("an unread epoch dropped the last reading")
	}
}

func TestProbeGenerationStates(t *testing.T) {
	mode := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "refused":
			w.WriteHeader(500)
		case "empty":
			_, _ = w.Write([]byte(`{"response":""}`))
		case "slow":
			time.Sleep(1500 * time.Millisecond)
			_, _ = w.Write([]byte(`{"response":"ready"}`))
		default:
			_, _ = w.Write([]byte(`{"response":"ready"}`))
		}
	}))
	defer server.Close()
	g := Generator{Endpoint: server.URL, Model: "m"}
	for _, tc := range []struct{ mode, state, why string }{
		{"", Answered, ""}, {"refused", Silent, "(HTTP 500)"}, {"empty", Silent, "empty answer"}, {"slow", Unmeasured, "no answer within 1 s"},
	} {
		mode = tc.mode
		r := ProbeGeneration(g, 1, time.Now)
		if r.State != tc.state || !strings.Contains(r.Why, tc.why) {
			t.Fatalf("%s: %+v", tc.mode, r)
		}
	}
	served := Serving(func() Reading { return Reading{Answered, "", 0} }, func(string) (string, error) { return "", nil })()
	if served.State != Silent {
		t.Fatal("an empty embedding proved presence", served)
	}
}

func TestRecorderAnsweredSince(t *testing.T) {
	now := time.Unix(100, 0)
	runs := 0
	r := &Recorder{Probe: func() Reading { runs++; return Reading{Answered, "", 0} }, Clock: func() time.Time { return now }}
	if !r.AnsweredSince(now) || runs != 1 {
		t.Fatal("no probe run")
	}
	if !r.AnsweredSince(now) || runs != 1 {
		t.Fatal("a reading at t was not used")
	}
	if !r.AnsweredSince(now.Add(time.Second)) || runs != 2 {
		t.Fatal("a reading before t was used")
	}
}

func TestTxErr(t *testing.T) {
	if got := TxErr("unknown flag: --kit-version" + string(rune(10)) + "Usage: x"); got != "unknown flag: --kit-version" {
		t.Fatal(got)
	}
	if got := TxErr(`{"txhash":"` + hash + `","code":7,"raw_log":" proof too late "}`); got != "proof too late" {
		t.Fatal(got)
	}
	if got := TxErr("  plain failure  "); got != "plain failure" {
		t.Fatal(got)
	}
}

func TestDrain(t *testing.T) {
	dir := t.TempDir()
	if Drain(dir, true) {
		t.Fatal("drain invented")
	}
	if err := os.Symlink("absent", filepath.Join(dir, DrainName)); err != nil {
		t.Fatal(err)
	}
	if !Drain(dir, false) {
		t.Fatal("dangling drain ignored")
	}
}

func TestUnreadWindowNeverSigns(t *testing.T) {
	for _, tc := range []struct{ query, body string }{
		{"query jobs get-avail-challenge", `{"challenge":"ee","epoch":"broken","avail_epoch_blocks":"100"}`},
		{"query jobs get-avail-challenge", `{"challenge":"ee","epoch":null,"avail_epoch_blocks":10}`},
		{"query jobs get-avail-challenge", `{"challenge":"ee","avail_epoch_blocks":0}`},
		{"query jobs params", ""}, {"status", ""}, {"status", `{"sync_info":{"latest_block_height":true}}`},
		{"query jobs params", `{"params":{"avail_deadline_blocks":null}}`},
	} {
		f, p, _ := world(t, "ee", 0, 100, 0, 42)
		f.answers[tc.query] = Answer{Out: tc.body, Ran: tc.body != ""}
		p.Once(time.Now(), nil)
		if len(f.txs) > 0 {
			t.Errorf("%s %q: signed with unread window", tc.query, tc.body)
		}
	}
}

func TestUnreadInclusionDoesNotSignAgain(t *testing.T) {
	for _, initiallyProven := range []bool{false, true} {
		f, p, _ := world(t, "ee", 0, 100, 0, 42)
		f.ok = initiallyProven
		if !initiallyProven {
			f.height = 0
		}
		p.Once(time.Now(), nil)
		p = &Prover{ID: p.ID, Dir: p.Dir, VSK: p.VSK, Chain: f, Probe: p.Probe, Prove: p.Prove}
		p.Once(time.Now(), nil)
		f.answers["query tx "+hash] = Answer{Out: `{"height":"42","txhash":"` + hash + `"}`, Ran: true}
		p.Once(time.Now(), nil)
		if len(f.txs) != 1 || p.Last != "ee" {
			t.Errorf("after lookup recovery: submitted %d, last %q", len(f.txs), p.Last)
		}
	}
}

func TestKitFloorAfterUnknownEpochRetriesChallenge(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 100, 0, 42)
	f.txOut = `{"code":7,"txhash":"` + hash + `","raw_log":"below min_kit_version"}`
	f.ok = false
	f.height = 0 // a refused broadcast has no inclusion
	p.Once(time.Now(), nil)
	f.ok, f.height = true, 42
	f.txOut = `{"txhash":"` + hash + `"}`
	p.Once(time.Now(), []string{"--kit-version", "17"})
	if len(f.txs) != 2 || f.txs[1][len(f.txs[1])-1] != "17" || p.record()["state"] != Proven {
		t.Fatalf("after epoch recovered: transactions %v, record %v", f.txs, p.record())
	}
}

func TestPresenceWaitsForUpgradeReading(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 100, 0, 42)
	version := uint64(17)
	task := Task{Prover: p, Epoch: &Epoch{Run: f.Run}, CLI: &KitCLI{Run: func(...string) Answer {
		return Answer{Ran: true, Out: "Usage:\n  dendrad tx jobs prove-availability [flags]\n  --kit-version uint\n"}
	}}, Kit: &version}
	now := time.Now()
	task.Pass(now)
	if len(f.txs) != 0 {
		t.Errorf("unknown upgrade sent an unversioned proof: %v", f.txs)
	}
	f.answers["query upgrade applied"] = Answer{Ran: true, Out: `{"height":"10"}`}
	task.Pass(now.Add(EpochRetryEvery))
	if len(f.txs) != 1 || f.txs[0][len(f.txs[0])-1] != "17" {
		t.Errorf("recovered epoch transactions: %v", f.txs)
	}
}

func TestSimulatorRefusesUnversionedProof(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 100, 0, 42)
	f.txOut = "Error: failed to simulate tx: below min_kit_version"
	f.ok = false
	f.height = 0
	p.Once(time.Now(), nil)
	f.txOut = `{"txhash":"` + hash + `"}`
	f.ok = true
	f.height = 43
	p.Once(time.Now(), []string{"--kit-version", "17"})
	if len(f.txs) != 2 || p.Last != "ee" {
		t.Fatalf("simulation refusal stranded the challenge: %d submissions", len(f.txs))
	}
}

func TestUnreadPresenceReceiptNeverSigns(t *testing.T) {
	for _, body := range []string{"{", "{}", `{"state":"pending"}`, `{"challenge":"ee","state":"unknown"}`, "dangling"} {
		f, p, _ := world(t, "ee", 0, 100, 0, 42)
		path := filepath.Join(p.Dir, RecordName)
		var err error
		if body == "dangling" {
			err = os.Symlink("missing", path)
		} else {
			err = os.WriteFile(path, []byte(body), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		p.Once(time.Now(), nil)
		if len(f.txs) != 0 {
			t.Errorf("receipt %q allowed %d submissions", body, len(f.txs))
		}
	}
}

func TestSimulationTextCannotClearAcceptedProof(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 100, 0, 42)
	f.txOut = `{"txhash":"` + hash + `","code":0,"raw_log":"failed to simulate tx: below min_kit_version"}`
	f.height, f.ok = 0, false
	p.Once(time.Now(), nil)
	p.Once(time.Now(), nil)
	if len(f.txs) != 1 || p.record()["txhash"] != hash {
		t.Fatalf("accepted broadcast lost its receipt: %d submissions", len(f.txs))
	}
}
