package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The /proc memory line reader, the bounded command read, and the names in a
// chain-down finding.

func TestVmKiBBoundaries(t *testing.T) {
	cases := []struct {
		status  string
		want    int64
		wantErr bool
	}{
		{"VmRSS:\t 0 kB\n", 0, false},
		{"VmRSS:\t 1 kB\n", 1, false},
		{"VmRSS:\t 123456789 kB\n", 123456789, false},
		{"VmRSS:\t5 kB", 5, false},
		{"x\nVmRSS:\t 9 kB\n", 9, false},
		{"VmRSS:\t 1 kB\nVmRSS:\t 2 kB\n", 1, false},
		{"VmRSS:\t -1 kB\n", 0, true},
		{"VmRSS:\t 12 mB\n", 0, true},
		{"VmRSS:\t 12\n", 0, true},
		{"VmRSS:\t 12 kB extra\n", 0, true},
		{"VmRSS:\t twelve kB\n", 0, true},
		{"VmSwap:\t 5 kB\n", 0, true},
		{"VmRSSX:\t 5 kB\n", 0, true},
	}
	for _, c := range cases {
		got, err := vmKiB(c.status, "VmRSS")
		if c.wantErr {
			if err == nil {
				t.Errorf("vmKiB(%q) was accepted", c.status)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("vmKiB(%q) = %d, %v; want %d", c.status, got, err, c.want)
		}
	}
}

func TestReadCmdWrapsAndTimesOut(t *testing.T) {
	f := newFixture(t)
	f.setConfig(map[string]string{setReadS: "1"})
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, err := f.app.readCmd(context.Background(), "docker", "ps", "-q")
	if err == nil || !strings.Contains(err.Error(), "docker ps") {
		t.Errorf("the error must name the command: %v", err)
	}
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("boom " + strings.Repeat("x", 300))
	}
	_, err = f.app.readCmd(context.Background(), "docker", "inspect", "abc")
	if err == nil || !strings.Contains(err.Error(), "docker inspect") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("the inner error must survive the wrap: %v", err)
	}
	if len(err.Error()) > 250 {
		t.Errorf("the inner error must be cut down: %d characters", len(err.Error()))
	}
}

func TestMemoryChainDownNamesTheService(t *testing.T) {
	f := newFixture(t)
	dockerFor(f, "", "")
	r := f.app.checkMemory(context.Background())
	if len(r.Findings) != 1 || r.Findings[0].Key != "chain-down" {
		t.Fatalf("no running container must fire chain-down: %+v", r)
	}
	contains(t, "text", r.Findings[0].Text, "service chain")
	contains(t, "text", r.Findings[0].Text, "project dendra")
	contains(t, "read", r.Findings[0].Read, "docker ps -a")
}

const accessMemoryPS = "docker ps -q --filter label=com.docker.compose.project=dendra-node --filter label=com.docker.compose.service=node"

func memoryPass(t *testing.T, f *fixture, wantCode, wantPosts int, what string) {
	t.Helper()
	if code := f.run(); code != wantCode || len(f.posted) != wantPosts {
		t.Fatalf("%s: exit %d (want %d), posts %d (want %d): %q", what, code, wantCode, len(f.posted), wantPosts, f.posted)
	}
	f.advance(time.Minute)
}

// A restart whose alert could not be delivered must still be posted on the next pass, with nothing else changed.
func TestProbeOKRestartRetriedAfterWebhookFailure(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	f.hookCode = 500
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 1, 0, "restart with webhook down")
	f.hookCode = 204
	memoryPass(t, f, 0, 1, "retry")
	contains(t, "retried restart", f.posted[0], "firing memory-restart-dendra-node/node")
	contains(t, "retried restart", f.posted[0], "dendra-node/node restarted")
	memoryPass(t, f, 0, 2, "resolution")
	contains(t, "resolution", f.posted[1], "resolved memory-restart-dendra-node/node")
	memoryPass(t, f, 0, 2, "quiet")
}

// The same retry when the evidence is only the counter going down on a baseline without an inode.
func TestProbeOKCounterResetRetried(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 5)
	if err := os.WriteFile(filepath.Join(f.dir, "memory-oom.json"), []byte(`{"memory-oom-kill-dendra-node/node":{"kills":5,"inode":0,"sequence":0}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(f.dir), []byte(`{"blocks":{"height":0,"moved_at":0,"seen":false},"unknown":{},"alerts":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 2)
	f.hookCode = 500
	memoryPass(t, f, 1, 0, "reset with webhook down")
	st, note, err := loadState(f.dir, f.clock)
	if got := st.memoryOOM["memory-oom-kill-dendra-node/node"].Kills; err != nil || note != "" || got != 5 {
		t.Errorf("undelivered reset changed the baseline to %d: note %q, error %v", got, note, err)
	}
	f.hookCode = 204
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 5)
	memoryPass(t, f, 0, 1, "counter caught up")
	contains(t, "rise after reset", f.posted[0], "oom_kill rose from 2 to 5")
}

