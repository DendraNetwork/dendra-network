package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// judgeTestHTTP serves one fixture on a loopback port of its own and leaves the process's HTTP transport alone: a
// bench often runs an engine, a relay and a node side by side.
func judgeTestHTTP(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func chatModelCannotEmbed(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotImplemented)
	fmt.Fprint(w, "{\"error\":\"This server does not support embeddings. Start it with `--embeddings`\"}")
}

func judgeContextError(w http.ResponseWriter, n any, window int, kind string) {
	detail, _ := json.Marshal(object{"error": object{"code": 400, "type": kind, "n_prompt_tokens": n,
		"n_ctx": window, "message": fmt.Sprintf("request (%v tokens) exceeds the available context size (%d tokens), try increasing it", n, window)}})
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(object{"error": string(detail)})
}

func TestJudgeContextReadsTheWholeStageOrAbstains(t *testing.T) {
	const window = 4096
	answer := strings.Repeat("five ", 1023) + "answer-tail"
	question := strings.Repeat("what ", 500) + "question-tail"
	reference := strings.Repeat("known ", 500) + "reference-tail"
	for _, tc := range []struct {
		name, want  string
		registered  int
		loaded      any
		reported    any
		kind        string
		engineError string
		status      int
	}{
		{name: "fits at the boundary", registered: window, loaded: window, reported: window - 32},
		{name: "uses the reply reserve", want: "context-full", registered: window, loaded: window, reported: window - 31},
		{name: "actual window smaller", want: "context-full", registered: window, loaded: window - 1, reported: window - 32},
		{name: "registered window smaller", want: "context-full", registered: window - 1, loaded: window, reported: window - 32},
		{name: "engine default window", loaded: window, reported: window - 32},
		{name: "window equals the reply allowance", want: "context-full", registered: window, loaded: 32, reported: 1},
		{name: "window below the reply allowance", want: "context-full", registered: window, loaded: 31, reported: 1},
		{name: "prompt beyond the loaded window", want: "context-full", registered: window, loaded: window, reported: window + 1},
		{name: "no window despite registry", want: "context-unreadable", registered: window, reported: 3000},
		{name: "unreadable window", want: "context-unreadable", registered: window, loaded: "4096", reported: 3000},
		{name: "zero window", want: "context-unreadable", registered: window, loaded: 0, reported: 3000},
		{name: "no token count", want: "context-unreadable", registered: window, loaded: window},
		{name: "zero count", want: "context-unreadable", registered: window, loaded: window, reported: 0},
		{name: "fractional count", want: "context-unreadable", registered: window, loaded: window, reported: 1.5},
		{name: "overflow", want: "context-full", registered: window, loaded: window, kind: "exceed_context_size_error"},
		{name: "unrelated 400", want: "judge-error", registered: window, loaded: window, kind: "other_error"},
		{name: "type in plain error text", want: "judge-error", registered: window, loaded: window,
			status: 400, engineError: `{"error":"exceed_context_size_error"}`},
		{name: "type in a server failure", want: "judge-error", registered: window, loaded: window,
			status: 500, kind: "exceed_context_size_error"},
		{name: "out of memory", want: "judge-error", registered: window, loaded: window, engineError: "out of memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DENDRA_JUDGE_NUM_PREDICT", "32")
			t.Setenv("DENDRA_JUDGE_MAX_CHARS", "12")
			embeds, chats := 0, 0
			endpoint := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ps":
					row := object{"name": "judge:latest"}
					if tc.loaded != nil {
						row["context_length"] = tc.loaded
					}
					_ = json.NewEncoder(w).Encode(object{"models": []object{row}})
				case "/api/embed":
					embeds++
					chatModelCannotEmbed(w)
				case "/api/chat":
					chats++
					var d object
					if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
						t.Error(err)
					}
					msgs, _ := d["messages"].([]any)
					if len(msgs) != 2 || obj(msgs[0])["role"] != "system" || obj(msgs[1])["role"] != "user" {
						t.Error("the judge did not send a two-turn chat")
					} else {
						system, user := text(obj(msgs[0])["content"]), text(obj(msgs[1])["content"])
						if !strings.Contains(system, judgeSameRules) || !strings.Contains(user, answer) ||
							!strings.Contains(user, question) || !strings.Contains(user, reference) {
							t.Error("the chat did not receive the rules and entire question, reference and answer")
						}
					}
					opts := obj(d["options"])
					if r.Method != "POST" || d["model"] != "judge" || d["truncate"] != false || d["stream"] != false ||
						opts["num_predict"] != float64(32) || opts["temperature"] != float64(0) ||
						(tc.registered > 0 && opts["num_ctx"] != float64(tc.registered)) ||
						(tc.registered == 0 && opts["num_ctx"] != nil) {
						t.Errorf("unexpected chat request %v", d)
					}
					if tc.kind != "" {
						if tc.status != 0 {
							w.WriteHeader(tc.status)
						}
						judgeContextError(w, 4833, window, tc.kind)
						return
					}
					if tc.engineError != "" {
						status := tc.status
						if status == 0 {
							status = http.StatusInternalServerError
						}
						http.Error(w, tc.engineError, status)
						return
					}
					response := object{"message": object{"content": "YES"}}
					if tc.reported != nil {
						response["prompt_eval_count"] = tc.reported
					}
					_ = json.NewEncoder(w).Encode(response)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			})
			e := &judgeEngine{model: "judge", endpoint: endpoint, numCtx: tc.registered, timeout: time.Second}
			v, err := e.calls(&chain{}).compare(question, reference, answer)
			if tc.want == "" {
				if err != nil || v != judgeTrue {
					t.Errorf("got %v, %v, want a valid reading", v, err)
				}
			} else if err == nil || judgeErrorStage(err) != tc.want || v != judgeUnknown {
				t.Errorf("got %v, %v, want abstention %s", v, err, tc.want)
			}
			if tc.engineError == "out of memory" && (err == nil || !judgeOOM(err.Error())) {
				t.Errorf("got %v, want out of memory", err)
			}
			if embeds != 0 || chats != 1 {
				t.Errorf("sent %d embeds and %d chats, want one chat only", embeds, chats)
			}
		})
	}
}

