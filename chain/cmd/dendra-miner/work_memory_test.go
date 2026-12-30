package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
)

func TestJudgeContainerBudget(t *testing.T) {
	doc := modelInitCompose(t)
	env := modelInitService(t, doc, "miner")["environment"].(map[string]any)
	limit := modelInitService(t, doc, "ollama-cpu")["mem_limit"].(string)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "proc"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemAvailable: 60000000 kB\nActive(file): 0 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_MEMWATCH_PROC_ROOT", root)
	t.Setenv("DENDRA_JUDGE_MEM_LIMIT_MB", "")
	for _, n := range []int64{14000, 21504, 14000} {
		profile := map[string]string{"DENDRA_JUDGE_MEMORY": fmt.Sprintf("%dm", n)}
		want, err := composeInterpolate(limit, profile)
		if err != nil || want != profile["DENDRA_JUDGE_MEMORY"] {
			t.Fatal(want, err)
		}
		raw, _ := env["DENDRA_JUDGE_MEMORY"].(string)
		got, err := composeInterpolate(raw, profile)
		if err != nil || got != want {
			t.Errorf("miner received %q, engine limit %q", got, want)
		}
		t.Setenv("DENDRA_JUDGE_MEMORY", got)
		conf, err := judgeseat.ReadSettings(os.Getenv)
		if err != nil || conf.MemLimitMB == nil || *conf.MemLimitMB != n {
			t.Errorf("watcher limit %v, want %d MiB: %v", conf.MemLimitMB, n, err)
		}
		c, err := judgeMemoryConfig()
		if err != nil {
			t.Fatal(err)
		}
		for _, size := range []int64{n, n + 1} {
			_, err := new(judgeEngine).checkRoom("judge", c, object{"footprint_mb": json.Number(fmt.Sprint(size)), "footprint_source": "declared"}, time.Now(), time.Time{})
			if size == n && err != nil || size > n && (err == nil || !strings.Contains(err.Error(), want[:len(want)-1])) {
				t.Errorf("model %d MiB, budget %s: %v", size, want, err)
			}
		}
	}
}

func TestJudgeLimitDisagreement(t *testing.T) {
	for _, raw := range []string{"0m", "14000", "14000g", "-12m", "14000m"} {
		t.Setenv("DENDRA_JUDGE_MEMORY", raw)
		t.Setenv("DENDRA_JUDGE_MEM_LIMIT_MB", "15000")
		_, watch := judgeseat.ReadSettings(os.Getenv)
		_, load := judgeMemoryConfig()
		for _, err := range []error{watch, load} {
			if err == nil || !strings.Contains(err.Error(), raw) {
				t.Errorf("accepted or hid %q: %v", raw, err)
			}
		}
	}
}

// Exercise the shipped planning and replay checks with a fabricated home.
func TestJudgeFloorInputs(t *testing.T) {
	root := composeRepoRoot(t)
	for _, part := range []struct{ path, start, end, name string }{
		{"deploy/install.sh", "# Use the kit's RAM floor", "[ \"$ROLE_GIVEN\" = 1 ] ||", "_judge_ram"},
		{"deploy/mainnet-miner/install.sh", "NODE_JUDGE_MIN_MB=", "RAM_MB=\"$(kit_ram_mb)", "JUDGE_MIN_MB"},
	} {
		raw, err := os.ReadFile(filepath.Join(root, part.path))
		if err != nil {
			t.Fatal(err)
		}
		_, tail, ok := strings.Cut(string(raw), part.start)
		code, _, done := strings.Cut(part.start+tail, part.end)
		if !ok || !done {
			t.Fatal(part.path)
		}
		dir := t.TempDir()
		mem := filepath.Join(dir, "meminfo")
		if err := os.WriteFile(mem, []byte("MemTotal: 25600000 kB\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{"bad", "23000", "025000", "26000.5", "9999999999", "24000", "26000", ""} {
			for _, installed := range []bool{false, true} {
				if installed && part.name == "_judge_ram" {
					continue
				}
				given, saved := value, ""
				if installed {
					given, saved = saved, given
				}
				cmd := exec.Command("bash", "-c", "refuse(){ echo \"$*\" >&2; exit 2; }; say(){ :; };\n"+code+"\necho \"$"+part.name+"\"")
				cmd.Dir = dir
				cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "ROLE_GIVEN=0", "NETWORK=mainnet", "DENDRA_MEMINFO=" + mem, "DENDRA_MOE_CPU_MIN_RAM_MB=" + given, "judge_ram=" + saved}
				out, err := cmd.CombinedOutput()
				if value == "" || value == "24000" || value == "26000" {
					want := value
					if want == "" {
						want = "26000"
					}
					if err != nil || strings.TrimSpace(string(out)) != want {
						t.Errorf("%s input %q: %s %v", part.path, value, out, err)
					}
				} else if err == nil || !strings.Contains(string(out), value) || !strings.Contains(string(out), "24000") {
					t.Errorf("%s input %q, saved=%t: %s %v", part.path, value, installed, out, err)
				}
			}
		}
	}
}

func TestBadJudgeThreshold(t *testing.T) {
	for _, floor := range []string{"bad", "23000", "0", " 30000 ", "025000", "30000.5", "9999999999"} {
		c := newJudgeInitCase(t, "mainnet", 25000*1024)
		env, err := modelInitEnv(modelInitService(t, modelInitCompose(t), "judge-model-init"), map[string]string{
			"DENDRA_NETWORK": "mainnet", "DENDRA_MINER_CONF": filepath.Join(c.w.dir, "dendra-miner.conf"), judgerole.MinRAMEnv: floor,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.env[judgerole.MinRAMEnv] = env[judgerole.MinRAMEnv]
		c.env["DENDRA_HOST_SETTINGS"] = env["DENDRA_HOST_SETTINGS"]
		c.run()
		if c.w.calledVerb("pull") || !strings.Contains(c.out, floor) || !strings.Contains(c.out, "24000") {
			t.Errorf("initializer accepted or hid %q: %s", floor, c.out)
		}
		mb := int64(25000)
		err = checkJudgeSwitch(&mb, func(name string) string { return c.env[name] }, false, "mainnet", "", nil)
		if err == nil || !strings.Contains(err.Error(), floor) || !strings.Contains(err.Error(), "24000") {
			t.Errorf("switch accepted or hid %q: %v", floor, err)
		}
	}
}

func TestBadThresholdBeforeNetwork(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "miner.conf")
	if err := os.WriteFile(conf, []byte("network=bench\nmodels=bench\njudge=on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(judgerole.MinRAMEnv, "25ooo")
	out := stderrOf(t, func() {
		if runCLI([]string{"--config", conf, "--networks", dir}) != exitRefused {
			t.Error("expected a refusal")
		}
	})
	if !strings.Contains(out, "25ooo") || !strings.Contains(out, "24000") {
		t.Fatal(out)
	}
}
