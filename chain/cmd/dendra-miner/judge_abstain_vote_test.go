package main

import (
	"errors"
	"strings"
	"testing"
)

// DENDRA_JUDGE_ABSTAIN_VOTE reaches the Go judge as the mainnet .env writes it (deploy/mainnet-miner/docker-compose.yml):
// unset, empty or 1 lets the judge vote on a positively detected ambiguity, 0 abstains, and any other value is refused
// at startup instead of switching the vote off in silence ("true" read as not 1).
func TestAbstainVoteTakesEmptyZeroOrOneOnly(t *testing.T) {
	for value, vote := range map[string]bool{"": true, "1": true, "0": false} {
		t.Setenv("DENDRA_JUDGE_ABSTAIN_VOTE", value)
		got, err := judgeAmbiguityVoteSetting()
		if err != nil || got != vote {
			t.Errorf("%q: vote %v, error %v; want vote %v and no error", value, got, err, vote)
		}
		if cfg := judgeConfigFromEnv(); cfg.ambiguityVote != vote {
			t.Errorf("%q: the judge's configuration votes %v, want %v", value, cfg.ambiguityVote, vote)
		}
	}
	for _, value := range []string{"true", "false", "yes", "on", " 1", "1 ", "01", "2", "-1"} {
		t.Setenv("DENDRA_JUDGE_ABSTAIN_VOTE", value)
		if _, err := judgeAmbiguityVoteSetting(); err == nil {
			t.Errorf("%q: accepted, want a refusal", value)
		}
		// The worker refuses to open: the judge task stops at startup with the reason, before any key is read.
		_, err := openJudge("bench", "http://relay.invalid", t.TempDir(), judgeOptions{})
		var usage judgeUsageError
		if !errors.As(err, &usage) || !strings.Contains(err.Error(), "DENDRA_JUDGE_ABSTAIN_VOTE") {
			t.Errorf("%q: openJudge answers %v, want the usage refusal of the setting", value, err)
		}
	}
}