// The work model's reference generation can evict the judge's model from an engine that holds one model at a time, and
// a call under another context reloads it. The window that counts is the one of the runner that answered, so a judge
// whose model was out of memory before its call still reads the reply.
func TestJudgeReadsTheWindowOfTheRunnerThatAnswered(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int // the context /api/ps reports before and after the chat, 0: not loaded
		tokens        int
		want          string
	}{
		{name: "evicted before the call", after: 4096, tokens: 3000},
		{name: "evicted, reply reserve used", after: 4096, tokens: 4065, want: "context-full"},
		{name: "evicted, loaded smaller than asked", after: 2048, tokens: 2030, want: "context-full"},
		{name: "reloaded larger", before: 2048, after: 4096, tokens: 3000},
		{name: "reloaded smaller", before: 8192, after: 2048, tokens: 2030, want: "context-full"},
		{name: "evicted after the reply", before: 8192, tokens: 3000},
		{name: "never listed", tokens: 3000, want: "context-unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DENDRA_JUDGE_NUM_PREDICT", "32")
			judgeRoom(t)
			chatted := false
			endpoint := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ps":
					window := tc.before
					if chatted {
						window = tc.after
					}
					models := []object{{"name": "work:latest", "context_length": 2048}}
					if window > 0 {
						models = []object{{"name": "judge:latest", "context_length": window}}
					}
					_ = json.NewEncoder(w).Encode(object{"models": models})
				case "/api/chat":
					chatted = true
					fmt.Fprintf(w, `{"message":{"content":"YES"},"prompt_eval_count":%d}`, tc.tokens)
				default:
					http.NotFound(w, r)
				}
			})
			e := &judgeEngine{model: "judge", endpoint: endpoint, numCtx: 4096, timeout: time.Second}
			v, err := e.chat(judgeCoherenceRules, judgeField{"TEXT", "an answer"})
			if tc.want == "" && (err != nil || v != judgeTrue) {
				t.Errorf("got %v, %v, want a valid reading", v, err)
			}
			if tc.want != "" && (err == nil || judgeErrorStage(err) != tc.want || v != judgeUnknown) {
				t.Errorf("got %v, %v, want abstention %s", v, err, tc.want)
			}
		})
	}
}

