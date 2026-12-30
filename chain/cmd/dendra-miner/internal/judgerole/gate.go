// Package judgerole evaluates hardware, disk space and memory for automatic judge selection.
package judgerole

import (
	"fmt"
	"strconv"
	"strings"
)

// Keep these limits consistent with the installer's hardware probe.
const (
	JudgeAllowHard  = "mistral-nemo,qwen3:30b-a3b-instruct-2507-q4_K_M"
	DefaultModel    = "qwen3:30b-a3b-instruct-2507-q4_K_M"
	DefaultMinRAMMB = 26000
	HardMinRAMMB    = 24000
)

// The options of the gate and of the disk floor (deploy/hw_probe.sh, deploy/join.sh::check_prereqs).
const (
	ModelEnv     = "DENDRA_MOE_CPU_MODEL"
	MinRAMEnv    = "DENDRA_MOE_CPU_MIN_RAM_MB"
	AllowlistEnv = "DENDRA_JUDGE_ALLOWLIST"
	FloorEnv     = "DENDRA_MIN_DISK_GB_JUDGE"
	// DefaultFloorGB is check_prereqs's `${DENDRA_MIN_DISK_GB_JUDGE:-32}`.
	DefaultFloorGB = 32
)

// Gate is the answer of `hw_probe.sh --can-judge`: true, false or unknown.
type Gate string

const (
	GateTrue    Gate = "true"
	GateFalse   Gate = "false"
	GateUnknown Gate = "unknown"
)

// shellInt is what bash's `[ x -ge y ]` reads of x: blanks around an optional sign and decimal digits, in 64 bits.
// Anything else is no number, as the builtin's error is.
func shellInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.Trim(s, " \t\n\v\f\r"), 10, 64)
	return n, err == nil
}

// minRAMMB is hw_probe.sh's MOE_CPU_MIN_RAM_MB: DENDRA_MOE_CPU_MIN_RAM_MB, 26000 when empty, and never under
// 24000, which is also what a value that is no number becomes.
func minRAMMB(getenv func(string) string) int64 {
	raw := getenv(MinRAMEnv)
	if raw == "" {
		return DefaultMinRAMMB
	}
	if n, ok := shellInt(raw); ok && n >= HardMinRAMMB {
		return n
	}
	return HardMinRAMMB
}

// The operator may narrow the list of eligible models.
func allowList(getenv func(string) string) string {
	want := getenv(AllowlistEnv)
	if want == "" {
		return JudgeAllowHard
	}
	var kept []string
	for _, one := range strings.Split(want, ",") {
		if one != "" && strings.Contains(","+JudgeAllowHard+",", ","+one+",") {
			kept = append(kept, one)
		}
	}
	return strings.Join(kept, ",")
}

// allowed is hw_probe.sh::_is_allowed_judge: a model is on the list when ",list," holds ",model," (the substring
// test of the shell's case), and an empty model never is.
func allowed(list, model string) bool {
	return model != "" && strings.Contains(","+list+",", ","+model+",")
}

// ReadGate checks whether this host is eligible to judge.
func ReadGate(ramMB *int64, getenv func(string) string) (Gate, string) {
	if ramMB == nil {
		return GateUnknown, "the system RAM was not read, so whether this machine reaches the judge's floor is unknown"
	}
	model := getenv(ModelEnv)
	if model == "" {
		model = DefaultModel
	}
	min := minRAMMB(getenv)
	switch {
	case *ramMB < min:
		return GateFalse, fmt.Sprintf("%d MiB of system RAM is below the judge's floor of %d MiB", *ramMB, min)
	case !allowed(allowList(getenv), model):
		return GateFalse, fmt.Sprintf("the judge model %s is off this machine's judge allow-list", model)
	}
	return GateTrue, fmt.Sprintf("%d MiB of system RAM reaches the judge's floor of %d MiB, with %s", *ramMB, min, model)
}

// FloorGB follows the installer's minimum free space for a judge.
func FloorGB(getenv func(string) string) *int64 {
	raw := getenv(FloorEnv)
	if raw == "" {
		n := int64(DefaultFloorGB)
		return &n
	}
	if n, ok := shellInt(raw); ok {
		return &n
	}
	return nil
}
