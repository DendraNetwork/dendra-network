package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/revealmark"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func noServers(r *http.Request) *http.Response {
	out := httptest.NewRecorder()
	out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
	switch {
	case strings.HasSuffix(r.URL.Path, "/current_models"):
		out.WriteString(`{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"future","kind":"MODEL_KIND_TEXT","min_mem_mb":"12288","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"25"}}]}`)
	case strings.HasSuffix(r.URL.Path, "/miner"):
		out.WriteString(`{"miner":[],"pagination":{"next_key":null}}`)
	default:
		return nil
	}
	return out.Result()
}

func TestMissingBlockHeightCannotAuthorizePayment(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", goodAnswer, 200)
	original := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
			out := httptest.NewRecorder()
			fmt.Fprint(out, `{"block":{"header":{"time":"2026-12-01T12:00:00Z"}}}`)
			return out.Result(), nil
		}
		return original.RoundTrip(r)
	})
	if sent, err := w.step(context.Background()); err == nil || sent || g.calls.Load() != 0 {
		t.Fatal("incomplete chain head authorized payment", sent, err)
	}
}

func TestUnservedClassIsRecordedWithoutPayment(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	original := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if out := noServers(r); out != nil {
			return out, nil
		}
		return original.RoundTrip(r)
	})
	sent, err := w.step(context.Background())
	if sent || g.calls.Load() != 0 || err != nil {
		t.Fatalf("unserved class reached payment: sent=%v calls=%d err=%v", sent, g.calls.Load(), err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil || !strings.Contains(string(raw), "no serving miner") {
		t.Fatalf("missing availability status: %s %v", raw, err)
	}
}

func TestRefusedOpeningsRotateToOtherClasses(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	models, online := fleet(map[string][2]int{"text-12gb": {1, 1}, "text-24gb": {1, 1}, "text-8gb": {1, 1}})
	weights := keepOnline(models, online)
	s := state{Day: now.Format(time.DateOnly), Use: map[string]usage{}}
	s.creditPayment(s.Day, "text-8gb")
	for _, want := range []string{"text-12gb", "text-24gb", "text-8gb"} {
		m, _ := choose(models, weights, &s, 2, now)
		if m == nil || m.Class != want {
			t.Fatalf("got %v, want %s", m, want)
		}
		if m.Class == "text-8gb" {
			break
		}
		s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: m.ID, Class: m.Class, JobID: m.ID}
		s.Pending, s.QuotaHeld = s.Active.JobID, true
		s.finishSlot(0, true)
		s.coolModel(m.ID, now)
	}
	m, shares := choose(models, weights, &s, 2, now.Add(refusalCooldown))
	if m == nil || m.Class != "text-12gb" || shares["text-12gb"].Opened != 0 || shares["text-12gb"].Paid != 0 {
		t.Fatalf("refusal used part of the opening limit or the class's turn: %v %+v", m, shares["text-12gb"])
	}
}

func TestAllocationAndImageDryRun(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	models := []candidate{
		{ID: "a", Class: "text-8gb", Kind: "text", Fee: 2, Miners: []string{"1", "2", "3", "4", "5"}},
		{ID: "b", Class: "text-8gb", Kind: "text", Fee: 2, Miners: []string{"1", "2"}},
		{ID: "c", Class: "text-12gb", Kind: "text", Fee: 2, Miners: []string{"3"}},
		{ID: "picture", Class: "image-8gb", Kind: "image", Fee: 1, Miners: []string{"1"}, Reason: "no gateway adapter for this work kind"},
	}
	online := map[string]bool{"1": true, "2": true, "3": true, "4": true, "5": true}
	w := workload{cfg: config{dayBudget: 60, total: 60}}
	s := state{Day: now.Format(time.DateOnly), DayBudget: w.cfg.dayBudget, DaySpent: 20, Spent: 20, Use: map[string]usage{"c": {Turns: 10, Reserved: 20}}}
	weights := keepOnline(models, online)
	for i := range models {
		if models[i].Reason == "" {
			models[i].Reason = w.fundsAvailable(&s, 60, models[i].Fee)
		}
	}
	s.creditPayment(s.Day, "text-8gb")
	m, shares := choose(models, weights, &s, 168, now)
	if m == nil || m.ID != "c" || shares["text-8gb"].Weight != 5 || shares["image-8gb"] != nil {
		t.Fatalf("a class share limited an affordable job, or the inventory was wrong: %v %+v", m, shares)
	}
}

