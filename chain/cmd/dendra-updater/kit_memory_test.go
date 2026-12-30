package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func (w *controlFixture) memoryVisit(code int) {
	w.t.Helper()
	script := filepath.Join(w.repo, "deploy/mainnet-miner/memtest_run.py")
	cmd := exec.CommandContext(w.t.Context(), "python3", "-B", script, "--due", w.dir)
	cmd.Dir = w.dir
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
		w.t.Fatalf("memory visit gave %v, want exit %d\n%s", err, code, out)
	}
}

func TestKitMemoryInventory(t *testing.T) {
	w := kitHost(t, "memtest.py", "memtest_run.py")
	writeTree(t, w.repo, "1", "fixture\n")
	const report = "dendra-miner.conf.hardware/report"
	if err := os.MkdirAll(filepath.Join(w.dir, report), 0700); err != nil {
		t.Fatal(err)
	}
	const pinned = "GPU-00000000-0000-0000-0000-000000000001"
	const other = "GPU-00000000-0000-0000-0000-000000000002,0,0,120,TCC,Disabled\n"
	w.write(".env", w.read(".env")+"DENDRA_GPU_UUID="+pinned+"\n")
	w.write("docker", `#!/bin/sh
case "$1" in
	ps) cat id ;;
	top)
		echo check >> checks
		echo PID
		;;
	*) echo "$@" >> unexpected ;;
esac
`)
	w.write("id", strings.Repeat("a", 64)+"\n")
	w.write("nvidia-smi", `#!/bin/sh
case "$1" in
	pmon) echo "$@" >> unexpected ;;
	*) cat inventory ;;
esac
`)
	if err := os.Chmod(filepath.Join(w.dir, "nvidia-smi"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rows, unread string
		count        int
	}{
		{other + pinned + ",1,0,100,TCC,Enabled\n", "", 1},
		{other, "", 0},
		{"unavailable\n", "no_toolkit", 0},
		{other + pinned + ",2,0,100,TCC,Disabled\n", "", 1},
	} {
		w.write("inventory", tc.rows)
		w.memoryVisit(0)
		var got struct {
			Unread  string
			Results map[string]struct{ State, Reason string }
		}
		raw := w.read(report + "/result.json")
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Results == nil {
			t.Fatalf("unreadable memory report %q (%v)", raw, err)
		}
		if got.Unread != tc.unread || len(got.Results) != tc.count || strings.Contains(raw, "GPU-") {
			t.Errorf("inventory %q produced %s", tc.rows, raw)
		}
		for _, r := range got.Results {
			if r.State != "not_read" || r.Reason != "busy" {
				t.Errorf("card serving a display gave %+v", r)
			}
		}
	}
	if got := w.read("checks"); got != "check\n" {
		t.Errorf("the returning card should keep its retry delay, got %q", got)
	}
	if calls := w.read("unexpected"); calls != "" {
		t.Errorf("a busy or missing card reached the worker checks\n%s", calls)
	}
}

func TestKitMemoryWindow(t *testing.T) {
	w := kitHost(t, "memtest.py", "memtest_run.py")
	writeTree(t, w.repo, "1", "fixture\n")
	engine := strings.Repeat("a", 64)
	miner := strings.Repeat("b", 64)
	window := `{"containers":{"ollama":"` + engine + `","miner":"` + miner + `"},` +
		`"policies":{"ollama":"always","miner":"unless-stopped"},"worker":"test-worker"}`
	w.write(".kit-update.pending", "busy")
	w.write("memtest.window", window)
	w.write("engine", engine)
	w.write("docker", `#!/bin/sh
case "$*" in
	*"service=ollama") cat engine ;;
	*"service=miner") cat miner ;;
	*"memory-check=1") exit 0 ;;
	*) echo "$*" >> actions ;;
esac
`)
	w.write("actions", "")
	w.write("miner", strings.Repeat("c", 64))
	w.memoryVisit(3)
	if w.read("actions") != "" || w.read("memtest.window") != window {
		t.Fatal("a replacement miner was started or its pending recovery was lost")
	}
	w.write("miner", miner)
	w.memoryVisit(0)
	want := "start " + engine + " " + miner + "\nupdate --restart=always " + engine + "\n" +
		"update --restart=unless-stopped " + miner + "\n"
	if got := w.read("actions"); got != want {
		t.Errorf("recovery ran %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "memtest.window")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("successful recovery left a pending memory check")
	}
}
