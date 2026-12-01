package judgerole

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func envGetter(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// probeTools are what deploy/hw_probe.sh calls besides bash itself: the bench's PATH holds these and its fake free,
// and no nvidia-smi nor docker.
var probeTools = []string{"awk", "cat", "cut", "date", "df", "dirname", "grep", "head", "hostname", "mktemp", "nproc",
	"sed", "sha256sum", "sort", "tail", "tr", "uname", "wc", "basename", "ls", "id", "sleep"}

// probeBin builds a directory of the host's tools the probe needs, and a free that prints ram as the Mem: row ("" is
// a free that fails, "garbage" one that prints no number).
func probeBin(t *testing.T, ram string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range probeTools {
		if p, err := exec.LookPath(name); err == nil {
			if err := os.Symlink(p, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	switch ram {
	case "":
		writeTool(t, dir, "free", "exit 1\n")
	case "garbage":
		writeTool(t, dir, "free", "printf '              total        used\\nMem:          many        few\\n'\n")
	default:
		writeTool(t, dir, "free", fmt.Sprintf("printf '              total        used        free\\nMem:    %%s      1000       2000\\nSwap:          0          0          0\\n' %s\n", ram))
	}
	return dir
}

func canJudge(t *testing.T, bash, root, ram string, env map[string]string) (Gate, int) {
	t.Helper()
	pairs := []string{"PATH=" + probeBin(t, ram)}
	for k, v := range env {
		pairs = append(pairs, k+"="+v)
	}
	out, _, code := runBash(t, bash, `"$BASH_BIN" "$PROBE" --can-judge`, append(pairs, "BASH_BIN="+bash, "PROBE="+filepath.Join(root, "deploy", "hw_probe.sh")))
	return Gate(strings.TrimSpace(out)), code
}

// TestReadGateAgreesWithTheProbe runs `hw_probe.sh --can-judge` on a fake free and compares its word with ReadGate:
// the RAM around the floors, a free that fails or prints no number, the options that move the floor, the model
// and the allow-list. The exit code is 3 for unknown and 0 for the two readings.
func TestReadGateAgreesWithTheProbe(t *testing.T) {
	bash := needBash(t)
	root := repoRoot(t)
	rams := []string{"1000", "23999", "24000", "25999", "26000", "26001", "30000", "", "garbage"}
	ramOf := func(s string) *int64 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil
		}
		return &n
	}
	cases := 0
	check := func(ram string, env map[string]string) {
		t.Helper()
		want, why := ReadGate(ramOf(ram), envGetter(env))
		got, code := canJudge(t, bash, root, ram, env)
		cases++
		if got != want || (code == 3) != (want == GateUnknown) || (code != 0 && code != 3) {
			t.Errorf("ram %q, env %v: probe %q (exit %d), Go %s (%s)", ram, env, got, code, want, why)
		}
	}
	// The RAM against the floor, with its options: unset, empty, above and below the default, at the hard floor,
	// under it, and not a number.
	for _, ram := range rams {
		for _, min := range []string{"-", "", "30000", "20000", "abc", "24000", "25000", "0", "-5", " 27000 ", "26000.5"} {
			env := map[string]string{}
			if min != "-" {
				env[MinRAMEnv] = min
			}
			check(ram, env)
		}
	}
	// The model and the allow-list, on RAM either side of the default floor.
	for _, ram := range []string{"25999", "30000"} {
		for _, model := range []string{"-", "", "mistral-nemo", DefaultModel, "qwen3:4b", "mistral-nemo,qwen3:30b-a3b-instruct-2507-q4_K_M"} {
			for _, allow := range []string{"-", "", "mistral-nemo", DefaultModel, "foo,mistral-nemo", "foo", ",,", "qwen3:4b," + DefaultModel,
				"mistral-nemo,mistral-nemo"} {
				env := map[string]string{}
				if model != "-" {
					env[ModelEnv] = model
				}
				if allow != "-" {
					env[AllowlistEnv] = allow
				}
				check(ram, env)
			}
		}
	}
	// A lowered floor with a model the project has not validated is the case the hard floor exists for.
	check("24000", map[string]string{MinRAMEnv: "0", ModelEnv: "qwen3:4b"})
	check("24000", map[string]string{MinRAMEnv: "0", ModelEnv: "mistral-nemo"})
	t.Logf("%d cases against hw_probe.sh --can-judge", cases)
}

// probeValue is the value after `prefix` on the one line of hw_probe.sh that starts with it, up to `suffix`.
func probeValue(t *testing.T, lines []string, prefix, suffix string) string {
	t.Helper()
	found := ""
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			if found != "" {
				t.Fatalf("%q starts several lines of hw_probe.sh", prefix)
			}
			rest := strings.TrimPrefix(l, prefix)
			if suffix == "" {
				found = rest
				continue
			}
			i := strings.Index(rest, suffix)
			if i < 0 {
				t.Fatalf("%q has no %q after it: %s", prefix, suffix, l)
			}
			found = rest[:i]
		}
	}
	if found == "" {
		t.Fatalf("no line of hw_probe.sh starts with %q: the figure moved", prefix)
	}
	return found
}