func TestRefusalAndRestart(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", `{"error":{"code":"opening_refused"},"workload":{"opening_refused":true,"not_broadcast":true,"message":"code 23: fee too high for the optimistic Nash equilibrium"}}`, 409)
	if sent, err := w.step(context.Background()); err != nil || sent {
		t.Fatal(sent, err)
	}
	var j workloadobs.Job
	raw, err := os.ReadFile(filepath.Join(dir, "fixture-observation.json"))
	if err != nil || json.Unmarshal(raw, &j) != nil || j.ChainCode == nil || *j.ChainCode != 23 || !strings.Contains(j.Error, "Nash equilibrium") || j.Match != nil || j.AnswerChars != nil || j.Cost == nil || *j.Cost != 0 {
		t.Fatalf("lost certified refusal: %+v %v", j, err)
	}
	restored := restartDriver(w)
	if sent, err := restored.step(context.Background()); err != nil || sent || g.calls.Load() != 1 {
		t.Fatal("restart lost the cooldown", sent, err)
	}
	at := w.now().Add(refusalCooldown)
	restored.now = func() time.Time { return at }
	if sent, err := restored.step(context.Background()); err != nil || sent || g.calls.Load() != 2 {
		t.Fatal("cooldown blocked a retry after it expired", sent, err)
	}
	s, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil || s.Ack == j.JobID || s.Pending != "" {
		t.Fatal("replayed the refused job", err)
	}
}