func TestTheWorkerSealsAContextAbstention(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.config = defaultJudgeConfig()
	w.config.divergenceArmed = true
	w.model = "judge"
	w.relay = judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			fmt.Fprint(w, `{"models":[{"name":"judge:latest","context_length":4096}]}`)
		case "/api/embed":
			chatModelCannotEmbed(w)
		case "/api/chat":
			judgeContextError(w, 4833, 4096, "exceed_context_size_error")
		case "/req/job1__dm1primary":
			fmt.Fprint(w, `{"max_out":1024}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	})
	w.engine = judgeEngine{model: w.model, endpoint: w.relay, timeout: time.Second}
	w.engine.reference.EmbedMode = "hash"
	answer := strings.Repeat("five ", 1023) + "answer-tail"
	pc := digest([]byte(redoSalt+"|"+redoPrompt)) + ":" + answerCommitment(redoSalt, answer)
	f.set("commit-job1__dm1primary", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q}}`, pc, featureEmbed(answer)))
	o.reveal = object{"prompt": redoPrompt, "answer": answer, "psalt": redoSalt}
	w.audits[o.id] = o.audit
	log := abstainLog(t, func() { w.judgeAudit(o) })
	if !strings.Contains(log, "stage context-full") || !o.audit.done || !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the armed judge did not seal a final context abstention\n%s\n%s", log, f.read("tx.log"))
	}
	f.set("height", 31)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
		t.Fatalf("revealed %q, want abstain", got)
	}
}

func TestJudgeRawReferenceCount(t *testing.T) {
	const window = 2048
	for _, tc := range []struct {
		name     string
		reply    any
		overflow bool
		want     int
		kind     string
	}{
		{name: "short", reply: 722, want: 722},
		{name: "oversize", reply: 4833, overflow: true, want: 4833},
		{name: "oversize count absent", overflow: true},
		{name: "oversize count fractional", reply: 4833.5, overflow: true},
		{name: "oversize count out of range", reply: json.Number("18446744073709551615"), overflow: true},
		{name: "unrelated 400 with a count", reply: 4833, overflow: true, kind: "other_error"},
		{name: "no count"},
		{name: "zero count", reply: 0},
		{name: "negative count", reply: -3},
		{name: "string count", reply: "722"},
		{name: "fractional count", reply: 1.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := "the exact answer, including its punctuation\n"
			if tc.overflow {
				answer = strings.Repeat(answer, 1024)
			}
			generates := 0
			endpoint := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/embed":
					t.Error("the reference is a generation model")
					chatModelCannotEmbed(w)
				case "/api/generate":
					generates++
					var d object
					if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
						t.Error(err)
					}
					opts := obj(d["options"])
					if r.Method != "POST" || d["model"] != "work" || d["prompt"] != answer || d["raw"] != true ||
						d["stream"] != false || d["truncate"] != false || opts["num_predict"] != float64(1) ||
						opts["num_ctx"] != float64(window) {
						t.Errorf("unexpected count request: options %v, raw %v, truncate %v, prompt matches %t",
							opts, d["raw"], d["truncate"], d["prompt"] == answer)
					}
					if tc.overflow {
						kind := tc.kind
						if kind == "" {
							kind = "exceed_context_size_error"
						}
						judgeContextError(w, tc.reply, window, kind)
						return
					}
					response := object{}
					if tc.reply != nil {
						response["prompt_eval_count"] = tc.reply
					}
					_ = json.NewEncoder(w).Encode(response)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			e := &judgeEngine{telemetry: &inferenceSamples{}, reference: engine{Model: "work", Endpoint: endpoint, NumCtx: window}}
			if n, ok, err := e.count(answer); n != tc.want || ok != (tc.want > 0) || err != nil || generates != 1 {
				t.Fatalf("count = %d, %t, %v in %d calls, want %d", n, ok, err, generates, tc.want)
			}
			for _, m := range e.telemetry.Window() {
				if m.Name == "generation_mean" && (m.Samples == 1) != (tc.want > 0 && !tc.overflow) {
					t.Errorf("generation sample: %v", m)
				}
				if m.Name == "embedding_mean" && m.Samples != 0 {
					t.Errorf("embedding sample: %v", m)
				}
			}
		})
	}
	for _, tc := range []struct{ name, kind, stage string }{
		{"reference exceeds context", "exceed_context_size_error", "context-full"},
		{"ordinary reference error", "other_error", "judge-error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				judgeContextError(w, 4833, window, tc.kind)
			})
			e := &judgeEngine{reference: engine{Model: "work", Endpoint: endpoint, NumCtx: window}}
			if _, err := e.generate("a question", nil, 0); err == nil || judgeErrorStage(err) != tc.stage {
				t.Fatalf("got %v, want stage %s", err, tc.stage)
			}
		})
	}
}

