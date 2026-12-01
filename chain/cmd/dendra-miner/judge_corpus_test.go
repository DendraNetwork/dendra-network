package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// TestJudgeCorpusBridge runs the whole Go judge on one revealed audit, as the worker runs it: the switches read
// from the environment (judgeConfigFromEnv), the engine built from the environment (newJudgeEngine) and its
// real model calls (judgeEngine.calls) to the endpoint the bench names. Only the two chain reads are given by
// the case, since the bench has no chain. It is the Go side of miner_equivalence/judge_corpus_bench.py and a
// test entry point only.
func TestJudgeCorpusBridge(t *testing.T) {
	in := os.Getenv("JUDGE_CORPUS_IN")
	if in == "" {
		t.Skip("JUDGE_CORPUS_IN names no case")
	}
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	d, err := parse(b)
	if err != nil {
		t.Fatal(err)
	}
	// Benches fix the fence token: the bytes the bench names, repeated.
	if fb := os.Getenv("JUDGE_CORPUS_FENCE_BYTE"); fb != "" {
		raw, err := hex.DecodeString(fb)
		if err != nil || len(raw) != 1 {
			t.Fatal("JUDGE_CORPUS_FENCE_BYTE is one byte in hex")
		}
		judgeFenceSource = bytes.NewReader(bytes.Repeat(raw, 1<<16))
		defer func() { judgeFenceSource = rand.Reader }()
	}
	out := object{}
	write := func() {
		encoded, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("JUDGE_CORPUS_OUT"), encoded, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := judgeBackendRefusal(); err != nil {
		out["refused"] = err.Error()
		write()
		return
	}
	e, err := newJudgeEngine()
	if err != nil {
		out["refused"] = err.Error()
		write()
		return
	}
	e.model = text(d["judge_model"])
	cfg := judgeConfigFromEnv()
	f := e.calls(nil)
	fields := obj(d["fields"])
	root := text(d["root"])
	f.fields = func(string) (object, error) { return fields, nil }
	f.root = func(string) (string, error) { return root, nil }
	var limit *int
	if v, ok := d["max_out"]; ok && v != nil {
		n, err := pythonInt(v)
		if err != nil {
			t.Fatal(err)
		}
		limit = &n
	}
	var memo judgeMemo
	r, err := memo.revealed(text(d["job"]), text(d["primary"]), e.model, obj(d["reveal"]), limit, cfg, f)
	if err != nil {
		r = judgeResult{Verdict: judgeUnknown, Stage: "judge-error"}
	}
	var v any
	switch r.Verdict {
	case judgeTrue:
		v = true
	case judgeFalse:
		v = false
	}
	var wire any
	if s, err := judgeCommit(r.Verdict); err == nil {
		wire = s
	}
	out["verdict"], out["stage"], out["encoded"] = v, r.Stage, wire
	write()
}
