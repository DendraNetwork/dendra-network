package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func judgeCounts(since int64) *JudgeOutcomes {
	return &JudgeOutcomes{Since: since, Period: strings.Repeat("a", 32), Valid: map[string]int64{"sc-valid": 3}, Abstained: map[string]int64{"gen-fail": 1}}
}

func TestJudgeStagesReportContract(t *testing.T) {
	now := time.Now()
	judge := testIdentity()
	judge.Role = Judge
	report := func(i Identity, kind Kind, p Payload) error {
		_, err := NewReport(testScope(), i, 1, kind, now, 0, p)
		return err
	}
	good := func() *JudgeOutcomes { return judgeCounts(now.Unix() - 60) }
	if err := report(judge, JudgeStages, Payload{Judging: good()}); err != nil {
		t.Fatal(err)
	}
	if err := report(judge, JudgeStages, Payload{Judging: &JudgeOutcomes{Since: now.Unix(), Period: strings.Repeat("b", 32)}}); err != nil {
		t.Fatalf("a judge that settled nothing yet was refused: %v", err)
	}
	for name, change := range map[string]func(*JudgeOutcomes){
		"a job identifier as a stage": func(o *JudgeOutcomes) { o.Valid["job-184467"] = 1 },
		"a text as a stage":           func(o *JudgeOutcomes) { o.Refused = map[string]int64{"what is the capital": 1} },
		"a zero count":                func(o *JudgeOutcomes) { o.Valid["slash"] = 0 },
		"a negative count":            func(o *JudgeOutcomes) { o.Valid["slash"] = -1 },
		"a count out of range":        func(o *JudgeOutcomes) { o.Valid["slash"] = maxJudgeCount + 1 },
		"no start":                    func(o *JudgeOutcomes) { o.Since = 0 },
		"no period":                   func(o *JudgeOutcomes) { o.Period = "" },
		"a text as a period":          func(o *JudgeOutcomes) { o.Period = "job-184467" },
		"a start in the future":       func(o *JudgeOutcomes) { o.Since = now.Unix() + 3600 },
	} {
		o := good()
		change(o)
		if report(judge, JudgeStages, Payload{Judging: o}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if report(testIdentity(), JudgeStages, Payload{Judging: good()}) == nil {
		t.Error("a miner's report of judge stages was accepted")
	}
	if report(judge, JudgeStages, Payload{}) == nil {
		t.Error("a report of judge stages without counts was accepted")
	}
	if report(judge, JudgeStages, Payload{Judging: good(), Metrics: []Metric{Unavailable("last_success")}}) == nil {
		t.Error("judge stages mixed with other readings were accepted")
	}
	// The kinds a released collector takes stay as they were: it refuses a whole report for one unknown field.
	for _, kind := range []Kind{Heartbeat, Health} {
		if report(judge, kind, Payload{Judging: good()}) == nil {
			t.Errorf("a %s report carried the judge's counts", kind)
		}
	}
}

func TestJudgeStageNamesMatchTheSchema(t *testing.T) {
	var schema struct {
		Defs struct {
			Counts struct {
				Names struct {
					Enum []string `json:"enum"`
				} `json:"propertyNames"`
			} `json:"judgeStageCounts"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(reportSchema, &schema); err != nil {
		t.Fatal(err)
	}
	named := map[string]bool{}
	for _, name := range schema.Defs.Counts.Names.Enum {
		named[name] = true
		if !judgeStageNames[name] {
			t.Errorf("report.schema.json names the stage %q, which judge.go does not", name)
		}
	}
	for name := range judgeStageNames {
		if !named[name] {
			t.Errorf("judge.go names the stage %q, which report.schema.json does not", name)
		}
	}
}

func TestRestoredCountsKeepTheirStart(t *testing.T) {
	now := time.Now()
	since := now.Unix() - 3600
	o, ok := JudgeOutcomes{Since: since, Period: strings.Repeat("a", 32), Valid: map[string]int64{"sc-valid": 4, "from-a-later-kit": 2, "slash": -3}}.Restore(now)
	if !ok || o.Since != since || len(o.Valid) != 2 || o.Valid["sc-valid"] != 4 || o.Valid[JudgeOtherStage] != 2 {
		t.Fatalf("restored %+v, %t", o, ok)
	}
	if !o.valid(now.Unix()) {
		t.Fatal("the restored counts cannot be sent")
	}
	if _, ok := (JudgeOutcomes{Since: now.Unix() + 3600, Period: strings.Repeat("a", 32)}).Restore(now); ok {
		t.Fatal("counts that start in the future were restored")
	}
	if _, ok := (JudgeOutcomes{Since: since}).Restore(now); ok {
		t.Fatal("counts without a period were restored")
	}
	if a, b := NewJudgeOutcomes(now), NewJudgeOutcomes(now); !a.valid(now.Unix()) || a.Period == b.Period {
		t.Fatalf("two new periods are %+v and %+v", a, b)
	}
}

func stagesAgent(t *testing.T, role Role, endpoint string) *Agent {
	t.Helper()
	q, err := OpenQueue(t.TempDir(), role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	return &Agent{Scope: testScope(), Endpoint: endpoint, Queue: q, Collect: func(_ context.Context, kind Kind) Payload {
		if kind == JudgeStages {
			return Payload{Judging: judgeCounts(time.Now().Unix() - 60)}
		}
		return Payload{}
	}}
}

// releasedCollector answers as the collector released before the judge's counts: a report of a kind it does not know
// is a bad request, and the others are acknowledged.
func releasedCollector(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	report, err := DecodeReport(raw)
	if err != nil || report.Kind == JudgeStages {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
}

func TestAReleasedCollectorKeepsGettingTheOtherReports(t *testing.T) {
	var known atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !known.Load() {
			releasedCollector(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		report, _ := DecodeReport(raw)
		fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
	}))
	defer server.Close()
	a := stagesAgent(t, Judge, server.URL)
	var said []string
	a.Log = func(s string) { said = append(said, s) }
	for range 2 {
		if wait := a.sendJudgeStages(context.Background()); wait != judgeStagesEvery {
			t.Fatalf("a refused report is offered again after %s, want %s", wait, judgeStagesEvery)
		}
	}
	if len(said) != 1 || !strings.Contains(said[0], "stay on this machine") {
		t.Fatalf("the refusal was reported as %q, want one line", said)
	}
	// Taken once, then refused by a collector without these counts: the refusal is printed again.
	known.Store(true)
	a.sendJudgeStages(context.Background())
	known.Store(false)
	a.sendJudgeStages(context.Background())
	if len(said) != 2 {
		t.Fatalf("a refusal after a success was reported as %q, want a second line", said)
	}
	if _, err := a.Queue.Append(a.Scope, Heartbeat, time.Now(), 0, Payload{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Deliver(context.Background()); err != nil {
		t.Fatalf("a refused report of judge stages holds back the other reports: %v", err)
	}
}

func TestJudgeStagesAreAcknowledgedAndRetried(t *testing.T) {
	var got atomic.Pointer[Report]
	answer := http.StatusServiceUnavailable
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		report, err := DecodeReport(raw)
		if err != nil || answer != http.StatusOK {
			w.WriteHeader(answer)
			return
		}
		got.Store(&report)
		fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
	}))
	defer server.Close()
	a := stagesAgent(t, Judge, server.URL)
	if wait := a.sendJudgeStages(context.Background()); wait != judgeStagesRetry {
		t.Fatalf("a collector that is away is tried again after %s, want %s", wait, judgeStagesRetry)
	}
	answer = http.StatusOK
	if wait := a.sendJudgeStages(context.Background()); wait != judgeStagesEvery {
		t.Fatalf("an acknowledged report is followed after %s, want %s", wait, judgeStagesEvery)
	}
	r := got.Load()
	if r == nil || !r.Verify(a.Queue.PublicKey()) || r.Counter != 2 {
		t.Fatalf("the collector received %+v", r)
	}
	p, err := r.Payload()
	if err != nil || p.Judging == nil || p.Judging.Valid["sc-valid"] != 3 {
		t.Fatalf("the collector read %+v: %v", p, err)
	}
}

// Only a judge offers counts, once its queue is delivered.
func TestOnlyAJudgeSendsStages(t *testing.T) {
	for _, role := range []Role{Judge, Miner} {
		sent := make(chan Kind, 16)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			report, _ := DecodeReport(raw)
			fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
			sent <- report.Kind
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		a := stagesAgent(t, role, server.URL)
		var asked atomic.Bool
		counts := a.Collect
		a.Collect = func(ctx context.Context, kind Kind) Payload {
			if kind == JudgeStages {
				asked.Store(true)
			}
			return counts(ctx, kind)
		}
		if _, err := a.Queue.Append(a.Scope, Heartbeat, time.Now(), 0, Payload{}); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { a.Run(ctx); close(done) }()
		stages := false
		for waiting := true; waiting; {
			select {
			case kind := <-sent:
				if stages = kind == JudgeStages; stages {
					waiting = false
				}
			case <-ctx.Done():
				waiting = false
			}
		}
		cancel()
		<-done
		server.Close()
		if stages != (role == Judge) || asked.Load() != (role == Judge) {
			t.Errorf("role %s: stages asked for = %t, sent = %t", role, asked.Load(), stages)
		}
	}
}

// The counts go once an hour however many turns the delivery loop makes, and never before the queue is delivered.
func TestJudgeStagesKeepTheirPace(t *testing.T) {
	var away atomic.Bool
	away.Store(true)
	beats, counts := make(chan struct{}, 64), make(chan struct{}, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		report, _ := DecodeReport(raw)
		if report.Kind == JudgeStages {
			counts <- struct{}{}
		} else {
			beats <- struct{}{}
			if away.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
	}))
	defer server.Close()
	a := stagesAgent(t, Judge, server.URL)
	a.turn = 20 * time.Millisecond
	beat := func() {
		t.Helper()
		if _, err := a.Queue.Append(a.Scope, Heartbeat, time.Now(), 0, Payload{}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(what string, from chan struct{}) {
		t.Helper()
		select {
		case <-from:
		case <-time.After(20 * time.Second):
			t.Fatalf("no %s in 20 s", what)
		}
	}
	beat()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	wait("heartbeat", beats)
	wait("second try of a heartbeat", beats)
	if len(counts) != 0 {
		t.Fatal("the counts went out while the queue was held back")
	}
	away.Store(false)
	wait("counts", counts)
	for len(beats) > 0 {
		<-beats
	}
	for range 4 {
		beat()
		wait("heartbeat", beats)
		time.Sleep(5 * a.turn) // a turn delivers all it finds: the next heartbeat goes in a later one
	}
	if n := len(counts); n != 0 {
		t.Fatalf("the counts went out %d more time(s) within the hour", n)
	}
}

func TestACountStopsAtItsHighestValue(t *testing.T) {
	counts := map[string]int64{"slash": maxJudgeCount}
	CountStage(&counts, "slash")
	if counts["slash"] != maxJudgeCount {
		t.Fatalf("the count reached %d, and a report takes %d at most", counts["slash"], maxJudgeCount)
	}
}
