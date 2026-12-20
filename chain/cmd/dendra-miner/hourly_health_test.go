package main

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
)

func TestHourlyChecksSpreadStartsAndJitterThePeriod(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DENDRA_SELFTEST_LOCK", filepath.Join(dir, "health.lock"))
	starts := make(map[time.Duration]string)
	jittered := false
	run := func(id string) []time.Duration {
		var times []time.Duration
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := time.Now()
			beat := func() {
				times = append(times, time.Since(start))
				if len(times) == 3 {
					cancel()
				}
			}
			opts := selftest.Options{ID: id, Keydir: dir, StatusPath: filepath.Join(dir, "status.json"), Only: map[string]bool{}}
			if err := runHourlyHealth(ctx, beat, &config.Settings{}, &config.Network{}, nil, &roleGate{},
				opts, nil, false, func(string) {}); err != nil {
				t.Fatal(err)
			}
		})
		return times
	}
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("miner-%d", i)
		times := run(id)
		again := run(id)
		if times[0] != 2*time.Minute || again[0] != 2*time.Minute {
			t.Errorf("%s first checks at %s and %s, want 2m", id, times[0], again[0])
		}
		start := times[1]
		if previous := starts[start]; previous != "" {
			t.Errorf("%s and %s run their second check together at %s", previous, id, start)
		}
		if again[1] != start {
			t.Errorf("%s has an unstable second check at %s", id, start)
		}
		starts[start] = id
		for i := 1; i < len(times); i++ {
			gap := times[i] - times[i-1]
			if gap < 54*time.Minute || gap > 66*time.Minute {
				t.Errorf("%s health checks were %s apart", id, gap)
			}
			jittered = jittered || (i > 1 && gap != time.Hour)
		}
	}
	if !jittered {
		t.Error("every check after the second ran exactly an hour later")
	}
}
