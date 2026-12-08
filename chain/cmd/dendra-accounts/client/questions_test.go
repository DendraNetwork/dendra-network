package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func dispatchQuestion(t *testing.T, w *workload, g *gateway, seed uint64, job byte) string {
	t.Helper()
	entropy := bytes.Repeat([]byte{job}, 56)
	binary.BigEndian.PutUint64(entropy, seed)
	reader := rand.Reader
	rand.Reader = bytes.NewReader(entropy)
	defer func() { rand.Reader = reader }()
	if sent, err := w.step(t.Context()); !sent || err != nil {
		t.Fatalf("sent=%v, error=%v", sent, err)
	}
	return sentQuestion(g)
}

func sentQuestion(g *gateway) string {
	return g.body.Load().(map[string]any)["messages"].([]any)[0].(map[string]any)["content"].(string)
}

func setTestQuestionSecret(t *testing.T, path string, key byte) {
	t.Helper()
	fields := silentCheckpoint(t, path)
	fields["question_secret"], _ = json.Marshal(bytes.Repeat([]byte{key}, 32))
	if err := writeJSON(path, fields); err != nil {
		t.Fatal(err)
	}
}

func useVariedFixtures(w *workload) {
	var selected []prompt
	for _, p := range w.prompts {
		if p.ID == "sum-17-25" || p.ID == "queue-drain" {
			selected = append(selected, p)
		}
	}
	w.prompts = selected
}

func TestQuestionsDependOnPrivateSecretAndJob(t *testing.T) {
	question := func(key, job byte) string {
		w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
		useVariedFixtures(w)
		setTestQuestionSecret(t, filepath.Join(dir, "state.json"), key)
		return dispatchQuestion(t, w, g, 0, job)
	}
	first := question(1, 3)
	if first == question(2, 3) {
		t.Fatal("different generator secrets sent the same question")
	}
	if first == question(1, 4) {
		t.Fatal("two private jobs sent the same question")
	}
}

func TestQuestionSecretOldStateAndRestart(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	useVariedFixtures(w)
	path := filepath.Join(dir, "state.json")
	old := silentCheckpoint(t, path)
	if _, exists := old["question_secret"]; exists {
		t.Fatal("fixture already has a secret")
	}
	handler := g.srv.handler
	var key []byte
	put := w.put
	w.put = func(ctx context.Context, job *workloadobs.Job) error {
		var saved []byte
		if err := json.Unmarshal(silentCheckpoint(t, path)["question_secret"], &saved); err != nil || len(saved) != 32 {
			t.Fatal("an observation used the secret before it was saved")
		}
		return put(ctx, job)
	}
	g.srv.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/workload/chat/completions" {
			var saved []byte
			raw, err := os.ReadFile(path)
			var fields map[string]json.RawMessage
			if err != nil || json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["question_secret"], &saved) != nil || len(saved) != 32 {
				t.Error("the old checkpoint gained no private secret before dispatch")
			} else if key == nil && !bytes.Equal(saved, bytes.Repeat([]byte{3}, 32)) {
				t.Error("the migrated key did not come from crypto/rand")
			} else if key != nil && !bytes.Equal(key, saved) {
				t.Error("restart replaced the question secret")
			}
			key = saved
		}
		handler.ServeHTTP(rw, r)
	})
	dispatchQuestion(t, w, g, 0, 3)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("checkpoint is not private")
	}
	fields := silentCheckpoint(t, path)
	old["question_secret"] = fields["question_secret"]
	// Give the restarted worker room for one more job.
	if err := writeJSON(path, old); err != nil {
		t.Fatal(err)
	}
	dispatchQuestion(t, restartDriver(w), g, 0, 4)
	for _, name := range []string{"status.json", "fixture-observation.json"} {
		if _, present := silentCheckpoint(t, filepath.Join(dir, name))["question_secret"]; present {
			t.Fatalf("secret was written to %s", name)
		}
	}
}

func TestSharedQuestionsRotateByWindow(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	question := func(at time.Time, seed uint64, job byte) string {
		w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
		useVariedFixtures(w)
		w.prompts = w.prompts[1:]
		w.now = func() time.Time { return at }
		setTestQuestionSecret(t, filepath.Join(dir, "state.json"), 1)
		return dispatchQuestion(t, w, g, seed, job)
	}
	first := question(start, 1, 3)
	if next := question(start.Add(30*time.Minute), 3, 4); first != next {
		t.Fatalf("one class had two shared questions in the same window: %q and %q", first, next)
	}
	if first == question(start.Add(time.Hour), 1, 3) {
		t.Fatal("shared question was reused in the next window")
	}
}

func TestVariedQuestionsKeepTheOriginalQuote(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	useVariedFixtures(w)
	w.prompts = w.prompts[1:]
	w.cfg.fee, w.cfg.jobMax = 1000, 1000
	path := filepath.Join(dir, "state.json")
	setTestQuestionSecret(t, path, 1)
	base := w.http.Transport
	var header string
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/current_models") {
			out := httptest.NewRecorder()
			out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
			fmt.Fprint(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"m","kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","min_job_fee_udndr":"1","price_in_per_mtok_udndr":"1000000","price_out_per_mtok_udndr":"1"}}]}`)
			return out.Result(), nil
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			header = r.Header.Get("X-Dendra-Fee")
		}
		return base.RoundTrip(r)
	})
	question := dispatchQuestion(t, w, g, 0, 3)
	p := w.prompts[0].Prompt
	if len(question) >= len(p) {
		t.Fatal("fixture did not shorten the question")
	}
	fee, ok := workloadbudget.QuestionFee(workloadbudget.PromptTokens("User: "+p+"\nAssistant:"), 256, 1, 1000000, 1)
	if !ok || header != fmt.Sprint(fee) {
		t.Fatalf("quoted fee %s, want the original quote %d", header, fee)
	}
}

func TestReplaySendsRecordedQuestion(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	useVariedFixtures(w)
	path := filepath.Join(dir, "state.json")
	setTestQuestionSecret(t, path, 1)
	first := dispatchQuestion(t, w, g, 0, 3)
	s, err := loadState(path)
	if err != nil || s.Active == nil || s.Active.Prompt != first {
		t.Fatal("the exact sent question was lost from the checkpoint")
	}
	restarted := restartDriver(w)
	restarted.now = func() time.Time { return w.now().Add(24 * time.Hour) }
	restarted.prompts = []prompt{{ID: "changed", Family: "short", Prompt: "New corpus", Expect: "new"}}
	_ = (textAdapter{}).send(t.Context(), restarted, s.Active)
	if g.calls.Load() != 2 || sentQuestion(g) != first {
		t.Fatal("replay did not use the checkpoint question")
	}
	var j workloadobs.Job
	if err := json.Unmarshal(silentCheckpoint(t, filepath.Join(dir, "fixture-observation.json"))["question"], &j.Prompt); err != nil || j.Prompt != first {
		t.Fatal("the observation did not retain the rendered question")
	}
}
