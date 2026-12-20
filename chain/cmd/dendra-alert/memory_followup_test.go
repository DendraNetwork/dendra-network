package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validatorMemoryPS = "docker ps -q --filter label=com.docker.compose.project=dendra-validator --filter label=com.docker.compose.service=node"
const validatorMemoryInspect = "docker inspect --format " + memoryInspectFormat + " validator"
const caddyStarted = "systemctl show --property=ActiveEnterTimestampMonotonic --value caddy.service"

func writeParentKills(t *testing.T, f *fixture, kills int) {
	t.Helper()
	dir := filepath.Join(f.app.cgroupRoot, "system.slice")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]int{"memory.events": kills, "memory.events.local": 0} {
		if err := os.WriteFile(filepath.Join(dir, name), fmt.Appendf(nil, "oom_kill %d\n", value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func recreateMemoryGroup(t *testing.T, f *fixture, group string, kills int64) {
	t.Helper()
	dir := filepath.Join(f.app.cgroupRoot, group)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, group, 200<<20, 2688<<20, kills)
}

func replaceMemoryContainer(t *testing.T, f *fixture, ps, id, group string, oom bool) {
	t.Helper()
	f.docker[ps] = id
	f.docker["docker inspect --format "+memoryInspectFormat+" "+id] = memoryInspect(id, 4260, 0, oom, nil)
	writeProcCgroup(t, f.app.procRoot, 4260, group)
	writeMemoryCgroup(t, f, group, 200<<20, 2688<<20, 0)
}

func dockerRestarting(id string, restarts int) string {
	return strings.Replace(memoryInspect(id, 0, restarts, true, nil), "running", "restarting", 1)
}

func namedOOMs(posts []string) int {
	count := 0
	for _, p := range posts {
		if (strings.HasPrefix(p, "[dendra-alert] firing ") || strings.HasPrefix(p, "[dendra-alert] changed ")) &&
			(strings.Contains(p, "OOM") || strings.Contains(p, "oom_kill rose")) {
			count++
		}
	}
	return count
}

func TestR22RealOOMRestartFlagReset(t *testing.T) {
	for _, tc := range []struct {
		name, target, group, inspect string
		pid                          int
	}{
		{"restart count", "dendra-node/node", "access", accessMemoryInspect, 4242},
		{"new container", "dendra-node/node", "access", accessMemoryInspect, 4242},
		{"new start time", "dendra-node/node", "access", accessMemoryInspect, 4242},
		{"validator", "dendra-validator/node", "validator", validatorMemoryInspect, 4243},
		{"caddy", "caddy.service", "caddy.service", "", 0},
		{"caddy start time", "caddy.service", "caddy.service", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node caddy.service\n")
			writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
			writeMemoryCgroup(t, f, "validator", 200<<20, 2688<<20, 0)
			group := "system.slice/" + tc.group
			if tc.pid != 0 {
				writeProcCgroup(t, f.app.procRoot, tc.pid, group)
			}
			if tc.name == "new start time" {
				f.docker[tc.inspect] = withStartedAt(memoryInspect(tc.group, tc.pid, 0, false, nil), "2026-10-24T05:30:00Z")
			}
			f.docker[caddyStarted] = "1000\n"
			writeMemoryCgroup(t, f, "system.slice/caddy.service", 200<<20, 2688<<20, 0)
			writeMemoryCgroup(t, f, group, 200<<20, 2688<<20, 0)
			writeParentKills(t, f, 7)
			since := fmt.Sprintf("%s@%d.000000", memoryJournal, f.clock.Unix())
			memoryPass(t, f, 0, 0, "baseline")

			f.docker[since] = kernelOOM(group)
			writeParentKills(t, f, 8)
			switch tc.name {
			case "new container":
				replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
			case "new start time":
				f.docker[tc.inspect] = withStartedAt(memoryInspect(tc.group, tc.pid, 0, false, nil), "2026-10-24T06:00:00Z")
			case "caddy start time":
				f.docker[caddyStarted] = "2000\n"
			case "caddy":
				recreateMemoryGroup(t, f, group, 0)
			default:
				recreateMemoryGroup(t, f, group, 0)
				f.docker[tc.inspect] = memoryInspect(tc.group, tc.pid, 1, false, nil)
			}
			memoryPass(t, f, 0, 1, "restart after a kill")
			contains(t, "alert key", f.posted[0], "firing memory-oom-kill-"+tc.target)
			contains(t, "attributed evidence", f.posted[0], "The kernel journal reported an OOM kill in the watched cgroup.")
			contains(t, "OOM named", f.posted[0], "OOM")
			if strings.Contains(f.posted[0], "oom_kill 0") {
				t.Fatalf("alert shows the fresh cgroup counter: %q", f.posted[0])
			}
			memoryPass(t, f, 0, 2, "resolution")
			memoryPass(t, f, 0, 2, "quiet")
		})
	}
}

func withStartedAt(inspect, started string) string {
	return strings.TrimSuffix(inspect, "}") + fmt.Sprintf(`,"StartedAt":%q}`, started)
}

func TestR22ParentKillNeedsSameIntervalRestart(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeProcCgroup(t, f.app.procRoot, 4242, "system.slice/access")
	writeMemoryCgroup(t, f, "system.slice/access", 200<<20, 2688<<20, 0)
	writeParentKills(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	memoryPass(t, f, 0, 0, "a kill elsewhere in the slice")
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 0, 1, "a later restart")
	contains(t, "restart", f.posted[0], "firing memory-restart-dendra-node/node")
}

func seedMemoryPlan(t *testing.T, f *fixture) {
	t.Helper()
	f.app.cfg.planHeight = 5000
	f.clock = time.Unix(1_000_000, 0)
	setMemoryPlanHeight(t, f, 5000)
}

func setMemoryPlanHeight(t *testing.T, f *fixture, height int) {
	t.Helper()
	st, _, err := loadState(f.dir, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	st.Blocks = blockState{Seen: true, Height: int64(height), MovedAt: f.clock.Unix()}
	if err := writeStateFile(statePath(f.dir), st); err != nil {
		t.Fatal(err)
	}
}

func TestR22PlannedUpgradeChainResumed(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline at the halt")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "fresh", false)
	setMemoryPlanHeight(t, f, 5003)
	memoryPass(t, f, 0, 0, "first observation after resumption")
	f.docker["docker inspect --format "+memoryInspectFormat+" fresh"] = memoryInspect("fresh", 4260, 1, false, nil)
	memoryPass(t, f, 0, 1, "a later unplanned restart")
	contains(t, "restart", f.posted[0], "firing memory-restart-dendra-node/node")
}

func TestR22CaddyRestart(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=caddy.service\n")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	writeMemoryCgroup(t, f, "system.slice/caddy.service", 200<<20, 2688<<20, 0)
	writeParentKills(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	recreateMemoryGroup(t, f, "system.slice/caddy.service", 0)
	memoryPass(t, f, 0, 0, "routine restart")
}

func TestR22OOMDownThenRecreate(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy checkpoint=%t", legacy), func(t *testing.T) {
			testOOMDownThenRecreate(t, legacy)
		})
	}
}