func TestServedClassesRotateAfterAnOpeningRefusal(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	original := w.http.Transport
	var posts []string
	var recorded []*workloadobs.Job
	w.put = func(ctx context.Context, job *workloadobs.Job) error {
		copy := *job
		recorded = append(recorded, &copy)
		return nil
	}
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/current_models"):
			fmt.Fprint(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"twelve","kind":"MODEL_KIND_TEXT","min_mem_mb":"12288","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"25"}},{"model":{"id":"z-eight","kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"50"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/miner"):
			fmt.Fprint(out, `{"miner":[{"miner_id":"dendra1miner","served":[{"model_id":"vec","since_height":"1"},{"model_id":"twelve","since_height":"1"},{"model_id":"z-eight","since_height":"1"}]}],"pagination":{}}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			var request struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			posts = append(posts, request.Model+"/"+r.Header.Get("X-Dendra-Fee"))
			id := r.Header.Get("X-Dendra-Job")
			if request.Model == "twelve" {
				out.WriteHeader(409)
				fmt.Fprintf(out, `{"workload":{"job_id":%q,"opening_refused":true,"not_broadcast":true,"chain_code":23,"message":"fee too high for the optimistic Nash equilibrium"}}`, id)
			} else {
				fmt.Fprintf(out, `{"model":%q,"choices":[{"message":{"content":"42"}}],"dendra":{"job_id":%q},"workload":{"job_id":%q}}`, request.Model, id, id)
			}
		default:
			return original.RoundTrip(r)
		}
		return out.Result(), nil
	})
	for i := range 2 {
		restart := restartDriver(w)
		if sent, err := restart.step(context.Background()); err != nil || sent != (i == 1) {
			t.Fatal("unexpected dispatch result", sent, err)
		}
	}
	if strings.Join(posts, ",") != "twelve/25,z-eight/50" {
		t.Fatal("incorrect class rotation or escrow", posts)
	}
	for _, j := range recorded {
		if j.Class == "text-12gb" && j.Cost != nil && *j.Cost == 0 && j.ChainCode != nil && *j.ChainCode == 23 {
			return
		}
	}
	t.Fatal("the certified refusal was not recorded at zero cost")
}

func TestIndexedStagesAndDurations(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	w.cfg.relay = "http://relay"
	listed := []string{"jid"}
	const root = "142491294c1a22b90ee814398345f7fe0f1c677487d525a3205d65fa2953889a"
	original := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/txs"):
			var rows []any
			for i, m := range []string{"jid__primary", "e7__reveals__primary", "jid__verdict__judge", "other__primary"} {
				rows = append(rows, map[string]any{"height": strconv.Itoa(44 + i), "timestamp": time.Unix(int64(44+i), 0).UTC(), "code": 0, "tx": map[string]any{"body": map[string]any{"messages": []any{map[string]string{"@type": "/dendra.jobs.v1.MsgCreateCommit", "job_id": m, "prompt_commit": root, "kind": "revealmark"}}}}})
			}
			json.NewEncoder(out).Encode(map[string]any{"total": "4", "tx_responses": rows})
		case strings.HasSuffix(r.URL.Path, "/reveal/markerlist__e7__primary"):
			json.NewEncoder(out).Encode(map[string]any{"epoch": 7, "miner": "primary", "root": root, "jobs": listed})
		case strings.Contains(r.URL.Path, "/beacon/"):
			h, _ := strconv.Atoi(r.Header.Get("x-cosmos-block-height"))
			seed := ""
			if h >= 43 {
				seed = "seed"
			}
			fmt.Fprintf(out, `{"beacon":{"job_id":"jid","seed":%q}}`, seed)
		case strings.Contains(r.URL.Path, "/assigned_committee/"):
			out.WriteString(`{"members":["primary"]}`)
		case strings.HasSuffix(r.URL.Path, "/blocks/43"):
			out.WriteString(`{"block":{"header":{"height":"43","time":"1970-01-01T00:00:43Z"}}}`)
		default:
			return original.RoundTrip(r)
		}
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		return out.Result(), nil
	})
	at := time.Unix(42, 0).UTC()
	end := time.Unix(50, 0).UTC()
	j := workloadobs.Job{JobID: "jid", Stages: map[string]workloadobs.Stage{"open": {Time: &at, Height: 42}, "settle": {Time: &end, Height: 50}}}
	if err := w.readStages(context.Background(), &j, 42, 50); err != nil {
		t.Fatal(err)
	}
	j.RefreshDurations()
	if j.Stages["draw"].Height != 43 || j.Stages["commit"].Height != 44 || j.Stages["reveal"].Height != 45 || j.Stages["reveal"].Evidence != "epoch_marker" || j.Stages["verdict"].Height != 46 || j.Durations["verdict_settle"] != 4 || j.MinerID != "primary" {
		t.Fatalf("incorrect stages: %+v", j)
	}
	listed = []string{"jid", "different-job"}
	delete(j.Stages, "reveal")
	if err := w.readStages(context.Background(), &j, 42, 50); err != nil {
		t.Fatal(err)
	}
	if _, ok := j.Stages["reveal"]; ok {
		t.Fatal("unproved reveal from a forged relay list")
	}
}

func TestLateVerdictIsCollectedAfterSettlement(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	var phase string
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		if !strings.HasSuffix(r.URL.Path, "/txs") {
			t.Fatalf("unexpected stage query %s", r.URL)
		}
		out.WriteString(`{"total":"1","tx_responses":[{"height":"77","timestamp":"2026-12-01T12:07:00Z","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgRevealVerdict","job_id":"w0123456789abcdef0123456789abcdef"}]}}}]}`)
		return out.Result(), nil
	})
	err := w.scanMessages(context.Background(), 70, 80, func(id, name string, r receipt) error { phase = id + "/" + name; return nil })
	if err != nil || phase != "w0123456789abcdef0123456789abcdef/verdict" {
		t.Fatalf("late verdict lost: %q %v", phase, err)
	}
}

func TestLiveRegistryPaginationAndImageAdapter(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", goodAnswer, 200)
	original := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(r.URL.Path, "/current_models"):
			out.WriteString(`{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"future-image","kind":"MODEL_KIND_IMAGE","min_mem_mb":"40960","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"25"}},{"model":{"id":"future-text","kind":"MODEL_KIND_TEXT","min_mem_mb":"16384","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"50"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/miner"):
			if r.Header.Get("x-cosmos-block-height") != "41" {
				t.Fatal("unanchored inventory")
			}
			out.Header().Set("x-cosmos-block-height", "41")
			if r.URL.Query().Get("pagination.key") == "" {
				out.WriteString(`{"miner":[{"miner_id":"no-embedder","served":[{"model_id":"future-text","since_height":"1"}]}],"pagination":{"next_key":"eA=="}}`)
			} else {
				out.WriteString(`{"miner":[{"miner_id":"ready","served":[{"model_id":"vec","since_height":"1"},{"model_id":"future-text","since_height":"42"},{"model_id":"future-image","since_height":"1"}]}],"pagination":{}}`)
			}
		default:
			return original.RoundTrip(r)
		}
		return out.Result(), nil
	})
	models, _, err := w.catalog(context.Background())
	if err != nil || len(models) != 2 {
		t.Fatal(models, err)
	}
	if models[0].Class != "image-40gb" || len(models[0].Miners) != 1 || !strings.Contains(models[0].Reason, "adapter") || models[1].Class != "text-16gb" || models[1].Reason != "no serving miner" {
		t.Fatalf("incorrect live registry: %+v", models)
	}
	if sent, err := w.step(context.Background()); sent || err != nil || g.calls.Load() != 0 {
		t.Fatal("image dry run spent", sent, err)
	}
}

