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

func TestPromptFamilies(t *testing.T) {
	rows, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	families := map[string]bool{}
	foundLatency := false
	for _, p := range rows {
		families[p.Family] = true
		if p.ID == "latency-tail" && p.Expect == "90" {
			foundLatency = true
		}
	}
	if !foundLatency {
		t.Error("the network measurement question set was not loaded")
	}
	for _, name := range []string{"short", "long", "reasoning", "code", "language", "strict"} {
		if !families[name] {
			t.Errorf("missing %s family", name)
		}
	}
}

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

// A class whose every opening is refused (its fee above the gas reserve, no miner staked enough) never earns a turn:
// its refusals must still count as attempts, or it stays a new class that wins every draw and starves the others.
func TestRefusedOpeningsRotateToOtherClasses(t *testing.T) {
	models := []candidate{
		{ID: "stuck", Class: "text-24gb", Kind: "text", Fee: 2, Miners: []string{"1", "2", "3", "4"}},
		{ID: "small", Class: "text-12gb", Kind: "text", Fee: 2, Miners: []string{"5", "6", "7", "8"}},
		{ID: "large", Class: "text-32gb", Kind: "text", Fee: 2, Miners: []string{"9", "10", "11", "12"}},
	}
	s := state{Day: "2026-12-03", Use: map[string]usage{}}
	picked := map[string]int{}
	for i := 0; i < 30; i++ {
		m, _ := choose(models, s.Use, 1000, 0, s.Day)
		if m == nil {
			t.Fatalf("no class chosen at draw %d: %v", i, picked)
		}
		picked[m.ID]++
		// The admission holds the fee and the quota, as step does before dispatch.
		u := s.Use[m.ID]
		u.Reserved += m.Fee
		s.Use[m.ID] = u
		s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: m.ID, JobID: fmt.Sprintf("w%d", i)}
		s.Pending, s.QuotaHeld, s.Reservation = s.Active.JobID, true, m.Fee
		if m.ID == "stuck" {
			s.finishSlot(0, true)
		} else {
			s.countQuestion()
			s.finishSlot(m.Fee, false)
		}
	}
	if picked["small"] == 0 || picked["large"] == 0 || picked["stuck"] > 12 {
		t.Fatalf("a class refused at every opening starved the others: %v", picked)
	}
	if s.Use["stuck"].Turns != 0 || s.Questions != picked["small"]+picked["large"] {
		t.Fatalf("a refused opening was counted as a question: %+v questions=%d", s.Use["stuck"], s.Questions)
	}
}