func testOOMDownThenRecreate(t *testing.T, legacy bool) {
	t.Helper()
	f, _ := mainnetMemoryFixture(t, "")
	writeProcCgroup(t, f.app.procRoot, 4242, "system.slice/access")
	writeMemoryCgroup(t, f, "system.slice/access", 200<<20, 2688<<20, 0)
	writeParentKills(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	f.docker[accessMemoryInspect] = dockerRestarting("access", 1)
	memoryPass(t, f, 0, 1, "down with OOM")
	if legacy {
		st, _, err := loadState(f.dir, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		key := "memory-oom-kill-dendra-node/node"
		sample := st.memoryOOM[key]
		sample.DownDelivered = ""
		st.memoryOOM[key] = sample
		if err := saveState(f.dir, st); err != nil {
			t.Fatal(err)
		}
	}
	f.docker[accessMemoryPS] = ""
	memoryPass(t, f, 0, 2, "down without the old container")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
	f.run()
	if got := namedOOMs(f.posted); got != 1 {
		t.Fatalf("one kill named OOM %d times: %q", got, f.posted)
	}
}

func TestR22StateLostAfterDownOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	f.docker[accessMemoryInspect] = dockerRestarting("access", 1)
	memoryPass(t, f, 0, 1, "down with OOM")
	if err := os.Remove(statePath(f.dir)); err != nil {
		t.Fatal(err)
	}
	recreateMemoryGroup(t, f, "access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, true, nil)
	memoryPass(t, f, 0, 1, "recovery after state loss")
}

func TestR22DamagedMemoryFile(t *testing.T) {
	for _, how := range []string{"damaged", "unreadable"} {
		t.Run(how, func(t *testing.T) {
			f, out := mainnetMemoryFixture(t, "")
			writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 4)
			memoryPass(t, f, 0, 0, "baseline")
			p := filepath.Join(f.dir, memoryStateFile)
			if how == "damaged" {
				if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				// A symlink loop is unreadable even when the suite runs as root.
				if err := os.Symlink(memoryStateFile, p); err != nil {
					t.Fatal(err)
				}
			}
			writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 5)
			out.Reset()
			memoryPass(t, f, 0, 1, "kill with a broken memory file")
			contains(t, "restored baseline", f.posted[0], "oom_kill rose from 4 to 5")
			contains(t, "recovery note", out.String(), "using the backup memory baselines")
			memoryPass(t, f, 0, 2, "resolution")
			if _, note, err := loadState(f.dir, f.clock); note != "" || err != nil {
				t.Fatalf("memory file was not repaired: %q, %v", note, err)
			}
		})
	}
}

