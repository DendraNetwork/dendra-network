package main

import (
	"encoding/json"
	"os"
	"testing"
)

// The judge of the miner kit leaves out of its screen exactly what messagesToPrompt adds to a conversation
// (dendra-miner/judge_hardening.go::judgeGatewayQuestion). The two programs share no package, so they share this file:
// each prompt it holds is the output of messagesToPrompt, and the miner's benches judge those same prompts
// (judge_gateway_form_test.go). Changing the form here without the judge turns this bench red.
func TestThePromptFormIsTheOneTheJudgeReads(t *testing.T) {
	raw, err := os.ReadFile("../dendra-miner/testdata/gateway_prompts.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name     string          `json:"name"`
		Messages json.RawMessage `json:"messages"`
		Prompt   string          `json:"prompt"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	one, several := 0, 0
	for _, c := range cases {
		messages, ok := parseMessages(c.Messages)
		if !ok || len(messages) == 0 {
			t.Fatalf("%s: messages unreadable", c.Name)
		}
		if len(messages) == 1 {
			one++
		} else {
			several++
		}
		if got := messagesToPrompt(messages); got != c.Prompt {
			t.Errorf("%s: the gateway writes %q, the judge's benches read %q", c.Name, got, c.Prompt)
		}
	}
	if one == 0 || several == 0 {
		t.Fatalf("%d one-turn and %d longer conversations: both are needed", one, several)
	}
}
