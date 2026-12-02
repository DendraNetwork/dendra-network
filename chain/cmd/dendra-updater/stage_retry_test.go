package main

import (
	"testing"
	"time"
)

// TestStageRetryWait: a stage that failed waits 1 h for its next try, then twice as long each time, never more
// than 24 h (suite s3). Before, it was tried again at every pass.
func TestStageRetryWait(t *testing.T) {
	for fails, want := range map[int]time.Duration{
		0: time.Hour, 1: time.Hour, 2: 2 * time.Hour, 3: 4 * time.Hour, 5: 16 * time.Hour,
		6: 24 * time.Hour, 7: 24 * time.Hour, 1000: 24 * time.Hour,
	} {
		if got := stageRetryWait(fails); got != want {
			t.Errorf("after %d failure(s): %s, want %s", fails, got, want)
		}
	}
}