func TestAllocationAndImageDryRun(t *testing.T) {
	models := []candidate{
		{ID: "a", Class: "text-8gb", Kind: "text", Fee: 2, Miners: []string{"1", "2", "3", "4", "5"}},
		{ID: "b", Class: "text-8gb", Kind: "text", Fee: 2, Miners: []string{"1", "2"}},
		{ID: "c", Class: "text-12gb", Kind: "text", Fee: 2, Miners: []string{"3"}},
		{ID: "new", Class: "text-16gb", Kind: "text", Fee: 2, Miners: []string{"5"}},
		{ID: "picture", Class: "image-8gb", Kind: "image", Fee: 1, Miners: []string{"1"}, Reason: "no gateway adapter for this work kind"},
	}
	used := map[string]usage{}
	for i := 0; i < 60; i++ {
		m, shares := choose(models, used, 60, 0, "2026-12-01")
		if shares["text-8gb"].Weight != 4 || shares["text-12gb"].Limit != 11 || shares["image-8gb"] != nil {
			t.Fatalf("unbounded allocation: %+v", shares)
		}
		if m == nil {
			break
		}
		if m.Kind != "text" {
			t.Fatal("image reached a payment adapter")
		}
		u := used[m.ID]
		u.Turns++
		u.Reserved += m.Fee
		used[m.ID] = u
		if i == 2 && (used["c"].Turns != 1 || used["new"].Turns != 1) {
			t.Fatalf("daily minimum missed: %v", used)
		}
	}
	if used["a"].Turns == 0 || used["b"].Turns == 0 || used["c"].Reserved > 11 {
		t.Fatalf("model rotation or bound: %v", used)
	}
	_, small := choose(models, nil, 3, 0, "2026-12-01")
	var sum int64
	for _, a := range small {
		sum += a.Limit
	}
	if sum > 3 {
		t.Fatal("overallocated a small budget", sum)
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
	if sent, err := restored.step(context.Background()); err != nil || sent || g.calls.Load() != 2 {
		t.Fatal("certified refusal blocked the next attempt", sent, err)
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

func TestRecoveredReceiptDoesNotPayAgain(t *testing.T) {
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
	if sent, err := w.step(context.Background()); !sent || err != nil {
		t.Fatal(sent, err)
	}
	// Reproduce a crash after dispatch and before either local copy of the reply.
	if err := os.WriteFile(path, reserved, 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil || !s.AwaitingReply || s.Pending == "" || s.Pending != g.jobID.Load() {
		t.Fatal("missing pre-dispatch reservation", s, err)
	}
	id := s.Pending
	restored := restartDriver(w)
	network := w.http.Transport
	restored.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/internal/workload/reconcile" {
			return network.RoundTrip(r)
		}
		if r.Header.Get("X-Dendra-Job") != id || r.Header.Get("X-Dendra-Journal") != s.Journal {
			t.Fatal("reconciled a different dispatch")
		}
		out := httptest.NewRecorder()
		fmt.Fprintf(out, `{"model":"m","dendra":{"job_id":%q,"tokens_per_second":12.5,"cost_udndr":1234},"workload":{"job_id":%q,"settlement_retries":1},"choices":[{"message":{"content":%q}}]}`, id, id, s.Active.Expect)
		return out.Result(), nil
	})}
	if sent, err := restored.step(context.Background()); sent || err != nil || g.calls.Load() != 1 {
		t.Fatal("restart repeated a paid request", sent, err)
	}
	s, _ = loadState(path)
	if s.Pending != id || s.Active.Match == nil || !*s.Active.Match || *s.Active.TokensPerSecond != 12.5 || *s.Active.Retries != 1 || s.Active.RecoveryReads != 1 {
		t.Fatalf("lost recovered measures: %+v", s.Active)
	}
	raw, err := os.ReadFile(archive)
	var line answerLine
	if err != nil || json.Unmarshal(raw, &line) != nil || line.JobID != id || line.Occurrence != id || line.Answer != s.Active.Expect || line.CostUdnr == nil || *line.CostUdnr != 1234 {
		t.Fatal("the private journal reply was not archived in full", line, err)
	}
	if s.AwaitingReply || s.Unarchived != nil || s.Active.Cost != nil || s.Spent != 0 {
		t.Fatal("the archived reply changed the budget or remains pending", s)
	}
}

func TestStrictOutputAndSeedReplay(t *testing.T) {
	ps, _ := loadPrompts()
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
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	for _, answer := range []string{"AbC", "abc", "Answer: AbC", "AbC\n"} {
		j := workloadobs.Job{JobID: "fixed", Model: "m", Family: "strict", Expect: "AbC"}
		out := httptest.NewRecorder()
		fmt.Fprintf(out, `{"model":"m","workload":{"job_id":"fixed"},"dendra":{"job_id":"fixed"},"choices":[{"message":{"content":%q}}]}`, answer)
		w.decodeReply(&j, out.Result())
		if j.Match == nil || *j.Match != (answer == "AbC") {
			t.Fatalf("strict checker accepted an altered answer %q", answer)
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
			w, g, _ := stepSetup(t, "10000", `{"error":{"code":"no_result"},"workload":{"opening_unknown":true,`+broadcast+`,"open_until_height":41,"message":"receipt timed out"}}`, 502)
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
			head++
			if sent, err := w.step(ctx); !sent || err != nil || g.calls.Load() != 2 {
				t.Fatal("expired opening did not release its unused reserve", sent, err)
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
