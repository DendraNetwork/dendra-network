package judgerole

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func kitProbe(t *testing.T, bin, args string, env ...string) (string, int) {
	t.Helper()
	probe := filepath.Join(repoRoot(t), "deploy", "hw_probe.sh")
	env = append(env, "PATH="+bin, "PROBE="+probe)
	out, stderr, code := runBash(t, "bash", `"$BASH" "$PROBE" --no-docker `+args, env)
	if out == "" {
		t.Fatalf("probe %s exited %d with no report (%s)", args, code, stderr)
	}
	return out, code
}

func TestKitProbeIdentity(t *testing.T) {
	bin := probeBin(t, "32000")
	// Replace the links in the private tool directory before writing the stand-ins.
	for _, tool := range []string{"cat", "hostname"} {
		if err := os.Remove(filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	writeTool(t, bin, "cat", `if [ "$1" = /etc/machine-id ]
then
	echo fixture-identity
else
	exec /bin/cat "$@"
fi
`)
	writeTool(t, bin, "hostname", "echo kitchen-pc")
	const anon = "dendra-c0542a58"
	for _, tc := range []struct{ arg, chosen, want string }{
		{"", "", anon},
		{"m-kitchen-pc-7", "", anon},
		{"id-fixture-identity", "", anon},
		{"rig-7", "", "rig-7"},
		{"", "kitchen-pc", "kitchen-pc"},
	} {
		out, code := kitProbe(t, bin, "--json "+tc.arg, "DENDRA_NODE_ID="+tc.chosen)
		var r struct {
			ID      string `json:"node_id"`
			Machine string
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil || code != 0 {
			t.Fatalf("probe exited %d with %q (%v)", code, out, err)
		}
		if r.ID != tc.want || r.Machine != "bfacf58dba7f" {
			t.Errorf("argument %q and chosen name %q gave %+v, want %q and bfacf58dba7f", tc.arg, tc.chosen, r, tc.want)
		}
	}
}

func TestKitProbeRole(t *testing.T) {
	for _, tc := range []struct {
		ram, card, args, role string
		code                  int
	}{
		{"", "", "", "unknown", 3},
		{"25999", "", "", "refused", 0},
		{"26000", "", "", "judge", 0},
		{"", "12000", "", "miner", 0},
		{"32000", "12000", "--no-gpu", "judge", 0},
		{"16000", "2048", "", "refused", 0},
	} {
		bin := probeBin(t, tc.ram)
		if tc.card != "" {
			writeTool(t, bin, "nvidia-smi", "echo 0,GPU-a,01:00,"+tc.card+",1000,card")
		}
		out, code := kitProbe(t, bin, "--role "+tc.args)
		role, _, _ := strings.Cut(out, "\n")
		if role != tc.role || code != tc.code {
			t.Errorf("%+v gave %q and exit %d", tc, out, code)
		}
	}
}

func TestKitProbeUnreadMemory(t *testing.T) {
	out, code := kitProbe(t, probeBin(t, "garbage"), "--json")
	var report map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &report); err != nil || code != 0 {
		t.Fatalf("probe exited %d with %q (%v)", code, out, err)
	}
	for _, key := range []string{"ram_mb", "can_judge", "role"} {
		if string(report[key]) != "null" {
			t.Errorf("%s is %q, want null", key, report[key])
		}
	}
}
