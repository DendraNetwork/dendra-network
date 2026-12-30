package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestJudgeUnknownCannotVote(t *testing.T) {
	for _, v := range []judgeTruth{judgeUnknown, judgeTruth(99)} {
		if _, err := judgeCommit(v); err == nil {
			t.Fatal("encoded an unreadable verdict")
		}
	}
	for _, tc := range []struct {
		raw string
		v   judgeTruth
	}{
		{"YES", judgeTrue}, {"No errors, so yes", judgeUnknown}, {"The answer is no", judgeUnknown},
		{"<think>no</think> Yes.", judgeTrue}, {"\x6e\x6f\x6e", judgeFalse}, {"", judgeUnknown},
	} {
		if got := judgeParseVerdict(tc.raw); got != tc.v {
			t.Errorf("%q: %v != %v", tc.raw, got, tc.v)
		}
	}
	if v, s := judgeDivergence(judgeFalse, "slash", false); v != judgeUnknown || s != "divergence-held" {
		t.Fatal(v, s)
	}
	if judgeAmbiguity("multiok-unreadable", true) || judgeAmbiguity("sc-unreadable", true) {
		t.Fatal("technical failure became ambiguity")
	}
}

func TestJudgeGateOrdering(t *testing.T) {
	cap := 32
	f := judgeCalls{fields: func(string) (object, error) { return object{"prompt": "wrong", "result": "1,0"}, nil }}
	var memo judgeMemo
	r, err := memo.revealed("job", "primary", "judge", object{"prompt": "question", "answer": "answer", "psalt": "salt"}, &cap, defaultJudgeConfig(), f)
	if err != nil || r.Stage != "prompt-mismatch" || r.Verdict != judgeUnknown {
		t.Fatal(r, err)
	}
	// A nil model/anchor callback would panic if the prompt gate ran too late.
	f.fields = func(string) (object, error) {
		return object{"prompt": digest([]byte("salt|question")), "result": "1,0"}, nil
	}
	f.root = func(string) (string, error) { return "1,0", nil }
	f.embed = func(string) (string, error) { return "0,1", nil }
	r, err = memo.revealed("job", "primary", "judge", object{"prompt": "question", "answer": "answer", "psalt": "salt"}, &cap, defaultJudgeConfig(), f)
	if err != nil || r.Stage != "anchor-mismatch" || r.Verdict != judgeUnknown {
		t.Fatal(r, err)
	}
}

func TestJudgeCoherenceMemo(t *testing.T) {
	var m judgeMemo
	n := 0
	read := func(string) (judgeTruth, error) {
		n++
		if n == 1 {
			return judgeUnknown, nil
		}
		return judgeTrue, nil
	}
	a := m.coherent("job", "answer", "judge", read)
	for range 3 {
		a("answer")
	}
	if n != 2 {
		t.Fatal("unknown cached or definite reading repeated", n)
	}
	m.coherent("job", "changed", "judge", read)("changed")
	m.coherent("other", "answer", "judge", read)("answer")
	m.coherent("job", "answer", "other", read)("answer")
	if n != 5 {
		t.Fatal("memo key lost its binding", n)
	}
	for i := 0; i < 4097; i++ {
		m.coherent(string(rune(i)), "x", "judge", read)("x")
	}
	if len(m.order) != 4096 || len(m.values) != 4096 {
		t.Fatal("unbounded memo")
	}
}

func TestJudgeAnchorBoundary(t *testing.T) {
	for _, tc := range []struct{ root, mine, stage string }{
		{"", "1,0", "anchor-unreadable"}, {"0,0", "1,0", "anchor-unreadable"},
		{"bad", "1,0", "anchor-unreadable"}, {"1,0", "1", "anchor-shape"},
	} {
		c, s := judgeAnchor(tc.root, func() (string, error) { return tc.mine, nil })
		if c != nil || s != tc.stage {
			t.Fatal(tc, c, s)
		}
	}
	if c, _ := judgeAnchor("1,0", func() (string, error) { return "", errors.New("down") }); c != nil {
		t.Fatal("embed error accepted")
	}
	if c, _ := judgeAnchor("1,0", func() (string, error) { return "1,0", nil }); c == nil || *c != 1 {
		t.Fatal(c)
	}
}

