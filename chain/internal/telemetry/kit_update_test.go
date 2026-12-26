package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func testVisits(now int64) *UpdateVisits {
	return &UpdateVisits{Schedule: "cron", Proof: "ok", Since: now - 90000, Visit: now - 60, At: now - 50, Result: "updated", Target: "v1.0.9"}
}

func TestKitUpdateReportContract(t *testing.T) {
	now := time.Now()
	report := func(role Role, kind Kind, p Payload) error {
		i := testIdentity()
		i.Role = role
		_, err := NewReport(testScope(), i, 1, kind, now, 0, p)
		return err
	}
	for _, role := range []Role{Miner, Judge} {
		if err := report(role, KitUpdate, Payload{Updates: testVisits(now.Unix())}); err != nil {
			t.Fatal(role, err)
		}
	}
	for name, change := range map[string]func(*UpdateVisits){
		"a path as a schedule":     func(v *UpdateVisits) { v.Schedule = "/srv/someone" },
		"a text as a result":       func(v *UpdateVisits) { v.Result = "docker compose up failed" },
		"a name as a reason":       func(v *UpdateVisits) { v.Reason = "someone" },
		"a text as a proof":        func(v *UpdateVisits) { v.Proof = "permission denied" },
		"a branch as a release":    func(v *UpdateVisits) { v.Target = "main" },
		"a visit in the future":    func(v *UpdateVisits) { v.Visit = now.Unix() + 3600 },
		"a negative date":          func(v *UpdateVisits) { v.Since = -1 },
		"a negative count":         func(v *UpdateVisits) { v.Misses = -1 },
		"a count that is no count": func(v *UpdateVisits) { v.Misses = 1 << 40 },
	} {
		v := testVisits(now.Unix())
		change(v)
		if report(Miner, KitUpdate, Payload{Updates: v}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if report(Node, KitUpdate, Payload{Updates: testVisits(now.Unix())}) == nil {
		t.Error("a node's report of update visits was accepted")
	}
	if report(Miner, KitUpdate, Payload{}) == nil {
		t.Error("a report of update visits without visits was accepted")
	}
	// A released collector refuses a whole report for one unknown field: the kinds it takes stay as they were.
	for _, kind := range []Kind{Heartbeat, Health, JudgeStages} {
		p := Payload{Updates: testVisits(now.Unix())}
		if kind == JudgeStages {
			p.Judging = judgeCounts(now.Unix() - 60)
		}
		if report(Judge, kind, p) == nil {
			t.Errorf("a %s report carried the update visits", kind)
		}
	}
}

func TestReadUpdateVisits(t *testing.T) {
	now := time.Now()
	v, ok := ReadUpdateVisits(fmt.Appendf(nil, `{"schedule":"launchd","proof":"no_wget","since":5,"visit":%d,"at":-3,"result":"exploded","reason":"/srv/someone","target":"someone","misses":3}`, now.Unix()+9000), now)
	want := UpdateVisits{Schedule: UpdateOther, Proof: UpdateOther, Since: 5, Result: UpdateOther, Reason: UpdateOther, Misses: 3}
	if !ok || v != want {
		t.Fatalf("read %+v, want %+v", v, want)
	}
	if !v.valid(now.Unix()) {
		t.Fatal("what was read back is refused by the collector")
	}
	for _, raw := range []string{"", "[]", "{}", `{"schedule":"cron"}`} {
		if _, ok := ReadUpdateVisits([]byte(raw), now); ok {
			t.Errorf("%q was taken for a record", raw)
		}
	}
	if (UpdateVisits{Since: now.Unix() - 3600}).Overdue(now) {
		t.Error("a kit installed an hour ago is said to have missed its visits")
	}
	if !(UpdateVisits{Since: now.Unix() - 3*86400}).Overdue(now) {
		t.Error("a kit without a visit for three days is not said to have missed any")
	}
}

// The words of the kit's shell scripts, the ones of this package and the ones of the published schema are the same.
func TestUpdateWordsMatchTheKitAndTheSchema(t *testing.T) {
	kit := filepath.Join("..", "..", "..", "deploy", "mainnet-miner")
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(kit, name))
		if err != nil {
			t.Skip("the kit is not beside this module:", err)
		}
		return string(raw)
	}
	update, schedule := read("kit_update.sh"), read("update-schedule.sh")
	written := func(text, pattern string) []string {
		var words []string
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			if !slices.Contains(words, m[1]) {
				words = append(words, m[1])
			}
		}
		if len(words) == 0 {
			t.Fatalf("%s matches nothing", pattern)
		}
		return words
	}
	for _, c := range []struct {
		name  string
		words []string
		list  []string
	}{
		{"reason", written(update, `\bSTEP=([a-z_]+)`), updateReasons},
		{"result", append(written(update, `\bAPP_RESULT=([a-z]+)`), written(update, `\boutcome=([a-z]+)`)...), updateResults},
		{"schedule", append(written(schedule, `\bscheduler=([a-z]+)`), written(schedule, `\bSCHEDULER=([a-z]+)`)...), updateSchedules},
		{"proof", append(written(schedule, `\bfound=([a-z_]*[a-z])\b`), written(schedule, `\bproof=([a-z_]+)`)...), updateFound},
		{"proof", written(update, `\bSTEP=([a-z_]+)`), updateFound},
	} {
		for _, word := range c.words {
			if !slices.Contains(c.list, word) {
				t.Errorf("the kit writes the %s %q, which no report can carry", c.name, word)
			}
		}
	}
	var schema struct {
		Defs struct {
			Visits struct {
				Properties map[string]struct{ Enum []string }
			} `json:"updateVisits"`
		} `json:"$defs"`
	}
	raw, err := os.ReadFile("report.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string][]string{"schedule": updateSchedules, "proof": updateFound, "result": updateResults, "reason": updateReasons} {
		want := append(slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == "" }), UpdateOther)
		got := slices.Clone(schema.Defs.Visits.Properties[name].Enum)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the schema lists %v, the code %v", name, got, want)
		}
	}
}

