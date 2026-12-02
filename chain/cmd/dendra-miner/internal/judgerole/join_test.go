package judgerole

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The three blocks of deploy/join.sh that decide the judge seat of a miner without --judge or --no-judge, found by
// their exact anchors (a block that moved or changed fails loudly) and run in the order join.sh runs them.
const (
	seatAnchor    = `if [ "$ROLE" = miner ] && [ "$JUDGE" != 1 ] && [ "$NO_JUDGE" != 1 ]; then`
	floorAnchor   = `  if [ "$ROLE" = miner ] && { [ "${ENGINE:-}" = cpu-judge ] || { [ "$JUDGE" = 1 ] && [ "$HW_CAN_JUDGE" = true ]; }; }; then`
	surveyAnchor  = `  if [ "$HW_CAN_JUDGE" = true ] || [ "${ENGINE:-}" = cpu-judge ]; then`
	firstAnchor   = `  [ "$(_kit_env_val DENDRA_MINER_JUDGE)" = 1 ] && first=0`
	envValPrefix  = `_kit_env_val(){ `
	joinSeatLabel = "deploy/join.sh"
)

// joinHarness builds the bash script that runs the extracted blocks with say, warn and the two model notes stubbed.
func joinHarness(t *testing.T, root string) string {
	t.Helper()
	lines := readScript(t, root, "deploy/join.sh")
	var b strings.Builder
	b.WriteString(`set -u
say(){ printf 'say: %s\n' "$*"; }
warn(){ printf 'warn: %s\n' "$*"; }
_pick_judge_model(){ printf 'judge-model'; }
judge_model_size_note(){ printf '19 GB'; }
`)
	b.WriteString(extractFunction(t, lines, envValPrefix))
	b.WriteString("blk_seat(){\n" + extractBlock(t, lines, seatAnchor) + "}\n")
	b.WriteString("blk_floor(){\n  local droot jfree jfloor jpath\n" + extractBlock(t, lines, floorAnchor) + "}\n")
	b.WriteString("blk_survey(){\n  local first=1\n" + extractLine(t, lines, firstAnchor) + extractBlock(t, lines, surveyAnchor) + "}\n")
	b.WriteString(`ROLE=miner; ENGINE=gpu; JUDGE=0; NO_JUDGE=0; JUDGE_DEFAULTED=0
HW_CAN_JUDGE="$CASE_GATE"; JS_MODE="$CASE_SURVEY"; why="the survey's reason"
blk_seat; blk_floor; blk_survey
echo "JUDGE=$JUDGE"
`)
	return b.String()
}

type joinCase struct {
	gate   Gate
	record Record // absent, off, on: the kit's .env
	disk   *int64 // nil: df gives nothing
	survey Survey
	floor  string // DENDRA_MIN_DISK_GB_JUDGE ("" unset)
	wsl    bool
}

// joinRun is the outcome of the blocks of join.sh on one case: the final `JUDGE`, the demotion join.sh says it made
// (its own words), and the path df was asked about.
type joinRun struct {
	judge   int
	cause   string // "", "gate-unknown", "gate-false", "disk-unread", "disk-below", "survey-unread", "survey-impossible"
	dfPaths []string
	out     string
}

// causes are the words join.sh says when it takes the seat back, and what each is: a reading that says no, or a
// reading that is missing. The bench reads the cause from join.sh itself, so that the classification of the Go
// decision is not the Go decision restated.
var joinCauses = []struct{ words, cause string }{
	{"whether this machine can judge is unknown", "gate-unknown"},
	{"this machine cannot judge", "gate-false"},
	{"Free disk where the judge model lands was not measured", "disk-unread"},
	{"is below the judge floor of", "disk-below"},
	{"The survey could not read the memory of this machine", "survey-unread"},
	{"There is no room for the judge model on this machine as measured", "survey-impossible"},
}

