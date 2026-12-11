package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

type silentQuestions map[string]map[string][]string

func silentCheckpoint(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func writeSilentQuestions(t *testing.T, path string, questions silentQuestions) {
	t.Helper()
	fields := silentCheckpoint(t, path)
	raw, err := json.Marshal(questions)
	if err != nil {
		t.Fatal(err)
	}
	fields["silent_questions"] = raw
	if err := writeJSON(path, fields); err != nil {
		t.Fatal(err)
	}
}

func readSilentMiners(t *testing.T, path string) []string {
	t.Helper()
	var questions silentQuestions
	if raw := silentCheckpoint(t, path)["silent_questions"]; raw != nil {
		if err := json.Unmarshal(raw, &questions); err != nil {
			t.Fatal(err)
		}
	}
	return questions["m"]["q"]
}

func TestSilentQuestionDrawAndFee(t *testing.T) {
	q := prompt{ID: "q", Prompt: "Short request about {subject}."}
	p := prompt{ID: "p", Prompt: "A longer request for {audience} about {subject}, with a different token count."}
	ps := []prompt{q, p}
	for _, tc := range []struct {
		name, model string
		questions   silentQuestions
		newDay      bool
		want        prompt
	}{
		{"two miners", "m", silentQuestions{"m": {"q": {"one", "two"}}}, false, p},
		{"other model", "other", silentQuestions{"m": {"q": {"one", "two"}}}, false, q},
		{"one miner", "m", silentQuestions{"m": {"q": {"one"}}}, false, q},
		{"new day", "m", silentQuestions{"m": {"q": {"one", "two"}}}, true, q},
		{"new day, two questions", "m", silentQuestions{"m": {"q": {"one", "two"}, "p": {"one", "two"}}}, true, q},
		{"all silent", "m", silentQuestions{"m": {"q": {"one", "two"}, "p": {"one", "two"}}}, false, q},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seeds := []int64{0}
			if tc.name == "two miners" {
				seeds = []int64{0, 1, 2, 3, 4, 5, 6, 7}
			}
			for _, seed := range seeds {
				t.Run(fmt.Sprint(seed), func(t *testing.T) {
					w, g, dir := stepSetup(t, "10000", strings.Replace(goodAnswer, `"model":"m"`, `"model":"`+tc.model+`"`, 1), 200)
					w.prompts = ps
					path := filepath.Join(dir, "state.json")
					if tc.model == "other" {
						s, err := loadState(path)
						if err != nil {
							t.Fatal(err)
						}
						s.coolModel("m", w.now())
						if err := saveState(path, s); err != nil {
							t.Fatal(err)
						}
					}
					writeSilentQuestions(t, path, tc.questions)
					setTestQuestionSecret(t, path, 1)
					if tc.newDay {
						next := w.now().Add(24 * time.Hour)
						w.now = func() time.Time { return next }
					}
					base := w.http.Transport
					var fee string
					w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
						out := httptest.NewRecorder()
						out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
						switch {
						case strings.HasSuffix(r.URL.Path, "/current_models"):
							model := `{"model":{"id":%q,"kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","min_job_fee_udndr":"1","price_in_per_mtok_udndr":"1000000","price_out_per_mtok_udndr":"1"}}`
							fmt.Fprintf(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[`+model+`,`+model+`]}`, "m", "other")
						case strings.HasSuffix(r.URL.Path, "/miner"):
							fmt.Fprint(out, `{"miner":[{"miner_id":"dendra1miner","served":[{"model_id":"m","since_height":"1"},{"model_id":"other","since_height":"1"},{"model_id":"vec","since_height":"1"}]}],"pagination":{}}`)
						case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
							fmt.Fprintf(out, `{"block":{"header":{"height":"41","time":%q}}}`, w.now().Format(time.RFC3339))
						default:
							if strings.HasSuffix(r.URL.Path, "/chat/completions") {
								fee = r.Header.Get("X-Dendra-Fee")
							}
							return base.RoundTrip(r)
						}
						return out.Result(), nil
					})
					var entropy [24]byte
					binary.BigEndian.PutUint64(entropy[:], uint64(seed))
					reader := rand.Reader
					rand.Reader = bytes.NewReader(entropy[:])
					t.Cleanup(func() { rand.Reader = reader })
					if sent, err := w.stepLocked(t.Context(), 0); !sent || err != nil {
						t.Fatalf("sent=%v, error=%v", sent, err)
					}
					body := g.body.Load().(map[string]any)
					if body["model"] != tc.model {
						t.Fatalf("sent to %v, want %s", body["model"], tc.model)
					}
					messages := body["messages"].([]any)
					got := messages[0].(map[string]any)["content"].(string)
					if stem, _, _ := strings.Cut(tc.want.Prompt, "{"); !strings.HasPrefix(got, stem) {
						t.Errorf("sent %q to %s, want a request starting %q", got, tc.model, stem)
					}
					wantFee, _ := workloadbudget.QuestionFee(workloadbudget.PromptTokens("User: "+got+"\nAssistant:"), 256, 1, 1000000, 1)
					if fee != fmt.Sprint(wantFee) {
						t.Errorf("sent fee %s, want %d", fee, wantFee)
					}
					if tc.name == "new day, two questions" {
						var left silentQuestions
						if err := json.Unmarshal(silentCheckpoint(t, path)["silent_questions"], &left); err != nil || !slices.Equal(left["m"]["p"], []string{"one"}) {
							t.Errorf("the other question has miners %v (%v), want [one]", left["m"]["p"], err)
						}
					}
					if tc.name == "all silent" || tc.newDay {
						if got := readSilentMiners(t, path); len(got) != 0 {
							t.Errorf("question still has silent miners: %v", got)
						}
					}
				})
			}
		})
	}
}

func TestSilentQuestionReconcile(t *testing.T) {
	for _, tc := range []struct {
		name, miner      string
		prior, want      []string
		refunded, answer bool
	}{
		{"first miner detaches", "one", nil, []string{"one"}, false, false},
		{"second miner detaches", "two", []string{"one"}, []string{"one", "two"}, false, false},
		{"terminal refund", "two", []string{"one"}, []string{"one", "two"}, true, false},
		{"miner read at detachment", "", []string{"one"}, []string{"one", "miner"}, false, false},
		{"unknown miner", "", []string{"one"}, []string{"one"}, true, false},
		{"recovered answer", "two", []string{"one", "two"}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.w.cfg.concurrency = 0
			f.height, f.refunded = 160, tc.refunded
			f.edit(t, func(j *workloadobs.Job) { j.ID, j.MinerID = "q", tc.miner })
			writeSilentQuestions(t, f.path, silentQuestions{"m": {"q": tc.prior}})
			if tc.answer {
				f.height--
				base := f.w.http.Transport
				f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/reconcile") {
						out := httptest.NewRecorder()
						fmt.Fprintf(out, `{"model":"m","dendra":{"job_id":%q},"workload":{"job_id":%q},"choices":[{"message":{"content":"yes"}}]}`, f.id, f.id)
						return out.Result(), nil
					}
					return base.RoundTrip(r)
				})
			}
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := readSilentMiners(t, f.path); !slices.Equal(got, tc.want) {
				t.Fatalf("silent miners %v, want %v", got, tc.want)
			}
			if tc.name == "first miner detaches" {
				base := f.w.http.Transport
				f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/job/"+f.id) {
						out := httptest.NewRecorder()
						out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
						fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":"open+paid+optimistic"}}`, f.id, testAddress)
						return out.Result(), nil
					}
					return base.RoundTrip(r)
				})
				f.height++
				if _, err := restartDriver(f.w).step(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := readSilentMiners(t, f.path); len(got) != 0 {
					t.Fatalf("a job paid after it left its worker still counts as silent: %v", got)
				}
			}
			if tc.name == "second miner detaches" {
				writeSilentQuestions(t, f.path, nil)
				f.refunded, f.height = true, 100100
				if _, err := restartDriver(f.w).step(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := readSilentMiners(t, f.path); len(got) != 0 {
					t.Fatalf("later refund counted the detached job again: %v", got)
				}
			}
		})
	}
}

func TestSilentQuestionRepeatedMiner(t *testing.T) {
	var miners []string
	for i := 1; i <= 3; i++ {
		f := setupUnservedWorker(t)
		f.w.cfg.concurrency = 0
		f.height = 160
		f.edit(t, func(j *workloadobs.Job) { j.ID, j.MinerID = "q", "one" })
		writeSilentQuestions(t, f.path, silentQuestions{"m": {"q": miners}})
		if _, err := restartDriver(f.w).step(t.Context()); err != nil {
			t.Fatal(err)
		}
		miners = readSilentMiners(t, f.path)
		if !slices.Equal(miners, []string{"one"}) {
			t.Fatalf("after job %d, silent miners %v, want [one]", i, miners)
		}
	}
}
