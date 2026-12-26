package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The page that opens a link to an answer (sites/app/share-link.js) compares the question with prompt_commit. The cases are
// written by the gateway's own test (dendra-gateway/link_prompts_test.go). What this miner writes on the chain for the same
// prompt is what the page expects, with the hash of the answer after it or not.
func TestTheLinkPageExpectsWhatThisMinerCommits(t *testing.T) {
	raw, err := os.ReadFile("../dendra-gateway/testdata/link_prompts.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name, Prompt, Salt string
			PromptCommit       string `json:"prompt_commit"`
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) < 8 {
		t.Fatalf("%d prompts: the bench measures nothing", len(file.Cases))
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Setenv("DENDRA_KIT_DEADLINE", "2999-01-01T00:00:00Z")
	for _, floor := range []string{"", fmt.Sprint(judgeAnswerDigestKit)} {
		t.Setenv("DENDRA_KIT_MIN", floor)
		for _, c := range file.Cases {
			want, _, _ := strings.Cut(c.PromptCommit, ":")
			got, answer, bound := judgeOpenCommit(minerPromptCommit(c.Salt, c.Prompt, "yes", now))
			if got != want || bound != (floor != "") || len(answer) != map[bool]int{true: 64}[bound] {
				t.Errorf("%s, floor %q: the miner commits to %s, and the page expects %s", c.Name, floor, got, want)
			}
		}
	}
}