func TestPrivateStoreFailureStopsBeforeDispatch(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", goodAnswer, 200)
	w.put = func(context.Context, *workloadobs.Job) error { return fmt.Errorf("private store offline") }
	if sent, err := w.step(context.Background()); sent || err == nil || g.calls.Load() != 0 {
		t.Fatal("paid while the private store was unavailable", sent, err)
	}
}

// recoveredAnswer is what the private journal replays after a crash.
const recoveredAnswer = "Tides follow the moon. They rise and fall twice a day."

func TestRecoveredReceiptDoesNotPayAgain(t *testing.T) { recoverAfterCrash(t, false) }

// A job written before the free requests, still waiting for its reply when the update lands, is recovered as it was.
func TestOldJobInFlightIsRecoveredAfterTheUpdate(t *testing.T) { recoverAfterCrash(t, true) }

const (
	oldQuestion = "What is 17 plus 25? Answer with the number only."
	oldArchived = `{"time":"2026-11-30T23:59:59Z","id":"sum-17-25","model":"m","answer":"42","expect":"42","match":true,"job_id":"j-old","miner_id":"m1"}` + "\n" +
		`{"time":"2026-11-30T23:59:59Z","id":"case","model":"m","answer":"abc","expect":"AbC","match":false,"job_id":"j-old2","miner_id":"m2"}` + "\n"
)

// retire rewrites a checkpoint into what the previous release left: a retired question with its expected answer, and
// silent questions that name retired IDs.
func retire(t *testing.T, path string) {
	t.Helper()
	s, err := loadState(path)
	if err != nil || s.Active == nil {
		t.Fatal("no job to retire", err)
	}
	s.Active.ID, s.Active.Family, s.Active.Prompt, s.Active.Expect = "sum-17-25", "short", oldQuestion, "42"
	s.SilentQuestions = silentQuestions{"m": {"sum-17-25": {"a", "b"}, "queue-drain": {"a"}}}
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
}

