package selftest

import "testing"

func TestKitJudgeLimits(t *testing.T) {
	for _, tc := range []struct {
		params map[string]any
		missed int64
		window int64
	}{
		{map[string]any{}, 3, 51840},
		{map[string]any{
			"judge_missed_draws_max":      "0",
			"judge_verdict_window_blocks": "0",
			"juror_freshness_blocks":      "0",
		}, 3, 51840},
		{map[string]any{"juror_freshness_blocks": "120"}, 3, 120},
		{map[string]any{
			"judge_missed_draws_max":      "7",
			"judge_verdict_window_blocks": "60",
			"juror_freshness_blocks":      "120",
		}, 7, 60},
	} {
		c := Ctx{params: &reading{p: tc.params}}
		missed, window, why := c.judgeLimits()
		if missed == nil || window == nil || why != "" {
			t.Fatalf("no limits for %v (%s)", tc.params, why)
		}
		if *missed != tc.missed || *window != tc.window {
			t.Errorf("%v gave %d draws and %d blocks, want %d and %d", tc.params, *missed, *window, tc.missed, tc.window)
		}
	}
}