func TestJudgeOpensOnlyReadableReveals(t *testing.T) {
	const payload = `{"answer":"seven"}`
	for _, size := range []int{8, 12, 128} {
		envelope := sealedJudgeInput(t, []byte(payload), size)
		ct := text(envelope["ct"])
		envelope["ct"] = ct[:2] + " \n" + ct[2:]
		if got := obj(judgeOpenReveal(deadlineKey, envelope)); got["answer"] != "seven" {
			t.Errorf("nonce length %d opened %v, want seven", size, got)
		}
		envelope["ct"] = ct[:1] + " " + ct[1:]
		if got := judgeOpenReveal(deadlineKey, envelope); got != nil {
			t.Errorf("split hex pair opened %v, want no reveal", got)
		}
	}
	if got, ok := judgeOpenReveal(deadlineKey, sealedJudgeInput(t, []byte(`["seven"]`), 12)).([]any); !ok || len(got) != 1 || got[0] != "seven" {
		t.Errorf("opened array %v, want the original single element", got)
	}
	withBOM := sealedJudgeInput(t, []byte("\xef\xbb\xbf"+payload), 12)
	if got := obj(judgeOpenReveal(deadlineKey, withBOM)); got["answer"] != "seven" {
		t.Errorf("UTF-8 signature opened %v, want seven", got)
	}
	for name, envelope := range map[string]object{
		"missing":       nil,
		"invalid UTF-8": sealedJudgeInput(t, []byte("{\"answer\":\"\xff\"}"), 12),
		"short nonce":   sealedJudgeInput(t, []byte(payload), 7),
		"long nonce":    sealedJudgeInput(t, []byte(payload), 129),
	} {
		if got := judgeOpenReveal(deadlineKey, envelope); got != nil {
			t.Errorf("%s opened %v, want no reveal", name, got)
		}
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"ct", "ab"}, {"ct", []any{}}, {"nonce", "11"},
		{"client_eph_pk", "zz"}, {"client_eph_pk", strings.Repeat("00", 32)},
	} {
		envelope := deadlineReveal(t)
		envelope[tc.field] = tc.value
		if got := judgeOpenReveal(deadlineKey, envelope); got != nil {
			t.Errorf("changed %s opened %v, want no reveal", tc.field, got)
		}
	}
}

func TestJudgeStageSettings(t *testing.T) {
	for name, read := range map[string]func(judgeConfig) bool{
		"DENDRA_TWOSTAGE":          func(c judgeConfig) bool { return c.twoStage },
		"DENDRA_JUDGE_RELEVANCE":   func(c judgeConfig) bool { return c.relevance },
		"DENDRA_JUDGE_SELFCONSIST": func(c judgeConfig) bool { return c.selfConsist },
		"DENDRA_JUDGE_MULTIOK":     func(c judgeConfig) bool { return c.multiOK },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
			if !read(judgeConfigFromEnv()) {
				t.Error("unset stage disabled, want enabled")
			}
			for value, want := range map[string]bool{"": true, "0": false, "1": true} {
				t.Setenv(name, value)
				if got := read(judgeConfigFromEnv()); got != want {
					t.Errorf("value %q enables stage = %v, want %v", value, got, want)
				}
			}
		})
	}
}