// A collector released before this kind answers 400 to it alone: the other reports go on.
func TestAReleasedCollectorRefusesOnlyTheUpdateVisits(t *testing.T) {
	var kinds []Kind
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		report, err := DecodeReport(raw)
		kinds = append(kinds, report.Kind)
		if err != nil || report.Kind == KitUpdate {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
	}))
	defer server.Close()
	a := stagesAgent(t, Miner, server.URL)
	var said []string
	a.Log = func(s string) { said = append(said, s) }
	if wait := a.sendKitUpdate(context.Background()); wait != judgeStagesEvery || len(kinds) != 0 {
		t.Fatalf("a miner without a kit's record sent %v and waits %s", kinds, wait)
	}
	a.Collect = func(_ context.Context, kind Kind) Payload {
		if kind == KitUpdate {
			return Payload{Updates: testVisits(time.Now().Unix())}
		}
		return Payload{}
	}
	for range 2 {
		if wait := a.sendKitUpdate(context.Background()); wait != judgeStagesEvery {
			t.Fatalf("a refused report is offered again after %s, want %s", wait, judgeStagesEvery)
		}
	}
	if len(said) != 1 || !strings.Contains(said[0], "stay on this machine") {
		t.Fatalf("the refusal was reported as %q, want one line", said)
	}
	if _, err := a.Queue.Append(a.Scope, Heartbeat, time.Now(), 0, Payload{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Deliver(context.Background()); err != nil || kinds[len(kinds)-1] != Heartbeat {
		t.Fatalf("a refused report of update visits holds back the others: %v, %v", kinds, err)
	}
}

func TestTheDeliveryLoopSendsTheUpdateVisits(t *testing.T) {
	for role, want := range map[Role]bool{Miner: true, Judge: true, Node: false} {
		got := make(chan struct{}, 8)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			report, _ := DecodeReport(raw)
			if report.Kind == KitUpdate {
				got <- struct{}{}
			}
			fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
		}))
		a := stagesAgent(t, role, server.URL)
		a.turn = 20 * time.Millisecond
		a.Collect = func(_ context.Context, kind Kind) Payload {
			if kind == KitUpdate {
				return Payload{Updates: testVisits(time.Now().Unix())}
			}
			return Payload{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if !want {
			cancel()
			ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		}
		done := make(chan struct{})
		go func() { a.Run(ctx); close(done) }()
		sent := false
		select {
		case <-got:
			sent = true
		case <-ctx.Done():
		}
		cancel()
		<-done
		server.Close()
		if sent != want {
			t.Errorf("%s: update visits sent %v, want %v", role, sent, want)
		}
	}
}