func recoverAfterCrash(t *testing.T, old bool) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	var reserved []byte
	handler := g.srv.handler
	g.srv.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/workload/chat/completions" {
			var err error
			reserved, err = os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
		}
		handler.ServeHTTP(rw, r)
	})
	question := dispatchQuestion(t, w, g, 1, 3)
	// Reproduce a crash after dispatch and before either local copy of the reply.
	if err := os.WriteFile(path, reserved, 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	previousDay := filepath.Join(dir, "answers-2026-11-30.jsonl")
	if old {
		retire(t, path)
		question = oldQuestion
		if err := os.WriteFile(previousDay, []byte(oldArchived), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := loadState(path)
	if err != nil || !s.AwaitingReply || s.Pending == "" || s.Pending != g.jobID.Load() {
		t.Fatal("missing pre-dispatch reservation", s, err)
	}
	id := s.Pending
	restored := restartDriver(w)
	restored.now = func() time.Time { return w.now().Add(time.Hour) }
	restored.prompts = []prompt{{ID: "changed", Prompt: "New corpus"}}
	network := w.http.Transport
	restored.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/internal/workload/reconcile" {
			return network.RoundTrip(r)
		}
		if r.Header.Get("X-Dendra-Job") != id || r.Header.Get("X-Dendra-Journal") != s.Journal {
			t.Fatal("reconciled a different dispatch")
		}
		out := httptest.NewRecorder()
		fmt.Fprintf(out, `{"model":"m","dendra":{"job_id":%q,"tokens_per_second":12.5,"cost_udndr":1234},"workload":{"job_id":%q,"settlement_retries":1},"choices":[{"message":{"content":%q}}]}`, id, id, recoveredAnswer)
		return out.Result(), nil
	})}
	if sent, err := restored.step(context.Background()); sent || err != nil || g.calls.Load() != 1 {
		t.Fatal("restart repeated a paid request", sent, err)
	}
	s, _ = loadState(path)
	if s.Active == nil || s.Active.Prompt != question {
		t.Fatal("recovery changed the recorded question")
	}
	if s.Pending != id || s.Active.Match == nil || !*s.Active.Match || *s.Active.TokensPerSecond != 12.5 || *s.Active.Retries != 1 || s.Active.RecoveryReads != 1 {
		t.Fatalf("lost recovered measures: %+v", s.Active)
	}
	raw, err := os.ReadFile(archive)
	var line answerLine
	if err != nil || json.Unmarshal(raw, &line) != nil || line.JobID != id || line.Occurrence != id || line.Answer != recoveredAnswer || line.CostUdnr == nil || *line.CostUdnr != 1234 {
		t.Fatal("the private journal reply was not archived in full", line, err)
	}
	if old {
		if line.ID != "sum-17-25" || line.Expect != "42" || !line.Match {
			t.Fatalf("the old job lost its identity in the archive: %+v", line)
		}
		if kept, err := os.ReadFile(previousDay); err != nil || string(kept) != oldArchived {
			t.Fatalf("the old archive changed: %q, %v", kept, err)
		}
	}
	if s.AwaitingReply || s.Unarchived != nil || s.Active.Cost != nil || s.Spent != 0 {
		t.Fatal("the archived reply changed the budget or remains pending", s)
	}
}

func TestSeedReplayReachesEveryForm(t *testing.T) {
	ps := requestForms
	seen := map[string]bool{}
	for seed := int64(0); seed < 1024; seed++ {
		p := drawPrompt(ps, seed)
		if p != drawPrompt(ps, seed) {
			t.Fatal("seed did not replay")
		}
		seen[p.ID] = true
	}
	if len(seen) != len(ps) {
		t.Fatal("prompt selection does not reach the full corpus")
	}
}

func TestAReplyHoldsAnAnswerWhenItIsNotBlank(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	for _, tc := range []struct {
		answer string
		want   bool
	}{
		{"Bridges carry people over water. They are strong.", true},
		{"42", true},
		{"", false},
		{" \n\t ", false},
	} {
		j := workloadobs.Job{JobID: "fixed", Model: "m", Family: requestFamily}
		out := httptest.NewRecorder()
		fmt.Fprintf(out, `{"model":"m","workload":{"job_id":"fixed"},"dendra":{"job_id":"fixed"},"choices":[{"message":{"content":%q}}]}`, tc.answer)
		w.decodeReply(&j, out.Result())
		if j.Match == nil || *j.Match != tc.want || j.Answer == nil || *j.Answer != tc.answer {
			t.Fatalf("answer %q: match %v, want %v", tc.answer, j.Match, tc.want)
		}
	}
}

func TestSettlementCannotReleaseAnUnfinishedGateway(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	w.step(context.Background())
	s, _ := loadState(filepath.Join(dir, "state.json"))
	s.Active.GatewayReceipt = false
	original := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/workload/reconcile" {
			out := httptest.NewRecorder()
			out.WriteHeader(202)
			return out.Result(), nil
		}
		return original.RoundTrip(r)
	})
	h := history{settled: true}
	if err := w.reconcile(context.Background(), &s, h); err != nil {
		t.Fatal(err)
	}
	if err := s.observe(s.Day, h); err != nil {
		t.Fatal(err)
	}
	if s.Pending == "" || s.Active == nil {
		t.Fatal("released while the gateway could still sign")
	}
}

