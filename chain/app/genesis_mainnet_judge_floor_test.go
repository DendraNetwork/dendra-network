package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestJudgeCPUFloorIsTheProbeFloor holds judgeCPUFloorMb (genesis_mainnet_models.go), the most a judge model of the
// mainnet genesis may ask, to the judge's floor on the CPU of deploy/hw_probe.sh. The two lines of the probe that set
// MOE_CPU_MIN_RAM_MB (its default, then its hard clamp) are cut from the shipped file and run by bash in an empty
// environment, so no DENDRA_MOE_CPU_MIN_RAM_MB of the machine that runs the test moves them; the number they print is
// the constant. A change of the default in the probe turns this test red until the constant moves with it. A tree
// without deploy/ (the chain alone) skips; a deploy/ without the probe, a line missing or written twice, or a value
// that is not a whole number is red.
func TestJudgeCPUFloorIsTheProbeFloor(t *testing.T) {
	deploy := filepath.Join("..", "..", "deploy")
	if _, err := os.Stat(deploy); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not in this tree: no probe to read", deploy)
	}
	probe := filepath.Join(deploy, "hw_probe.sh")
	raw, err := os.ReadFile(probe)
	require.NoError(t, err, "the hardware probe")
	var set, clamp []string
	for _, ln := range strings.Split(string(raw), string(rune(10))) {
		switch {
		case strings.HasPrefix(ln, "MOE_CPU_MIN_RAM_MB="):
			set = append(set, ln)
		case strings.HasPrefix(ln, `[ "${MOE_CPU_MIN_RAM_MB:-0}" -ge `):
			clamp = append(clamp, ln)
		}
	}
	require.Len(t, set, 1, "%s sets MOE_CPU_MIN_RAM_MB on exactly one line", probe)
	require.Len(t, clamp, 1, "%s clamps MOE_CPU_MIN_RAM_MB on exactly one line", probe)
	bash, err := exec.LookPath("bash")
	require.NoError(t, err, "bash runs the probe's lines")
	script := strings.Join([]string{set[0], clamp[0], `printf '%s' "$MOE_CPU_MIN_RAM_MB"`}, string(rune(10)))
	cmd := exec.Command(bash, "--noprofile", "--norc", "-c", script)
	cmd.Env = []string{}
	out, err := cmd.Output()
	require.NoError(t, err, "the probe's lines run")
	require.Regexp(t, "^[0-9]+$", string(out), "the floor the probe applies is a whole number of MB")
	require.Equal(t, fmt.Sprint(judgeCPUFloorMb), string(out),
		"the judge's floor on the CPU moved in %s: move judgeCPUFloorMb with it, the most a judge model of the mainnet genesis may ask", probe)
}