func TestJudgeRawCountAtTheAnswerCap(t *testing.T) {
	t.Setenv("OLLAMA_NUM_PREDICT_MAX", "64")
	t.Setenv("DENDRA_JUDGE_OVERCAP_MARGIN_MIN", "16")
	t.Setenv("DENDRA_JUDGE_OVERCAP_MARGIN_PCT", "25")
	const cap = 96 // harnessPosted's request
	startTokens := 1
	n, omit := 0, false
	endpoint := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embed":
			chatModelCannotEmbed(w)
		case "/api/generate":
			if omit {
				fmt.Fprint(w, `{}`)
				return
			}
			fmt.Fprintf(w, `{"prompt_eval_count":%d}`, n+startTokens)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	e := &judgeEngine{reference: engine{Model: "work", Endpoint: endpoint}}
	for _, tc := range []struct {
		name  string
		n     int
		want  judgeTruth
		stage string
	}{
		{"below the miner cap", cap - 1, judgeTrue, "sc-valid"},
		{"at the miner cap", cap, judgeTrue, "sc-valid"},
		{"one above the miner cap", cap + 1, judgeTrue, "sc-valid"},
		{"below the count threshold", 118, judgeTrue, "sc-valid"},
		{"at the count threshold", 119, judgeTrue, "sc-valid"},
		{"above the count threshold", 120, judgeUnknown, "over-cap"},
		{"no engine count", 0, judgeTrue, "sc-valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, omit = tc.n, tc.n == 0
			c := harnessCase{cid: tc.name, question: harnessMul, answer: "It is 56.",
				refs: []string{"56", "56"}, coherent: true, same: true}
			calls := harnessFake(c, nil)
			calls.count = e.count
			got := harnessPosted(t, c, calls, true, true, true)
			harnessWant(t, c, got, tc.want, tc.stage, tc.name)
			if omit {
				if got.Trace["over_cap"] != "skipped: the engine gave no token count" || got.Trace["answer_tokens"] != nil {
					t.Errorf("unreadable count trace: %v", got.Trace)
				}
			} else if got.Trace["answer_tokens"] != n+startTokens {
				t.Errorf("count trace: %v, want %d tokens", got.Trace, n+startTokens)
			}
		})
	}
}

func TestJudgeTokenCountsOnRealEngine(t *testing.T) {
	endpoint, model := judgeEndpoint(os.Getenv("DENDRA_TEST_ENGINE")), strings.TrimSpace(os.Getenv("DENDRA_TEST_ENGINE_MODEL"))
	if endpoint == "" || model == "" {
		t.Skip("set DENDRA_TEST_ENGINE and DENDRA_TEST_ENGINE_MODEL for TestJudgeTokenCountsOnRealEngine")
	}
	t.Setenv("DENDRA_JUDGE_NUM_PREDICT", "32")
	const window = 2048
	e := &judgeEngine{model: model, endpoint: endpoint, numCtx: window, timeout: 2 * time.Minute,
		reference: engine{Model: model, Endpoint: endpoint, NumCtx: window}}
	if _, err := judgeEngineCall("POST", endpoint, "/api/generate",
		object{"model": model, "prompt": "", "stream": false, "options": e.loadOptions()}, e.timeout); err != nil {
		t.Fatal(err)
	}
	rules := "Reply with only the word YES."
	long := strings.Repeat("The quick brown fox jumps over the lazy dog. ", window)
	if v, err := e.chat(rules, judgeField{"TEXT", "Is two plus two four?"}); v != judgeTrue || err != nil {
		t.Fatalf("chat that fits: %v, %v", v, err)
	}
	if v, err := e.chat(rules, judgeField{"TEXT", long}); v != judgeUnknown || judgeErrorStage(err) != "context-full" {
		t.Fatalf("chat that exceeds context: %v, %v", v, err)
	}
	short := "The quick brown fox jumps over the lazy dog."
	n, ok, err := e.count(short)
	if err != nil || !ok || n <= 0 || n >= window {
		t.Fatalf("short count: %d, %t, %v", n, ok, err)
	}
	if again, ok, err := e.count(short); err != nil || !ok || again != n {
		t.Fatalf("repeated count: %d, %t, %v, want %d", again, ok, err, n)
	}
	if n, ok, err := e.count(long); err != nil || !ok || n <= window {
		t.Fatalf("count past the context: %d, %t, %v", n, ok, err)
	}
	// The model leaves memory between two calls, as when the work model takes its place.
	judgeRoom(t)
	if _, err := judgeEngineCall("POST", endpoint, "/api/generate",
		object{"model": model, "prompt": "", "stream": false, "keep_alive": 0}, e.timeout); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if row, err := e.loaded(model); err == nil && row == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("setup: the engine kept the model loaded")
		}
	}
	if v, err := e.chat(rules, judgeField{"TEXT", "Is two plus two four?"}); v != judgeTrue || err != nil {
		t.Fatalf("chat that loads the model: %v, %v", v, err)
	}
}