func TestR22ValidatorPlannedUpgrade(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node\n")
	seedMemoryPlan(t, f)
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	writeMemoryCgroup(t, f, "validator", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	f.docker[validatorMemoryPS] = ""
	memoryPass(t, f, 0, 0, "planned validator stop")
	contains(t, "pause", out.String(), "memory-dendra-validator/node: planned stop")
	f.docker[validatorMemoryPS] = "validator"
	f.docker[validatorMemoryInspect] = dockerRestarting("validator", 1)
	memoryPass(t, f, 0, 1, "OOM overrides the planned stop")
	contains(t, "down", f.posted[0], "firing chain-down-dendra-validator/node")
	contains(t, "OOM", f.posted[0], "Docker reported an OOM kill")
}

func TestR22CrashLoopOneMessagePerKill(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	for n := 1; n <= 3; n++ {
		f.docker[accessMemoryInspect] = dockerRestarting("access", n)
		memoryPass(t, f, 0, n, "down with another OOM")
	}
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 4, true, nil)
	memoryPass(t, f, 0, 5, "a distinct kill first seen while running")
	if got := namedOOMs(f.posted); got != 4 {
		t.Fatalf("four kills named OOM %d times: %q", got, f.posted)
	}
}

func TestR22OOMAfterDownCounterChanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recreate bool
		kills    int64
	}{
		{"same cgroup one kill", false, 1},
		{"same cgroup two kills", false, 2},
		{"new cgroup one kill", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "")
			writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
			memoryPass(t, f, 0, 0, "baseline")
			f.docker[accessMemoryInspect] = dockerRestarting("access", 1)
			memoryPass(t, f, 0, 1, "down with OOM")
			if tc.recreate {
				recreateMemoryGroup(t, f, "access", tc.kills)
			} else {
				writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, tc.kills)
			}
			f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
			want := 2
			if !tc.recreate && tc.kills == 1 {
				want = 1
			}
			f.run()
			if got := namedOOMs(f.posted); got != want {
				t.Fatalf("named %d OOMs, want %d: %q", got, want, f.posted)
			}
		})
	}
}

func TestR22UnreadableOOMCounterKeepsBaseline(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	f.app.cfg.unknownN = 1
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 4)
	memoryPass(t, f, 0, 0, "baseline")
	if err := os.Remove(filepath.Join(f.app.cgroupRoot, "access", "memory.events")); err != nil {
		t.Fatal(err)
	}
	memoryPass(t, f, 0, 1, "only oom_kill is unreadable")
	contains(t, "unreadable", f.posted[0], "firing memory-unreadable")
	contains(t, "counter path", f.posted[0], "memory.events")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 5)
	memoryPass(t, f, 0, 3, "readable again")
	contains(t, "baseline intact", strings.Join(f.posted[1:], "\n"), "oom_kill rose from 4 to 5")
}

func TestR22RestartsChangeWhileAlertOpen(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	for n := 1; n <= 2; n++ {
		f.docker[accessMemoryInspect] = memoryInspect("access", 4242, n, false, []string{"GOMEMLIMIT=2600MiB"})
		memoryPass(t, f, 0, n, "another restart with an unreadable threshold")
	}
	contains(t, "distinct restart", f.posted[1], "changed memory-restart-dendra-node/node")
}

func TestR22RunningOOMPendingThroughRecreation(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	f.hookCode = 500
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, true, nil)
	memoryPass(t, f, 1, 0, "running OOM with unavailable webhook")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "fresh", false)
	f.hookCode = 204
	memoryPass(t, f, 0, 1, "replacement after undelivered OOM")
	contains(t, "retried event", f.posted[0], "firing memory-oom-kill-dendra-node/node")
	contains(t, "original evidence", f.posted[0], "Docker reported an OOM kill")
}

func TestR22DockerOOMFlagOnNewContainer(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 0, true, nil)
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 0)
	memoryPass(t, f, 0, 1, "first kill")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "fresh", true)
	memoryPass(t, f, 0, 2, "different container also killed")
	contains(t, "distinct OOM", f.posted[1], "changed memory-oom-kill-dendra-node/node")
}

func TestR22RejectsInvalidExtraMemoryTarget(t *testing.T) {
	home := t.TempDir()
	_, err := loadConfig(func(k string) string {
		switch k {
		case "HOME":
			return home
		case setExtraMemory:
			return "../caddy.service"
		}
		return ""
	})
	if err == nil {
		t.Fatal("invalid memory target accepted")
	}
	contains(t, "configuration error", err.Error(), setExtraMemory)
}
