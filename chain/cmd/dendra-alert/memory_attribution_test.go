package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const memoryJournal = "journalctl -k --no-pager --output=json --output-fields=MESSAGE --since="

func kernelOOM(group string) string {
	message := "oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=test,mems_allowed=0," +
		"oom_memcg=/system.slice,task_memcg=/" + group + ",task=dendrad,pid=4242,uid=0"
	return fmt.Sprintf(`{"MESSAGE":%q}`, message) + "\n"
}

func r33Access(t *testing.T, f *fixture, parent int) {
	t.Helper()
	writeProcCgroup(t, f.app.procRoot, 4242, "system.slice/access")
	writeMemoryCgroup(t, f, "system.slice/access", 200<<20, 2688<<20, 0)
	writeParentKills(t, f, parent)
}

func r33Validator(t *testing.T, f *fixture) {
	t.Helper()
	writeProcCgroup(t, f.app.procRoot, 4243, "system.slice/validator")
	writeMemoryCgroup(t, f, "system.slice/validator", 200<<20, 2688<<20, 0)
}

func TestR33PlannedUpgradeUnrelatedOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline at the halt")
	f.docker[accessMemoryPS] = ""
	memoryPass(t, f, 0, 0, "planned stop")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	memoryPass(t, f, 0, 0, "planned stop, a kill elsewhere")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
	setMemoryPlanHeight(t, f, 5003)
	f.run()
	if len(f.posted) != 0 {
		t.Fatalf("planned upgrade posted %q", f.posted)
	}
}

func TestR33PlannedUpgradeUnrelatedOOMAtHalt(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline at the halt")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
	f.run()
	if len(f.posted) != 0 {
		t.Fatalf("planned upgrade posted %q", f.posted)
	}
}

func TestR33MaintenanceStopUnrelatedOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	f.docker[accessMemoryPS] = ""
	memoryPass(t, f, 0, 1, "operator stop")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	memoryPass(t, f, 0, 1, "still stopped, a kill elsewhere")
	memoryPass(t, f, 0, 1, "still stopped")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
	f.run()
	if got := namedOOMs(f.posted); got != 0 {
		t.Fatalf("maintenance restart named OOM %d times: %q", got, f.posted)
	}
}

func TestR33SameIntervalRestartUnrelatedOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 0, false, nil)
	f.docker[accessMemoryInspect] = withStartedAt(f.docker[accessMemoryInspect], "2026-12-13T10:00:00Z")
	f.run()
	if got := namedOOMs(f.posted); got != 0 {
		t.Fatalf("ordinary restart named OOM: %q", f.posted)
	}
}

func TestR33CaddyRestartUnrelatedOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=caddy.service\n")
	r33Access(t, f, 7)
	writeMemoryCgroup(t, f, "system.slice/caddy.service", 20<<20, 80<<20, 0)
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	recreateMemoryGroup(t, f, "system.slice/caddy.service", 0)
	f.run()
	if got := namedOOMs(f.posted); got != 0 {
		t.Fatalf("routine Caddy restart named OOM: %q", f.posted)
	}
}

func TestR33OneKillTwoRestarts(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node\n")
	r33Access(t, f, 7)
	r33Validator(t, f)
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/validator/job")
	recreateMemoryGroup(t, f, "system.slice/validator", 0)
	f.docker[validatorMemoryInspect] = memoryInspect("validator", 4243, 1, false, nil)
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	f.run()
	if got := namedOOMs(f.posted); got != 1 {
		t.Fatalf("one kill named OOM %d times: %q", got, f.posted)
	}
	posts := strings.Join(f.posted, "\n")
	contains(t, "validator kill", posts, "firing memory-oom-kill-dendra-validator/node")
	contains(t, "access restart", posts, "firing memory-restart-dendra-node/node")
}

func TestR33PlannedDownThenResumed(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	r33Access(t, f, 7)
	setMemoryPlanHeight(t, f, 4999)
	memoryPass(t, f, 0, 0, "baseline before the halt")
	setMemoryPlanHeight(t, f, 5000)
	f.docker[accessMemoryPS] = ""
	memoryPass(t, f, 0, 0, "planned stop")
	replaceMemoryContainer(t, f, accessMemoryPS, "fresh", "system.slice/fresh", false)
	setMemoryPlanHeight(t, f, 5003)
	memoryPass(t, f, 0, 0, "upgraded node after resumption")
	memoryPass(t, f, 0, 0, "quiet")
}