func TestRunJudgeDefaults(t *testing.T) {
	for _, key := range []string{"DENDRA_JUDGE_NUM_PREDICT", "DENDRA_JUDGE_GEN_RETRIES", "DENDRA_JUDGE_GEN_DELAY", "DENDRA_JUDGE_SC_TEMP", "OLLAMA_TIMEOUT"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	c := judgeConfigFromEnv()
	if c.genRetries != 3 || c.genDelay != 2*time.Second || c.temperature != 0.7 || judgeReferenceTimeout() != 600*time.Second {
		t.Errorf("got retries %d, delay %s, temperature %g, timeout %s, want 3, 2s, 0.7, 600s",
			c.genRetries, c.genDelay, c.temperature, judgeReferenceTimeout())
	}
	if deployedRevealGrace != 2 || !deployedAdjudicate || deployedEmbedMode != "backend" || deployedEmbedModel != "nomic-embed-text" {
		t.Fatalf("run uses grace %d, adjudicate %v, embedding %q/%q, want 2, true, backend/nomic-embed-text",
			deployedRevealGrace, deployedAdjudicate, deployedEmbedMode, deployedEmbedModel)
	}
	t.Setenv("DENDRA_STATUS_FILE", t.TempDir()+"/status")
	workPeer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			fmt.Fprint(w, `{"models":[{"name":"judge:latest","context_length":4096}]}`)
		case "/api/chat":
			var request object
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || obj(request["options"])["num_predict"] != float64(32) {
				t.Errorf("judge options %v, error %v, want 32 tokens", request["options"], err)
			}
			fmt.Fprint(w, `{"message":{"content":"YES"},"prompt_eval_count":64}`)
		default:
			t.Errorf("unexpected judge path %q, want /api/ps or /api/chat", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	e := judgeEngine{model: "judge", endpoint: "http://engine.invalid", numCtx: 4096, timeout: time.Second}
	if got, err := e.calls(&chain{}).compare("What is two plus two?", "4", "4"); got != judgeTrue || err != nil {
		t.Errorf("judge returned %v, %v, want an affirmative reading", got, err)
	}
}

func TestMissingRevealDefaultsToAbstention(t *testing.T) {
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "")
	if err := os.Unsetenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_JUDGE_TWOSTAGE_NOREVEAL", "")
	// If the worker looks for a verdict too early, even an existing commit must not end the wait.
	fakeCLI(t, `echo '{"commit":{"result_commit":"0"}}'`)
	w := judgeWorker{ledger: newJudgeLedger("judge", "test", false)}
	w.config.divergenceArmed = true
	w.options.grace = deployedRevealGrace
	o := sealedObservation(10, 0)
	o.now = time.Now()
	w.missing(o, false, nil, nil)
	if o.audit.abstainPending || o.audit.done {
		t.Fatal("first miss ended the grace period, want another reading")
	}
	w.missing(o, false, nil, nil)
	if !o.audit.abstainPending || o.audit.abstainFinal || o.audit.done || !o.audit.next.After(o.now) {
		t.Fatalf("after two misses got %+v, want a pending abstention and another attempt", o.audit)
	}
}

func TestJudgeStartupRefusals(t *testing.T) {
	t.Setenv("DENDRA_PUBLIC", "true")
	t.Setenv("DENDRA_JUDGE_ABSTAIN_VOTE", "1")
	t.Setenv("DENDRA_JUDGE_BACKEND", "ollama")
	t.Setenv("DENDRA_EMBED_MODE", "backend")
	t.Setenv("DENDRA_JUDGE_TIMEOUT_S", "1")
	t.Setenv("DENDRA_JUDGE_TRACE_PLAIN", "0")
	for _, tc := range []struct{ name, value, want string }{
		{"DENDRA_JUDGE_TRACE_PLAIN", "1", "public exposure forbids plaintext judge traces"},
		{"DENDRA_PUBLIC", "unknown", "unrecognized DENDRA_PUBLIC setting"},
		{"DENDRA_JUDGE_TIMEOUT_S", "nan", "DENDRA_JUDGE_TIMEOUT_S must be positive and finite"},
		{"DENDRA_JUDGE_BACKEND", "nli", "the native worker requires the Ollama judge backend"},
		{"DENDRA_EMBED_MODE", "st", "sentence-transformers embedding is outside this port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			_, err := openJudge("bench", "http://relay.invalid", t.TempDir(), judgeOptions{})
			if err == nil || err.Error() != tc.want {
				t.Errorf("%s=%q gave %v, want %q", tc.name, tc.value, err, tc.want)
			}
		})
	}
}