func TestPublicJobIDDoesNotEncodeThePrivateSeed(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	if _, err := w.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ := loadState(filepath.Join(dir, "state.json"))
	prefix, err := strconv.ParseUint(s.Pending[1:17], 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	if int64(prefix) == s.Active.Seed {
		t.Fatal("the public job ID disclosed the private question seed")
	}
}

func TestPrivatePostgresJobAndLateVerdict(t *testing.T) {
	dsn := os.Getenv("DENDRA_TELEMETRY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile("../../dendra-telemetry/migrations/001.sql")
	if err != nil {
		t.Fatal(err)
	}
	// Use the same migration lock as a collector starting in parallel with the driver.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("SELECT pg_advisory_xact_lock(8170231)"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	scope := telemetry.Scope{Network: "private-driver-test", Genesis: strings.Repeat("c", 64)}
	w, _, dir := stepSetup(t, "10000", measuredAnswer, 200)
	ctx := context.Background()
	w.put = func(ctx context.Context, j *workloadobs.Job) error { return workloadobs.Save(ctx, db, scope, j) }
	if sent, err := w.step(ctx); !sent || err != nil {
		t.Fatal(sent, err)
	}
	st, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var seed int64
	var absent bool
	if err = db.QueryRow("select (body->>'seed')::bigint,not body ? 'cost_udndr' from telemetry_workload_jobs where network=$1 and job_id=$2", scope.Network, st.Pending).Scan(&seed, &absent); err != nil || seed != st.Active.Seed || !absent {
		t.Fatal("private job was not committed", err)
	}
	var measured bool
	if err = db.QueryRow(`select sent_at is not null and body->>'first_token_at' is not null and body->>'finished_at' is not null and (body->>'input_tokens')::int=17 and (body->>'output_tokens')::int=2 and (body->>'tokens_per_second')::numeric=7.5 and body->>'miner_id'='dendra1miner' from telemetry_workload_jobs where network=$1 and job_id=$2`, scope.Network, st.Pending).Scan(&measured); err != nil || !measured {
		t.Fatal("missing stored primary measurements", err)
	}
	proof := revealmark.MerkleRoot([]string{st.Pending})
	w.cfg.relay = "http://relay"
	network := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(out, `{"block":{"header":{"height":"50","chain_id":%q}}}`, scope.Network)
		case strings.HasSuffix(r.URL.Path, "/txs"):
			fmt.Fprintf(out, `{"total":"2","tx_responses":[
				{"code":0,"height":"48","timestamp":"2026-12-01T12:00:58Z","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateCommit","job_id":"e3__reveals__dendra1miner","prompt_commit":%q}]}}},
				{"code":0,"height":"49","timestamp":"2026-12-01T12:01:00Z","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgRevealVerdict","job_id":%q}]}}}]}`, proof, st.Pending)
		case strings.HasSuffix(r.URL.Path, "/reveal/markerlist__e3__dendra1miner"):
			fmt.Fprintf(out, `{"epoch":3,"miner":"dendra1miner","root":%q,"jobs":[%q]}`, proof, st.Pending)
		default:
			return network.RoundTrip(r)
		}
		return out.Result(), nil
	})
	cursor := filepath.Join(dir, "cursor.json")
	for i := 0; i < 2; i++ {
		if err = w.followRange(ctx, db, scope, cursor, 40); err != nil {
			t.Fatal(err)
		}
	}
	var height int
	if err = db.QueryRow("select (observed_stages->'verdict'->>'height')::int from telemetry_workload_jobs where network=$1 and job_id=$2", scope.Network, st.Pending).Scan(&height); err != nil || height != 49 {
		t.Fatal("late verdict not in telemetry", height, err)
	}
	var evidence string
	if err = db.QueryRow("select observed_stages->'reveal'->>'evidence' from telemetry_workload_jobs where network=$1 and job_id=$2", scope.Network, st.Pending).Scan(&evidence); err != nil || evidence != "epoch_marker" {
		t.Fatal("late proof of reveal not in telemetry", evidence, err)
	}
}