func TestR33ParentUnreadableBeforeKill(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	if err := os.Remove(filepath.Join(f.app.cgroupRoot, "system.slice/memory.events")); err != nil {
		t.Fatal(err)
	}
	memoryPass(t, f, 0, 0, "parent unreadable")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	f.run()
	if got := namedOOMs(f.posted); got != 1 {
		t.Fatalf("kill after one unreadable parent pass named %d times: %q", got, f.posted)
	}
}

func TestR33SameIntervalDockerRestartUnrelatedOOM(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	f.docker[accessMemoryInspect] = withStartedAt(memoryInspect("access", 4242, 0, false, nil), "2026-12-13T09:00:00Z")
	memoryPass(t, f, 0, 0, "baseline")
	writeParentKills(t, f, 8)
	f.docker[memoryJournal] = kernelOOM("system.slice/access-neighbor")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = withStartedAt(memoryInspect("access", 4242, 0, false, nil), "2026-12-13T09:03:00Z")
	f.run()
	if got := namedOOMs(f.posted); got != 0 {
		t.Fatalf("ordinary restart named OOM: %q", f.posted)
	}
}

func TestR33JournalUnreadableThenRecovered(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	f.app.cfg.unknownN = 1
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	f.docker[memoryJournal] = "ERR:kernel journal unavailable"
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 0, 1, "journal unavailable after the restart")
	contains(t, "read failure", f.posted[0], "firing memory-unreadable")
	f.docker[memoryJournal] = kernelOOM("system.slice/access")
	memoryPass(t, f, 0, 3, "journal readable again")
	contains(t, "attributed kill", f.posted[1], "firing memory-oom-kill-dendra-node/node")
	memoryPass(t, f, 0, 4, "resolution")
	memoryPass(t, f, 0, 4, "quiet")
}

func TestR33JournalOOMRetriedAfterWebhookFailure(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	f.hookCode = 500
	f.docker[memoryJournal] = kernelOOM("system.slice/access")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 1, 0, "kill, webhook down")
	f.hookCode = 204
	f.docker[memoryJournal] = "ERR:kernel journal unavailable"
	memoryPass(t, f, 0, 1, "retry with the saved evidence")
	contains(t, "attributed kill", f.posted[0], "firing memory-oom-kill-dendra-node/node")
	contains(t, "original evidence", f.posted[0], "kernel journal")
	memoryPass(t, f, 0, 2, "resolution")
	memoryPass(t, f, 0, 2, "quiet")
}

func TestR33ValidatorUnplannedRestart(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node\n")
	r33Access(t, f, 7)
	r33Validator(t, f)
	memoryPass(t, f, 0, 0, "baseline")
	recreateMemoryGroup(t, f, "system.slice/validator", 0)
	f.docker[validatorMemoryInspect] = memoryInspect("validator", 4243, 1, false, nil)
	memoryPass(t, f, 0, 1, "validator restart")
	contains(t, "unplanned restart", f.posted[0], "firing memory-restart-dendra-validator/node")
}

func TestR33NullMemoryBaselinesUseBackup(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 4)
	memoryPass(t, f, 0, 0, "baseline")
	if err := os.WriteFile(filepath.Join(f.dir, memoryStateFile), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, "access", 200<<20, 2688<<20, 5)
	memoryPass(t, f, 0, 1, "kill with a null primary baseline")
	contains(t, "backup", out.String(), "using the backup memory baselines")
	contains(t, "kill", f.posted[0], "oom_kill rose from 4 to 5")
}

