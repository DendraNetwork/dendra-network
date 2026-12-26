package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// gatewayBenchCase is what the bench of the gateway (cmd/dendra-gateway/search_miner_test.go) asks of a miner or of a juror
// that runs in another process, since two programs cannot be linked into one test.
type gatewayBenchCase struct {
	Do    string // "answer" or "judge"
	Out   string // where the result is written
	Miner string
	Key   string // of the miner, in hexadecimal

	Relay, Engine, Model, Socket, Dir, Network string

	Job     string
	Reveal  object
	Request object
	Commit  object // the journal entry of the answer; none for a miner that committed to what it reveals, whatever that is
}

// This is no test of its own: without a case it ends at once.
func TestTheOtherProgramOfTheGatewayBench(t *testing.T) {
	path := os.Getenv("DENDRA_TEST_GATEWAY_BENCH")
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c gatewayBenchCase
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	var out any
	if c.Do == "judge" {
		out = c.judge(t)
	} else {
		out = c.answer(t)
	}
	if raw, err = json.Marshal(out); err == nil {
		err = os.WriteFile(c.Out, raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// answer runs one pass of the miner and returns its journal.
func (c gatewayBenchCase) answer(t *testing.T) object {
	key, err := hex.DecodeString(c.Key)
	if err != nil {
		t.Fatal(err)
	}
	hwsend.NoteSpeed(os.Getenv(hwsend.SpeedFileEnv), c.Model, []byte(`{"response":"one two three four five","eval_duration":100000000}`), time.Now())
	kit := uint64(12)
	m := &miner{id: c.Miner, relay: c.Relay, dir: c.Dir, sk: key, epochAt: time.Now(), done: map[string]bool{},
		engine: engine{Name: "ollama", Endpoint: c.Engine, Model: c.Model, EmbedMode: "hash", NumCtx: 8192}}
	m.search = newWebSearch([]allowedModel{{Model: c.Model, Measure: "a bench"}}, c.Socket, &kit)
	m.search.heard(c.Network)
	m.search.check(context.Background())
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second) // the last live words leave after the pass, and this process ends with it
	journal, err := m.journal()
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

// judge is the verdict of an armed juror on a revealed answer, with the commit as the chain holds it.
func (c gatewayBenchCase) judge(t *testing.T) object {
	key, err := hex.DecodeString(c.Key)
	if err != nil {
		t.Fatal(err)
	}
	salt := reveal.PromptSalt(key, c.Job)
	c.Reveal["psalt"] = salt
	if c.Commit == nil {
		answer := text(c.Reveal["answer"])
		c.Commit = object{"commit": featureEmbed(answer), "pcommit": minerPromptCommit(salt, text(c.Reveal["prompt"]), answer, time.Now()),
			"answer_hash": jobstypes.AnswerHash(c.Job, c.Miner, "", salt, []byte(answer))}
	}
	weights := text(c.Commit["weights_hash"])
	root := jobstypes.EmbeddingHash(c.Job, c.Miner, weights, salt, text(c.Commit["commit"]))
	cfg, limit := defaultJudgeConfig(), 90
	cfg.genDelay, cfg.divergenceArmed = 0, true
	var bound *int
	var why string
	cfg.search, bound, why = judgeSearchOf(c.Job, c.Reveal, c.Request, &limit)
	var model searchModel
	f := model.calls()
	f.fields = func(string) (object, error) {
		return object{"prompt": text(c.Commit["pcommit"]), "result": root, "answer_hash": text(c.Commit["answer_hash"]), "weights_hash": weights}, nil
	}
	f.root = func(string) (string, error) { return root, nil }
	f.embed = func(s string) (string, error) { return featureEmbed(s), nil }
	var memo judgeMemo
	r, err := memo.revealed(c.Job, c.Miner, "judge", c.Reveal, bound, cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	read := strings.Contains(strings.Join(model.generated, "\n"), "Date of the search")
	return object{"accepted": r.Verdict == judgeTrue, "refused": r.Verdict == judgeFalse, "stage": r.Stage, "why": why, "read": read}
}