// TestGateConstantsAreTheProbesOwn reads the figures of the gate in the shipped probe and compares them with the
// constants of this package, as internal/fit/ladder_test.go reads the ladder.
func TestGateConstantsAreTheProbesOwn(t *testing.T) {
	lines := readScript(t, repoRoot(t), "deploy/hw_probe.sh")
	if got := probeValue(t, lines, `_JUDGE_ALLOW_HARD="`, `"`); got != JudgeAllowHard {
		t.Errorf("_JUDGE_ALLOW_HARD is %q, the constant is %q", got, JudgeAllowHard)
	}
	if got := probeValue(t, lines, `MOE_CPU_MODEL="${DENDRA_MOE_CPU_MODEL:-`, `}"`); got != DefaultModel {
		t.Errorf("MOE_CPU_MODEL defaults to %q, the constant is %q", got, DefaultModel)
	}
	if got := probeValue(t, lines, `MOE_CPU_MIN_RAM_MB="${DENDRA_MOE_CPU_MIN_RAM_MB:-`, `}"`); got != strconv.Itoa(DefaultMinRAMMB) {
		t.Errorf("MOE_CPU_MIN_RAM_MB defaults to %s, the constant is %d", got, DefaultMinRAMMB)
	}
	if got := probeValue(t, lines, `[ "${MOE_CPU_MIN_RAM_MB:-0}" -ge `, ` ]`); got != strconv.Itoa(HardMinRAMMB) {
		t.Errorf("the hard floor of MOE_CPU_MIN_RAM_MB is %s, the constant is %d", got, HardMinRAMMB)
	}
	if got := probeValue(t, lines, `[ "${MOE_CPU_MIN_RAM_MB:-0}" -ge 24000 ] 2>/dev/null || MOE_CPU_MIN_RAM_MB=`, ``); got != strconv.Itoa(HardMinRAMMB) {
		t.Errorf("a floor that is no number becomes %s, the constant is %d", got, HardMinRAMMB)
	}
	// The names of the variables the gate reads are the probe's.
	text := strings.Join(lines, "\n")
	for _, name := range []string{ModelEnv, MinRAMEnv, AllowlistEnv} {
		if !regexp.MustCompile(`\$\{` + name + `[:}]`).MatchString(text) {
			t.Errorf("hw_probe.sh no longer reads %s", name)
		}
	}
}

func TestReadGateWithoutRAMDecidesNothing(t *testing.T) {
	for _, env := range []map[string]string{nil, {MinRAMEnv: "24000"}, {ModelEnv: "mistral-nemo"}} {
		if g, _ := ReadGate(nil, envGetter(env)); g != GateUnknown {
			t.Fatalf("an unread RAM gave %s with %v: an unread gate is not a pass, nor a refusal", g, env)
		}
	}
}