func runJoin(t *testing.T, bash, script string, c joinCase) joinRun {
	t.Helper()
	dir := t.TempDir()
	bin, kit, droot, mount := filepath.Join(dir, "bin"), filepath.Join(dir, "kit"), filepath.Join(dir, "dockerroot"), filepath.Join(dir, "winhost")
	for _, d := range []string{bin, kit, droot, mount} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realGrep, err := exec.LookPath("grep")
	if err != nil {
		t.Fatal(err)
	}
	// The machine is told WSL or not by /proc/version, which the bench cannot change: grep is answered for that one
	// question, and runs for everything else.
	writeTool(t, bin, "grep", `if [ "$1" = -qi ] && [ "$2" = microsoft ] && [ "$3" = /proc/version ]; then [ "$FAKE_WSL" = 1 ]; exit; fi
exec `+realGrep+` "$@"
`)
	log := filepath.Join(dir, "df.log")
	writeTool(t, bin, "df", `echo "$*" >> "$FAKE_DF_LOG"
[ -z "$FAKE_DF" ] && exit 1
printf 'Avail\n%sG\n' "$FAKE_DF"
`)
	writeTool(t, bin, "docker", `if [ "$1" = info ]; then echo "$FAKE_DOCKER_ROOT"; exit 0; fi
exit 1
`)
	switch c.record {
	case RecordOn:
		if err := os.WriteFile(filepath.Join(kit, ".env"), []byte("OTHER=1\nDENDRA_MINER_JUDGE=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	case RecordOff:
		if err := os.WriteFile(filepath.Join(kit, ".env"), []byte("OTHER=1\nDENDRA_MINER_JUDGE=0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{pathWith(bin), "MINER_KIT=" + kit, "CASE_GATE=" + string(c.gate), "CASE_SURVEY=" + string(c.survey),
		"FAKE_DF_LOG=" + log, "FAKE_DOCKER_ROOT=" + droot, "DENDRA_WSL_HOST_MOUNT=" + mount, "FAKE_WSL=0"}
	if c.wsl {
		env[len(env)-1] = "FAKE_WSL=1"
	}
	if c.disk != nil {
		env = append(env, fmt.Sprintf("FAKE_DF=%d", *c.disk))
	} else {
		env = append(env, "FAKE_DF=")
	}
	if c.floor != "" {
		env = append(env, "DENDRA_MIN_DISK_GB_JUDGE="+c.floor)
	}
	out, errs, code := runBash(t, bash, script, env)
	if code != 0 || errs != "" {
		t.Fatalf("the blocks of join.sh did not run cleanly (exit %d): %s\n%s", code, errs, out)
	}
	run := joinRun{judge: -1, out: out}
	for _, l := range strings.Split(out, "\n") {
		switch l {
		case "JUDGE=1":
			run.judge = 1
		case "JUDGE=0":
			run.judge = 0
		}
		if strings.HasPrefix(l, "say: ") && strings.Contains(l, "judge: none") {
			for _, k := range joinCauses {
				if strings.Contains(l, k.words) && run.cause == "" {
					run.cause = k.cause
				}
			}
		}
	}
	if b, err := os.ReadFile(log); err == nil {
		run.dfPaths = strings.Fields(strings.ReplaceAll(string(b), "-BG --output=avail ", ""))
	}
	if run.judge < 0 {
		t.Fatalf("the blocks of join.sh printed no judge setting:\n%s", out)
	}
	return run
}

// expectFromJoin is the answer the Go decision owes for what join.sh did: JUDGE=1 is on; JUDGE=0 is off when a
// reading says no, unread when a reading is missing. A JUDGE=0 whose words the bench does not know is a failure.
func expectFromJoin(t *testing.T, r joinRun) Role {
	t.Helper()
	if r.judge == 1 {
		return On
	}
	switch r.cause {
	case "gate-unknown", "disk-unread", "survey-unread":
		return Unread
	case "gate-false", "disk-below", "survey-impossible":
		return Off
	}
	t.Fatalf("join.sh took the seat back in words this bench does not know:\n%s", r.out)
	return ""
}

func TestDecideAgreesWithJoinSh(t *testing.T) {
	bash := needBash(t)
	root := repoRoot(t)
	script := joinHarness(t, root)
	cases, mismatches := 0, 0
	for _, floor := range []string{"", "50"} {
		floorN := int64(DefaultFloorGB)
		if floor == "50" {
			floorN = 50
		}
		for _, gate := range []Gate{GateTrue, GateFalse, GateUnknown} {
			for _, rec := range []Record{RecordAbsent, RecordOff, RecordOn} {
				for _, disk := range []*int64{nil, ptr(floorN - 1), ptr(floorN), ptr(floorN + 10)} {
					for _, survey := range []Survey{SurveyResident, SurveyOnDemand, SurveyImpossible, SurveyUnknown} {
						c := joinCase{gate: gate, record: rec, disk: disk, survey: survey, floor: floor}
						run := runJoin(t, bash, script, c)
						want := expectFromJoin(t, run)
						floorV := floorN
						got, why := Decide(Input{Gate: gate, Record: rec, DiskGB: disk, FloorGB: &floorV, Survey: survey})
						cases++
						if got != want {
							mismatches++
							t.Errorf("%s: gate %s, record %s, disk %s, floor %d, survey %s: join.sh JUDGE=%d (%s), Go %s (%s), want %s",
								joinSeatLabel, gate, rec, show(disk), floorN, survey, run.judge, run.cause, got, why, want)
						}
						if (run.judge == 1) != (got == On) {
							t.Errorf("JUDGE=%d against Go %s: on is JUDGE=1 and nothing else", run.judge, got)
						}
					}
				}
			}
		}
	}
	if cases != 2*3*3*4*4 {
		t.Fatalf("the matrix ran %d cases", cases)
	}
	t.Logf("%d cases against join.sh, %d mismatches", cases, mismatches)
}

// Where the disk is read: the Windows drive under WSL (DENDRA_WSL_HOST_MOUNT), Docker's data root elsewhere. The
// Go port reads neither (the container reads its model volume), so this pins what the shipped block reads and that
// both routes reach the same decision, which is what the port stands on.
func TestDecideAgreesWithJoinShOnBothDiskRoutes(t *testing.T) {
	bash := needBash(t)
	script := joinHarness(t, repoRoot(t))
	for _, wsl := range []bool{true, false} {
		for _, disk := range []*int64{nil, ptr(31), ptr(32), ptr(60)} {
			c := joinCase{gate: GateTrue, record: RecordAbsent, disk: disk, survey: SurveyOnDemand, wsl: wsl}
			run := runJoin(t, bash, script, c)
			if len(run.dfPaths) != 1 {
				t.Fatalf("wsl %v: df was asked %v, once expected", wsl, run.dfPaths)
			}
			want := "dockerroot"
			if wsl {
				want = "winhost"
			}
			if filepath.Base(run.dfPaths[0]) != want {
				t.Fatalf("wsl %v: df was asked about %s, expected the %s directory", wsl, run.dfPaths[0], want)
			}
			floor := int64(DefaultFloorGB)
			if got, _ := Decide(Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: disk, FloorGB: &floor, Survey: SurveyOnDemand}); got != expectFromJoin(t, run) {
				t.Fatalf("wsl %v, disk %s: join.sh %v, Go %s", wsl, show(disk), run.cause, got)
			}
		}
	}
}

// DENDRA_MIN_DISK_GB_JUDGE is what the shipped block reads; the Go floor reads the same variable and default.
func TestFloorGBReadsWhatJoinShReads(t *testing.T) {
	lines := readScript(t, repoRoot(t), "deploy/join.sh")
	block := extractBlock(t, lines, floorAnchor)
	if !strings.Contains(block, `jfloor="${DENDRA_MIN_DISK_GB_JUDGE:-32}"`) {
		t.Fatal("join.sh no longer reads its judge floor as ${DENDRA_MIN_DISK_GB_JUDGE:-32}")
	}
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if f := FloorGB(get(nil)); f == nil || *f != DefaultFloorGB || DefaultFloorGB != 32 {
		t.Fatalf("default floor %s", show(f))
	}
	if f := FloorGB(get(map[string]string{FloorEnv: "50"})); f == nil || *f != 50 {
		t.Fatalf("floor 50: %s", show(f))
	}
	// A floor that is no number: join.sh drops the shell's error and lets any disk through; the port reads nothing.
	for _, bad := range []string{"many", "3.5", "0x20", "32G"} {
		if f := FloorGB(get(map[string]string{FloorEnv: bad})); f != nil {
			t.Fatalf("floor %q read as %d", bad, *f)
		}
	}
}