func TestR33PlannedEventKeepsPlanOnDeliveryFailure(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	r33Access(t, f, 7)
	setMemoryPlanHeight(t, f, 4999)
	memoryPass(t, f, 0, 0, "baseline before the halt")
	setMemoryPlanHeight(t, f, 5000)
	f.hookCode = 500
	writeMemoryCgroup(t, f, "system.slice/access", 200<<20, 2688<<20, 1)
	memoryPass(t, f, 1, 0, "OOM at the halt, webhook down")
	st, _, err := loadState(f.dir, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	before := st.memoryOOM["memory-oom-kill-dendra-node/node"]
	if before.Plan == nil || before.Plan.Height != 5000 {
		t.Fatalf("planned halt lost after delivery failure: %+v", before.Plan)
	}
}

func TestR33LegacyParentEvidenceIsNotAttribution(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline")
	path := filepath.Join(f.dir, memoryStateFile)
	state, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sample := strings.Replace(string(state), `"kills": 0`, `"parent_oom":{"from":7,"to":8},"kills": 0`, 1)
	if sample == string(state) {
		t.Fatal("could not insert the legacy pending evidence")
	}
	if err := os.WriteFile(path, []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
	memoryPass(t, f, 0, 0, "ignore a pending legacy parent-only claim")
}

func TestR33RealOOMDuringPlannedHalt(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	seedMemoryPlan(t, f)
	r33Access(t, f, 7)
	memoryPass(t, f, 0, 0, "baseline at the halt")
	f.docker[memoryJournal] = kernelOOM("system.slice/access")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	memoryPass(t, f, 0, 1, "kill during the halt")
	contains(t, "kill", f.posted[0], "firing memory-oom-kill-dendra-node/node")
}

func TestRP1313RecreatedContainerOOM(t *testing.T) {
	for _, tc := range []struct {
		name, target, ps                       string
		planned, stopped, resumed, seenRunning bool
	}{
		{"planned stop then resumed", "dendra-node/node", accessMemoryPS, true, true, true, false},
		{"recreated at the halt", "dendra-node/node", accessMemoryPS, true, false, false, false},
		{"validator upgrade", "dendra-validator/node", validatorMemoryPS, true, true, true, false},
		{"unplanned recreation", "dendra-node/node", accessMemoryPS, false, false, false, false},
		{"already observed after upgrade", "dendra-node/node", accessMemoryPS, true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node\n")
			if tc.planned {
				seedMemoryPlan(t, f)
			}
			r33Access(t, f, 7)
			r33Validator(t, f)
			memoryPass(t, f, 0, 0, "baseline")
			if tc.stopped {
				f.docker[tc.ps] = ""
				memoryPass(t, f, 0, 0, "planned stop")
			}
			if tc.resumed {
				setMemoryPlanHeight(t, f, 5003)
			}
			const group = "system.slice/docker-fresh.scope"
			replaceMemoryContainer(t, f, tc.ps, "fresh", group, false)
			if tc.seenRunning {
				memoryPass(t, f, 0, 0, "new container running before the kill")
				recreateMemoryGroup(t, f, group, 0)
			}
			f.docker["docker inspect --format "+memoryInspectFormat+" fresh"] = memoryInspect("fresh", 4260, 1, false, nil)
			f.docker[memoryJournal] = kernelOOM(group)
			if code := f.run(); code != 0 || namedOOMs(f.posted) != 1 || len(f.posted) != 1 {
				t.Fatalf("expected one OOM alert, got exit %d and %q", code, f.posted)
			}
			contains(t, "alert key", f.posted[0], "firing memory-oom-kill-"+tc.target)
			contains(t, "evidence", f.posted[0], "The kernel journal reported an OOM kill in the watched cgroup.")
			f.advance(time.Minute)
			memoryPass(t, f, 0, 2, "resolution")
			memoryPass(t, f, 0, 2, "quiet")
		})
	}
}

type journalKill struct {
	at    int64
	group string
}

func fakeJournal(entries []journalKill, args []string) ([]byte, error) {
	var since, until int64 = 0, 1<<63 - 1
	for _, arg := range args {
		for _, bound := range []struct {
			flag string
			dest *int64
		}{{"--since=", &since}, {"--until=", &until}} {
			raw, ok := strings.CutPrefix(arg, bound.flag)
			if !ok {
				continue
			}
			seconds, ok := strings.CutPrefix(raw, "@")
			stamp, err := time.ParseDuration(seconds + "s")
			if !ok || err != nil {
				return nil, fmt.Errorf("invalid journal time %q", raw)
			}
			*bound.dest = stamp.Microseconds()
		}
	}
	var out strings.Builder
	for _, entry := range entries {
		if since <= entry.at && entry.at <= until {
			out.WriteString(kernelOOM(entry.group))
		}
	}
	return []byte(out.String()), nil
}

func TestRP1313JournalObservationWindow(t *testing.T) {
	const group = "/system.slice/docker-access.scope"
	const key = "memory-oom-kill-dendra-node/node"
	before := memoryBaseline{Container: "access", Group: group, Inode: 1, ObservedAt: 1_000_002}
	current := memoryBaseline{Container: "access", Group: group, Inode: 2, ObservedAt: 2_000_003}
	for _, tc := range []struct {
		name    string
		at      int64
		wantOOM bool
	}{
		{"before previous observation", before.ObservedAt - 1, false},
		{"at previous observation", before.ObservedAt, true},
		{"between observations", 1_500_000, true},
		{"at current observation", current.ObservedAt, true},
		{"after current observation", current.ObservedAt + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != "journalctl" {
					return nil, fmt.Errorf("unexpected command %q", name)
				}
				return fakeJournal([]journalKill{{tc.at, strings.TrimPrefix(group, "/")}}, args)
			}}
			baselines := map[string]memoryBaseline{key: before}
			event, err := a.memoryEvent(context.Background(), "dendra-node/node", key, current, 0, true, alertRecord{}, baselines)
			if err != nil || (event != nil && event.Key == key) != tc.wantOOM {
				t.Fatalf("expected OOM alert %t, got %+v and %v", tc.wantOOM, event, err)
			}
		})
	}
}

