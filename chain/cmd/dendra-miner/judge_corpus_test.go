package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// TestJudgeCorpusBridge runs the whole Go judge on one revealed audit, as the worker runs it: the switches read
// from the environment (judgeConfigFromEnv), the engine built from the environment (newJudgeEngine) and its
// real model calls (judgeEngine.calls) to the endpoint the bench names. Only the two chain reads are given by
// the case. The epoch 16 jury rehearsal reads the resulting vote.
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
	// The stage calibration uses the same calls, independent of the whole-answer reading.
	if stage := text(d["stage"]); stage != "" {
		q, ref, answer := text(d["q"]), text(d["ref"]), text(d["cand"])
		var vote judgeTruth
		switch stage {
		case "coherence":
			vote, err = f.coherent(answer)
		case "relevance":
			vote, err = f.relevant(q, answer)
		case "same":
			vote, err = f.compare(q, ref, answer)
		case "multi":
			vote, err = f.open(q)
		default:
			t.Fatalf("unknown calibration stage %q", stage)
		}
		if err != nil {
			t.Fatal(err)
		}
		out["verdict"] = nil
		if vote != judgeUnknown {
			out["verdict"] = vote == judgeTrue
		}
		write()
		return
	}
	fields := obj(d["fields"])
	root := text(d["root"])
	if delivered, ok := d["delivered"].(string); ok {
		job, primary := text(d["job"]), text(d["primary"])
		salt := text(obj(d["reveal"])["psalt"])
		weights := text(fields["weights_hash"])
		vector, err := e.reference.Embedding(delivered)
		if err != nil {
			t.Fatal(err)
		}
		root = jobstypes.EmbeddingHash(job, primary, weights, salt, vector)
		fields["result"] = root
		fields["answer_hash"] = jobstypes.AnswerHash(job, primary, weights, salt, []byte(delivered))
	}
	f.fields = func(string) (object, error) { return fields, nil }
	f.root = func(string) (string, error) { return root, nil }
	var limit *int
	if v, ok := d["max_out"]; ok && v != nil {
		n, err := wire.Count(d, "max_out")
		if err != nil {
			t.Fatal(err)
		}
		limit = &n
	}
	var memo judgeMemo
	r, err := memo.revealed(text(d["job"]), text(d["primary"]), e.model, obj(d["reveal"]), limit, cfg, f)
	if err != nil {
		r = judgeResult{Verdict: judgeUnknown, Stage: judgeErrorStage(err)}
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
