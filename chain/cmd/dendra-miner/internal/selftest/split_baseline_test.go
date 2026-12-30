package selftest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSplitQuickLeavesCountersAlone(t *testing.T) {
	now := time.Now()
	jm := map[string]any{"at": now.Unix(), "gate": "open", "unloads": 0, "oom_seen": 1}
	path := filepath.Join(t.TempDir(), "baseline.json")
	doc := writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})
	c := newCtx(Options{StatusPath: doc, Quick: true}, Env{BaselineEnv: path}, time.Now)
	if got := c12JudgeMemory(context.Background(), c); got.State != KO {
		t.Fatal(got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("quick check changed the baseline", err)
	}
}
