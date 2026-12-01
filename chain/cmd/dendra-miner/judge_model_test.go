package main

import (
	"testing"
)

// The judge model in force is read from the chain's schedule, after the command line and before the
// environment and the compiled default; an unreadable answer is an error.
func TestJudgeModelReadsTheJudgeInForce(t *testing.T) {
	c := &chain{}
	fakeCLI(t, `printf '{"height":"12","work":[],"judge":{"model":{"id":"qwen3:30b-judge"},"total_size_bytes":"1"}}'`)
	t.Setenv("DENDRA_JUDGE_MODEL_ID", "from-env")
	if m, src, err := c.judgeModel(""); err != nil || m != "qwen3:30b-judge" || src != "chain" {
		t.Fatalf("got %q %q %v, want the judge in force", m, src, err)
	}
	if m, src, err := c.judgeModel("explicit"); err != nil || m != "explicit" || src != "cli" {
		t.Fatalf("got %q %q %v, want the command line first", m, src, err)
	}

	fakeCLI(t, `printf '{"height":"12","work":[]}'`)
	if m, src, err := c.judgeModel(""); err != nil || m != "from-env" || src != "env" {
		t.Fatalf("got %q %q %v, want the environment when no judge is in force", m, src, err)
	}
	t.Setenv("DENDRA_JUDGE_MODEL_ID", "")
	if m, src, err := c.judgeModel(""); err != nil || m != defaultJudgeModel || src != "default" {
		t.Fatalf("got %q %q %v, want the default last", m, src, err)
	}

	fakeCLI(t, `printf '{"judge":{"model":{"id":7}}}'`)
	if _, _, err := c.judgeModel(""); err == nil {
		t.Fatal("a judge id that is not a string must be an error")
	}
	fakeCLI(t, `exit 1`)
	if _, _, err := c.judgeModel(""); err == nil {
		t.Fatal("an unreadable chain must be an error, never an absence")
	}
}