func TestJudgeReferenceContext(t *testing.T) {
	const limit = 64
	for _, tc := range []struct {
		name, stage       string
		requested, loaded int
		count             any
		reason            string
		evaluated         any
	}{
		{"fits exactly", "", 256, 256, 251, "stop", 5},
		{"one token over", "context-full", 256, 256, 252, "stop", 5},
		{"no reply count", "context-unreadable", 256, 256, 1, "stop", nil},
		{"nonempty reply with zero count", "context-unreadable", 256, 256, 256, "stop", 0},
		{"fractional reply count", "context-unreadable", 256, 256, 1, "stop", 1.5},
		{"huge reply count", "context-full", 256, 256, 1, "stop", json.Number("18446744073709551615")},
		{"output cap reached", "", 256, 256, 192, "length", limit},
		{"short length stop", "context-full", 256, 256, 192, "length", 5},
		{"runner smaller", "context-full", 256, 128, 124, "stop", 5},
		{"requested window smaller", "context-full", 128, 256, 124, "stop", 5},
		{"engine window", "", 0, 256, 192, "stop", 5},
		{"prompt fills window", "context-full", 0, 256, 256, "stop", 5},
		{"no window", "context-unreadable", 256, 0, 1, "stop", 5},
		{"no count", "context-unreadable", 256, 256, nil, "stop", 5},
		{"fractional count", "context-unreadable", 256, 256, 1.5, "stop", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := "Read the first fact and the last fact."
			const endpoint = "http://reference.invalid"
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = healthTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "reference.invalid" {
					t.Fatalf("unexpected engine %s", r.URL.Host)
				}
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/api/ps":
					_ = json.NewEncoder(w).Encode(object{"models": []object{{"name": "work", "context_length": tc.loaded}}})
				case "/api/generate":
					var body object
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["truncate"] != false || body["prompt"] != prompt {
						t.Error("reference request must send the whole prompt with truncation disabled")
					}
					reply := object{"response": "reference", "done_reason": tc.reason, "prompt_eval_count": tc.count}
					if tc.evaluated != nil {
						reply["eval_count"] = tc.evaluated
					}
					_ = json.NewEncoder(w).Encode(reply)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				return w.Result(), nil
			})
			e := judgeEngine{reference: engine{Endpoint: endpoint, Model: "work", NumCtx: tc.requested}}
			cap := limit
			got, err := e.generate(prompt, &cap, 0)
			if tc.stage == "" {
				if err != nil || got != "reference" {
					t.Fatalf("got %q, %v", got, err)
				}
			} else if err == nil || judgeErrorStage(err) != tc.stage || got != "" {
				t.Fatalf("got %q, %v, want %s without a reference", got, err, tc.stage)
			}
		})
	}
}

func TestJudgeReferenceRejectsInvalidOutputCeiling(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, ceiling := range []string{"-1", "0", "9223372036854775808"} {
		t.Run(ceiling, func(t *testing.T) {
			t.Setenv("OLLAMA_NUM_PREDICT_MAX", ceiling)
			http.DefaultTransport = healthTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("an invalid output ceiling reached the reference engine")
				return nil, nil
			})
			e := judgeEngine{reference: engine{Endpoint: "http://reference.invalid", Model: "work"}}
			got, err := e.generate("question", nil, 0)
			if got != "" || judgeErrorStage(err) != "context-unreadable" {
				t.Fatalf("got %q, %v, want an unreadable context without a reference", got, err)
			}
		})
	}
}

func TestJudgeStopsOnReferenceContextError(t *testing.T) {
	c := harnessCase{question: "question", answer: "answer", refs: []string{"reference"}, coherent: true, open: true}
	for _, tc := range []struct {
		name string
		draw int
		refs []string
	}{
		{"1", 1, c.refs}, {"2", 2, c.refs}, {"3", 3, c.refs}, {"4", 4, c.refs},
		{"third draw after a split", 3, []string{c.answer, "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultJudgeConfig()
			cfg.genDelay = 0
			c := c
			c.refs = tc.refs
			f := harnessFake(c, nil)
			generate := f.generate
			n := 0
			f.generate = func(prompt string, cap *int, temperature float64) (string, error) {
				n++
				if n == tc.draw {
					return "", errJudgeContextFull
				}
				return generate(prompt, cap, temperature)
			}
			cap := 64
			got, err := judgeDecide(c.answer, c.question, &cap, cfg, f)
			if got.Verdict != judgeUnknown || err == nil || judgeErrorStage(err) != "context-full" || n != tc.draw {
				t.Fatalf("draw %d: got %v, %v after %d draws", tc.draw, got, err, n)
			}
		})
	}
}