func memoryEventsQuery(since, until time.Time) string {
	return fmt.Sprintf("docker events --filter type=container --filter event=oom "+
		"--filter label=com.docker.compose.project=dendra-node --filter label=com.docker.compose.service=node "+
		"--since %s --until %s --format ", since.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano))
}

func TestIntermediateContainerOOM(t *testing.T) {
	for _, tc := range []struct {
		name, project, service, oneOff string
		planned, journalError          bool
		eventOffset                    time.Duration
		wantOOM                        int
	}{
		{"planned", "dendra-node", "node", "False", true, false, -time.Second, 1},
		{"unplanned", "dendra-node", "node", "False", false, false, -time.Second, 1},
		{"unreadable journal", "dendra-node", "node", "False", true, true, -time.Second, 1},
		{"another project", "dendra-validator", "node", "False", true, false, -time.Second, 0},
		{"another service", "dendra-node", "gate", "False", true, false, -time.Second, 0},
		{"after the sample", "dendra-node", "node", "False", true, false, time.Microsecond, 0},
		{"one-off container", "dendra-node", "node", "True", true, false, -time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "")
			if tc.planned {
				seedMemoryPlan(t, f)
			}
			r33Access(t, f, 0)
			since := f.clock
			memoryPass(t, f, 0, 0, "original container")
			if tc.planned {
				f.docker[accessMemoryPS] = ""
				memoryPass(t, f, 0, 0, "planned stop")
				setMemoryPlanHeight(t, f, 5003)
			}
			replaceMemoryContainer(t, f, accessMemoryPS, "fresh2", "system.slice/docker-fresh2.scope", false)
			f.docker[memoryJournal] = kernelOOM("system.slice/docker-fresh1.scope")
			if tc.journalError {
				f.docker[memoryJournal] = "ERR:kernel journal unavailable"
			}
			f.docker[memoryEventsQuery(since, f.clock)] = fmt.Sprintf(`{"project":%q,"service":%q,"oneOff":%q,"timeNano":%d}`,
				tc.project, tc.service, tc.oneOff, f.clock.Add(tc.eventOffset).UnixNano())
			if code := f.run(); code != 0 || namedOOMs(f.posted) != tc.wantOOM || len(f.posted) != tc.wantOOM {
				t.Fatalf("want %d OOM alerts, got exit %d and %q", tc.wantOOM, code, f.posted)
			}
			if tc.wantOOM > 0 {
				contains(t, "watched target", f.posted[0], "firing memory-oom-kill-dendra-node/node")
				contains(t, "Docker evidence", f.posted[0], "Docker reported an OOM kill.")
				memoryPass(t, f, 0, 2, "resolve the OOM")
				memoryPass(t, f, 0, 2, "no duplicate OOM")
			}
		})
	}
}