// A voted upgrade: the node stops at the plan height, the new image starts in a new container.
// No OOM happened; the watch should not call it one.
func TestMainnetMemoryPlannedUpgrade(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	f.app.cfg.planHeight = 5000
	f.clock = time.Unix(1_000_000, 0)
	if err := os.WriteFile(statePath(f.dir), []byte(`{"blocks":{"height":5000,"moved_at":999000,"seen":true},"unknown":{},"alerts":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline at the halt")
	f.docker[accessMemoryPS] = ""
	memoryPass(t, f, 0, 0, "planned stop")
	contains(t, "paused", out.String(), "planned stop")
	f.docker[accessMemoryPS] = "upgraded\n"
	f.docker["docker inspect --format "+memoryInspectFormat+" upgraded"] = memoryInspect("upgraded", 4250, 0, false, nil)
	writeProcCgroup(t, f.app.procRoot, 4250, "upgraded")
	writeMemoryCgroup(t, f, "upgraded", 300<<20, 2688<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 0 {
		t.Fatalf("upgraded node: exit %d, posted %q", code, f.posted)
	}
	writeMemoryCgroup(t, f, "upgraded", 300<<20, 2688<<20, 1)
	memoryPass(t, f, 0, 1, "kill during the planned stop window")
	contains(t, "kill during the planned stop window", f.posted[0], "oom_kill rose from 0 to 1")
}

// A damaged state.json is set aside; the memory baselines next to it should still count.
func TestMainnetMemoryKeepsBaselineWithoutState(t *testing.T) {
	for _, how := range []string{"damaged", "removed"} {
		t.Run(how, func(t *testing.T) {
			f, out := mainnetMemoryFixture(t, "")
			writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 4)
			memoryPass(t, f, 0, 0, "baseline")
			if how == "damaged" {
				if err := os.WriteFile(statePath(f.dir), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(statePath(f.dir)); err != nil {
				t.Fatal(err)
			}
			writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 5)
			out.Reset()
			if code := f.app.cmdStatus(); code != 1 || len(f.posted) != 0 {
				t.Errorf("status after state loss: exit %d, posted %q", code, f.posted)
			}
			contains(t, "status", out.String(), "oom_kill rose from 4 to 5")
			if how == "damaged" {
				contains(t, "status", out.String(), "the next run sets it aside")
				if raw, err := os.ReadFile(statePath(f.dir)); err != nil || string(raw) != "{" {
					t.Fatalf("status changed damaged state: %q, %v", raw, err)
				}
			}
			memoryPass(t, f, 0, 1, "kill after state loss")
			contains(t, "alert", f.posted[0], "oom_kill rose from 4 to 5")
		})
	}
}

func TestMainnetMemoryNamesOOMWithUnreadableUsage(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	f.app.cfg.unknownN = 1
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	for i := 1; i <= 4; i++ {
		f.docker[accessMemoryInspect] = memoryInspect("access", 4242, i, true, []string{"GOMEMLIMIT=2600MiB"})
		if i == 1 {
			if code := f.app.cmdStatus(); code != 1 || len(f.posted) != 0 {
				t.Fatalf("status: exit %d, posted %q", code, f.posted)
			}
			contains(t, "status", out.String(), "normal garbage collection")
			contains(t, "status", out.String(), "Docker reported an OOM kill")
			contains(t, "board", out.String(), "Alerts firing: memory-oom-kill-dendra-node/node, memory-unreadable")
		}
		first := len(f.posted)
		memoryPass(t, f, 0, i+1, "restart with unreadable usage")
		contains(t, "restart", f.posted[first], "Docker reported an OOM kill")
		if i == 1 {
			contains(t, "usage", f.posted[i], "firing memory-unreadable")
			contains(t, "usage", f.posted[i], "normal garbage collection")
		}
	}
}

func TestStateRejectsUnshippedMemoryField(t *testing.T) {
	var st alertState
	err := decodeState([]byte(`{"memory_oom_kills":{"memory-oom-kill-dendra-node/node":4}}`), &st)
	if err == nil {
		t.Fatal("state.json accepted the unused memory_oom_kills field")
	}
	contains(t, "error", err.Error(), "unknown field")
}

// One kill of the main process seen while Docker restarts it, then running again: count the firing messages.
func TestMainnetMemoryReportsOneAlertPerKill(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	f.docker[accessMemoryInspect] = strings.Replace(memoryInspect("access", 0, 1, true, nil), "running", "restarting", 1)
	memoryPass(t, f, 0, 1, "restarting")
	dir := filepath.Join(f.app.cgroupRoot, "access")
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 0, 2, "recovery")
	contains(t, "down alert", f.posted[0], "firing chain-down")
	contains(t, "down alert", f.posted[0], "Docker reported an OOM kill")
	contains(t, "recovery", f.posted[1], "resolved chain-down")

	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 1)
	memoryPass(t, f, 0, 3, "new kill after recovery")
	contains(t, "new kill", f.posted[2], "oom_kill rose from 0 to 1")
}

func TestMainnetMemoryRetriesOOMAfterRecovery(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	f.hookCode = 500
	f.docker[accessMemoryInspect] = strings.Replace(memoryInspect("access", 0, 1, true, nil), "running", "restarting", 1)
	memoryPass(t, f, 1, 0, "webhook down during the kill")

	f.hookCode = 204
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 1, "recovery")
	contains(t, "first delivered alert", f.posted[0], "Docker reported an OOM kill")
}