func TestExpiredOpeningWaitsForFinalizedBlock(t *testing.T) {
	for name, broadcast := range map[string]string{"unknown": `"unidentified_broadcast":true`, "known_hash": `"debit_hashes":["` + strings.Repeat("B", 64) + `"]`} {
		t.Run(name, func(t *testing.T) {
			w, g, dir := stepSetup(t, "10000", `{"error":{"code":"no_result"},"workload":{"opening_unknown":true,`+broadcast+`,"open_until_height":41,"message":"receipt timed out"}}`, 502)
			network := w.http.Transport
			head := 41
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
					out := httptest.NewRecorder()
					fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, head)
					return out.Result(), nil
				}
				return network.RoundTrip(r)
			})
			ctx := context.Background()
			if sent, err := w.step(ctx); !sent || err != nil {
				t.Fatal(sent, err)
			}
			if sent, err := w.step(ctx); sent || err != nil || g.calls.Load() != 1 {
				t.Fatal("released an opening at its last valid height", sent, err)
			}
			checkpoint, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || checkpoint.Pending != g.jobID.Load() || checkpoint.Reservation != w.cfg.jobMax {
				t.Fatalf("lost the reserve at the last valid opening height: pending=%q reserve=%d error=%v", checkpoint.Pending, checkpoint.Reservation, err)
			}
			head++
			if sent, err := w.step(ctx); sent || err != nil || g.calls.Load() != 1 {
				t.Fatal("retried the expired opening during its cooldown", sent, err)
			}
			checkpoint, err = loadState(filepath.Join(dir, "state.json"))
			if err != nil || checkpoint.Pending != "" || checkpoint.Reservation != 0 {
				t.Fatal("expired opening still holds a reservation", checkpoint.Pending, err)
			}
			at := w.now().Add(refusalCooldown)
			w.now = func() time.Time { return at }
			if sent, err := w.step(ctx); !sent || err != nil || g.calls.Load() != 2 {
				t.Fatal("could not retry after the cooldown", sent, err)
			}
		})
	}
}

func TestInterruptedSettlementExpiresWithIndexedDebit(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	if _, err := w.step(ctx); err != nil {
		t.Fatal(err)
	}
	s, _ := loadState(filepath.Join(dir, "state.json"))
	id := s.Pending
	out := httptest.NewRecorder()
	out.WriteHeader(410)
	fmt.Fprintf(out, `{"workload":{"job_id":%q,"open_until_height":40,"debit_until_height":43,"interrupted":true,"message":"signer interrupted"}}`, id)
	w.decodeReply(s.Active, out.Result())
	var r receipt
	raw := fmt.Sprintf(`{"height":"40","timestamp":"2026-12-01T12:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"102udndr"}]}],"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"100"}]}}}`, s.Address, s.Address, id)
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	h := history{head: 43, cost: 102, receipts: []receipt{r}}
	job := s.Active
	if err := w.reconcile(ctx, &s, h); err != nil || s.Pending == "" || job.Cost != nil {
		t.Fatal("released while an interrupted settlement could still pay", err)
	}
	h.head++
	if err := w.reconcile(ctx, &s, h); err != nil || s.Pending == "" {
		t.Fatal("unrefunded job no longer occupies a worker", err)
	}
	h.indexed.Openings = map[string]workloadbudget.Opening{id: {Fee: 100, Hash: "verified"}}
	s.Refunds = workloadbudget.Refunds{"verified": 44}
	if err := w.reconcile(ctx, &s, h); err != nil || s.Pending != "" || job.Cost == nil || *job.Cost != 2 || job.Stages["settle"].Height != 0 {
		t.Fatal("interrupted settlement did not release its known debit", err)
	}
}

func restartDriver(w *workload) *workload {
	return &workload{cfg: w.cfg, prompts: w.prompts, http: w.http, now: w.now, logf: w.logf, put: w.put}
}

// Silent questions recorded under retired IDs name no form of the new corpus: they set nothing aside, and the worker
// goes on sending free requests.
func TestRetiredSilentQuestionsSetNothingAside(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	writeSilentQuestions(t, path, silentQuestions{"m": {"sum-17-25": {"a", "b"}, "latency-tail": {"a", "b"}}})
	question, _, _ := strings.Cut(dispatchQuestion(t, w, g, 1, 3), questionMark)
	if why := requestProblem(question); why != "" {
		t.Fatalf("%q after the update: %s", question, why)
	}
}