func TestIntermediateOOMAfterDockerEventsError(t *testing.T) {
	for _, tc := range []struct{ name, output string }{
		{"command failed", "ERR:docker events unavailable"},
		{"malformed output", "not json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "")
			f.app.cfg.unknownN = 1
			seedMemoryPlan(t, f)
			r33Access(t, f, 0)
			since := f.clock
			memoryPass(t, f, 0, 0, "original container")
			f.docker[accessMemoryPS] = ""
			memoryPass(t, f, 0, 0, "planned stop")
			setMemoryPlanHeight(t, f, 5003)
			replaceMemoryContainer(t, f, accessMemoryPS, "fresh2", "system.slice/docker-fresh2.scope", false)
			f.docker[memoryEventsQuery(since, f.clock)] = tc.output
			memoryPass(t, f, 0, 1, "unreadable Docker events")
			contains(t, "unreadable", f.posted[0], "firing memory-unreadable")

			f.docker[memoryEventsQuery(since, f.clock)] = fmt.Sprintf(`{"project":"dendra-node","service":"node","oneOff":"False","timeNano":%d}`,
				since.Add(30*time.Second).UnixNano())
			memoryPass(t, f, 0, 3, "Docker events readable again")
			contains(t, "recovered evidence", f.posted[1], "firing memory-oom-kill-dendra-node/node")
			contains(t, "Docker evidence", f.posted[1], "Docker reported an OOM kill.")
		})
	}
}

func TestDownOOMRestartCountReused(t *testing.T) {
	for _, tc := range []struct {
		name         string
		secondKill   bool
		restartCount int
	}{
		{"second kill with reused count", true, 1},
		{"one kill followed by a manual restart", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := mainnetMemoryFixture(t, "")
			r33Access(t, f, 0)
			start := f.clock.Add(-time.Minute).Format(time.RFC3339Nano)
			f.docker[accessMemoryInspect] = withStartedAt(memoryInspect("access", 4242, 0, false, nil), start)
			memoryPass(t, f, 0, 0, "original container")
			const group = "system.slice/access"
			entries := []journalKill{{f.clock.Add(-time.Second).UnixMicro(), group}}
			f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "journalctl" {
					return fakeJournal(entries, args)
				}
				return f.runDocker(ctx, name, args...)
			}
			f.docker[accessMemoryInspect] = dockerRestarting("access", 1)
			memoryPass(t, f, 0, 1, "first kill reported while restarting")
			if tc.secondKill {
				entries = append(entries, journalKill{f.clock.Add(-time.Second).UnixMicro(), group})
			}
			recreateMemoryGroup(t, f, group, 0)
			f.docker[accessMemoryInspect] = withStartedAt(memoryInspect("access", 4242, tc.restartCount, false, nil),
				f.clock.Add(-time.Second).Format(time.RFC3339Nano))
			memoryPass(t, f, 0, 3, "container running again")
			if tc.secondKill {
				contains(t, "second kill", f.posted[1], "firing memory-oom-kill-dendra-node/node")
			} else {
				contains(t, "manual restart", f.posted[1], "firing memory-restart-dendra-node/node")
			}
		})
	}
}

func TestMalformedJournalKeepsMemoryBaseline(t *testing.T) {
	f, _ := mainnetMemoryFixture(t, "")
	f.app.cfg.unknownN = 1
	r33Access(t, f, 0)
	memoryPass(t, f, 0, 0, "baseline")
	recreateMemoryGroup(t, f, "system.slice/access", 0)
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	f.docker[memoryJournal] = "unreadable journal"
	memoryPass(t, f, 0, 1, "invalid journal output")
	contains(t, "unreadable", f.posted[0], "firing memory-unreadable")
	f.docker[memoryJournal] = kernelOOM("system.slice/access")
	memoryPass(t, f, 0, 3, "journal readable again")
	contains(t, "recovered evidence", f.posted[1], "firing memory-oom-kill-dendra-node/node")
}
