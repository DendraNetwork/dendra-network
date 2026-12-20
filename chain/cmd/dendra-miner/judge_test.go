package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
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

// This bridge runs the shipped Go decisions with scripted boundary doubles. It
// is a test entry point only, so the command cannot bypass worker memory guards.
func TestJudgeEquivalenceBridge(t *testing.T) {
	path := os.Getenv("JUDGE_EQ_IN")
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := parse(b)
	if err != nil {
		t.Fatal(err)
	}
	calls := []any{}
	queues := obj(d["queues"])
	indices := map[string]int{}
	call := func(name string, args ...any) (any, error) {
		calls = append(calls, object{"op": name, "args": args})
		q, _ := queues[name].([]any)
		i := indices[name]
		indices[name]++
		if len(q) == 0 {
			t.Fatalf("unscripted call %s", name)
		}
		v := q[min(i, len(q)-1)]
		if o := obj(v); o != nil && o["error"] != nil {
			if stage := text(o["stage"]); stage != "" {
				return nil, judgeHold{stage, text(o["error"])}
			}
			return nil, errors.New(text(o["error"]))
		}
		return v, nil
	}
	truth := func(v any) judgeTruth {
		if v == true {
			return judgeTrue
		}
		if v == false {
			return judgeFalse
		}
		return judgeUnknown
	}
	f := judgeCalls{
		fields:   func(k string) (object, error) { v, e := call("fields", k); return obj(v), e },
		root:     func(k string) (string, error) { v, e := call("root", k); return text(v), e },
		embed:    func(s string) (string, error) { v, e := call("embed", s); return text(v), e },
		coherent: func(s string) (judgeTruth, error) { v, e := call("coherent", s); return truth(v), e },
		relevant: func(p, a string) (judgeTruth, error) { v, e := call("relevant", p, a); return truth(v), e },
		// The hardened judge: the same-fact call carries the question, the multiplicity call reads the question alone, and
		// the token count of the answer is asked of the engine. The scripted queues give their readings.
		compare: func(q, a, b string) (judgeTruth, error) { v, e := call("compare", q, a, b); return truth(v), e },
		open: func(q string) (judgeTruth, error) {
			// A Python case scripts the multiplicity reading as "multi"; the Go step reads it from the same queue.
			name := "open"
			if queues[name] == nil {
				name = "multi"
			}
			v, e := call(name, q)
			return truth(v), e
		},
		count: func(s string) (int, bool, error) {
			q, _ := queues["count"].([]any)
			if len(q) == 0 {
				return 0, false, nil
			}
			v, e := call("count", s)
			n, err := pythonInt(v)
			return n, e == nil && err == nil, e
		},
		generate: func(p string, cap *int, temp float64) (string, error) {
			var v any
			if cap != nil {
				v = *cap
			}
			out, e := call("generate", p, v, temp)
			return text(out), e
		},
	}
	c := defaultJudgeConfig()
	c.genDelay = 0
	conf := obj(d["config"])
	for name, p := range map[string]*bool{"twostage": &c.twoStage, "relevance": &c.relevance, "selfconsist": &c.selfConsist, "multiok": &c.multiOK, "armed": &c.divergenceArmed, "ambiguity": &c.ambiguityVote} {
		if v, ok := conf[name].(bool); ok {
			*p = v
		}
	}
	var cap *int
	if v, ok := d["max_out"]; ok && v != nil {
		n, e := pythonInt(v)
		if e != nil {
			t.Fatal(e)
		}
		cap = &n
	}
	var memo judgeMemo
	var split judgeSplit
	results := []any{}
	repeat := 1
	if n, ok := d["repeat"]; ok {
		repeat, _ = pythonInt(n)
	}
	retry, _ := d["retry"].(bool)
	if retry {
		repeat = c.genRetries
	}
	for range repeat {
		var r judgeResult
		var err error
		switch text(d["mode"]) {
		case "parse":
			r = judgeResult{Verdict: judgeParseVerdict(text(d["raw"])), Stage: "parse", Trace: map[string]any{}}
		case "open":
			sk, e := hex.DecodeString(text(d["sk"]))
			if e != nil {
				t.Fatal(e)
			}
			rev := judgeOpenReveal(sk, obj(d["envelope"]))
			clear(sk)
			results = append(results, rev)
			continue
		case "decide":
			f.split = &split
			r, err = judgeDecide(text(d["answer"]), text(d["prompt"]), cap, c, f)
		default:
			r, err = memo.revealed("job", "primary", "judge", obj(d["reveal"]), cap, c, f)
		}
		if err != nil {
			r = judgeResult{Verdict: judgeUnknown, Stage: judgeErrorStage(err), Trace: map[string]any{}}
		}
		var v any
		if r.Verdict == judgeTrue {
			v = true
		}
		if r.Verdict == judgeFalse {
			v = false
		}
		encoded, e := judgeCommit(r.Verdict)
		var wire any
		if e == nil {
			wire = encoded
		}
		results = append(results, object{"verdict": v, "stage": r.Stage, "trace": r.Trace, "encoded": wire})
		if retry && !judgeRetry(r.Stage) {
			break
		}
	}
	encoded, err := json.Marshal(object{"results": results, "calls": calls})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("JUDGE_EQ_OUT"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
}
