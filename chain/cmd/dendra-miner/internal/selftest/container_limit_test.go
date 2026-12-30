package selftest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestC12ContainerLimit(t *testing.T) {
	now := time.Now()
	jm := map[string]any{"at": now.Unix(), "gate": "closed", "footprint_mb": 18000, "footprint_source": "declared", "unloads": 0, "oom_seen": 0}
	env := Env{"DENDRA_MINER_JUDGE": "1", "DENDRA_JUDGE_MEMORY": "14000m", BaselineEnv: filepath.Join(t.TempDir(), "baseline")}
	c := newCtx(Options{StatusPath: writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})}, env, time.Now)
	c.setStatus(nil, 11)
	r := c12JudgeMemory(context.Background(), c)
	if r.State != KO || !strings.Contains(r.Measured, "14000 MiB") || !strings.Contains(r.Measured, "18000 MiB") {
		t.Fatalf("%+v", r)
	}
}

// Outside Compose, the watcher reports malformed legacy settings through the
// heartbeat. A word in the old numeric field alone is no measured ceiling.
func TestC12LegacyLimit(t *testing.T) {
	now := time.Now()
	jm := map[string]any{"at": now.Unix(), "gate": "closed", "footprint_mb": 1000, "footprint_source": "engine", "unloads": 0, "oom_seen": 0}
	env := Env{"DENDRA_MINER_JUDGE": "1", "DENDRA_JUDGE_MEM_LIMIT_MB": "5e2", BaselineEnv: filepath.Join(t.TempDir(), "baseline")}
	for _, profile := range []string{"", "500m"} {
		env["DENDRA_JUDGE_MEMORY"] = profile
		c := newCtx(Options{StatusPath: writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})}, env, time.Now)
		c.setStatus(nil, 11)
		r := c12JudgeMemory(context.Background(), c)
		if profile == "" && r.State != OK || profile != "" && (r.State != KO || !strings.Contains(r.Measured, "5e2")) {
			t.Fatalf("profile %q: %+v", profile, r)
		}
	}
}
