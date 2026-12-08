package judgerole

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fullMeminfo = `MemTotal:       32768999 kB
MemFree:        20000000 kB
MemAvailable:   25000000 kB
Buffers:          100000 kB
Active(file):    2000000 kB
SwapTotal:       4194304 kB
SwapFree:        4194303 kB
`

// fakeHost is a root with a proc directory: root/proc/meminfo, and root/proc/version when version is not empty. A
// meminfo of "-" is no file at all.
func fakeHost(t *testing.T, meminfo, version string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if meminfo != "-" {
		if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte(meminfo), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if version != "" {
		if err := os.WriteFile(filepath.Join(root, "proc", "version"), []byte(version), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// without is meminfo minus the lines that start with key.
func without(meminfo, key string) string {
	var keep []string
	for _, l := range strings.Split(meminfo, "\n") {
		if !strings.HasPrefix(l, key+":") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

// surveyOf runs `hw_probe.sh --judge-survey` on the fabricated host, with no docker and no kit on the PATH, one
// reading, and returns its key=value lines.
func surveyOf(t *testing.T, bash, root string) map[string]string {
	t.Helper()
	bin := probeBin(t, "1")
	host := t.TempDir() // DENDRA_WSL_HOST_MOUNT: a Windows side without a PowerShell
	out, errs, code := runBash(t, bash, `"$BASH_BIN" "$PROBE" --judge-survey`, []string{"PATH=" + bin, "BASH_BIN=" + bash,
		"PROBE=" + filepath.Join(repoRoot(t), "deploy", "hw_probe.sh"), "DENDRA_SURVEY_PROC_ROOT=" + filepath.Join(root, "proc"),
		"DENDRA_SURVEY_SYS_ROOT=" + filepath.Join(root, "sys"), "DENDRA_SURVEY_SAMPLES=1", "DENDRA_SURVEY_INTERVAL_S=0",
		"DENDRA_WSL_HOST_MOUNT=" + host})
	if code != 0 && code != 3 {
		t.Fatalf("the survey exited %d: %s", code, errs)
	}
	kv := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			kv[k] = v
		}
	}
	if (kv["judge_mode"] == "unknown") != (code == 3) {
		t.Fatalf("judge_mode %q with exit %d", kv["judge_mode"], code)
	}
	return kv
}

// TestReadSurveyAgreesWithTheSurvey: the part of the survey a container can run, on a fabricated /proc. The probe's
// unknown (a figure of meminfo not read) is ReadSurvey's unknown with the figures it missed; the probe's on-demand by
// its branch "the judge engine's share could not be told apart" (no Docker here) is ReadSurvey's unknown with
// EngineShareUnseen, a reading the container is missing; any other answer of the probe fails. Cases: a complete
// meminfo, each field the survey needs taken out in turn, a figure that is not digits, a file that is missing or
// empty, and a WSL host, which also needs MemFree. Where a figure is read, MemTotalMB is the probe's mem_total_mb.
func TestReadSurveyAgreesWithTheSurvey(t *testing.T) {
	bash := needBash(t)
	type host struct{ name, meminfo, version string }
	hosts := []host{
		{"complete", fullMeminfo, "Linux version 6.8.0 (build@host)"},
		{"complete, WSL", fullMeminfo, "Linux version 5.15.0-microsoft-standard-WSL2"},
		{"complete, no proc/version", fullMeminfo, ""},
		{"no meminfo", "-", "Linux version 6.8.0"},
		{"empty meminfo", "", "Linux version 6.8.0"},
		{"no unit", strings.ReplaceAll(fullMeminfo, " kB", ""), "Linux version 6.8.0"},
		{"a later line replaces an earlier one", "MemTotal: 1 kB\n" + fullMeminfo, "Linux version 6.8.0"},
		{"a later line that is no figure keeps the earlier one", fullMeminfo + "MemTotal: many kB\n", "Linux version 6.8.0"},
		{"MemTotal not a figure", strings.Replace(fullMeminfo, "32768999", "lots", 1), "Linux version 6.8.0"},
		{"a figure with a sign", strings.Replace(fullMeminfo, "25000000", "-25000000", 1), "Linux version 6.8.0"},
	}
	for _, key := range []string{"MemTotal", "MemAvailable", "Active(file)", "SwapTotal", "SwapFree", "MemFree", "Buffers"} {
		for kind, v := range map[string]string{"Linux": "Linux version 6.8.0", "WSL": "Linux version 5.15.0-microsoft-standard-WSL2"} {
			hosts = append(hosts, host{"without " + key + " on " + kind, without(fullMeminfo, key), v})
		}
	}
	unknown, unseen := 0, 0
	for _, h := range hosts {
		root := fakeHost(t, h.meminfo, h.version)
		kv := surveyOf(t, bash, root)
		got, why := ReadSurvey(root, DefaultMinRAMMB)
		probeUnseen := kv["judge_mode"] == "on-demand" && strings.Contains(kv["judge_mode_why"], "the judge engine's share could not be told apart")
		switch {
		case got != SurveyUnknown:
			t.Errorf("%s: Go %s (%s): a container's survey is never a pass", h.name, got, why)
		case kv["judge_mode"] == "unknown" && why != EngineShareUnseen:
			unknown++
		case probeUnseen && why == EngineShareUnseen:
			unseen++
		default:
			t.Errorf("%s: the probe says %q (%s), Go %s (%s)", h.name, kv["judge_mode"], kv["judge_mode_why"], got, why)
		}
		if mem := MemTotalMB(root); kv["mem_total_mb"] != "?" && (mem == nil || show(mem) != kv["mem_total_mb"]) {
			t.Errorf("%s: mem_total_mb is %s, MemTotalMB %s", h.name, kv["mem_total_mb"], show(mem))
		} else if kv["mem_total_mb"] == "?" && mem != nil {
			t.Errorf("%s: the probe did not read MemTotal, MemTotalMB gave %s", h.name, show(mem))
		}
	}
	if unknown == 0 || unseen == 0 {
		t.Fatalf("the bench saw %d unread meminfo and %d unseen engine shares: it no longer tells the two apart", unknown, unseen)
	}
}

// Without a sufficient lower bound the survey needs the judge engine's share.
func TestReadSurveyNeverSaysMoreThanItSees(t *testing.T) {
	for _, meminfo := range []string{fullMeminfo, "", without(fullMeminfo, "SwapFree")} {
		if got, why := ReadSurvey(fakeHost(t, meminfo, ""), DefaultMinRAMMB); got != SurveyUnknown || why == "" {
			t.Fatalf("the survey read %s (%s)", got, why)
		}
	}
}

func TestReadSurveyCanProveRoomWithoutTheEngineShare(t *testing.T) {
	enough := strings.NewReplacer("32768999", "67108864", "25000000", "50331648").Replace(fullMeminfo)
	below := strings.NewReplacer("25000000", "26624000", "2000000", "1", "4194303", "4194304").Replace(fullMeminfo)
	linux := "Linux version 6.8.0"
	for _, tt := range []struct {
		name, meminfo, version string
		want                   Survey
	}{
		{"conservative room", enough, linux, SurveyOnDemand},
		{"missing counter", without(enough, "SwapFree"), linux, SurveyUnknown},
		{"contradictory counters", strings.Replace(enough, "4194303", "8388608", 1), linux, SurveyUnknown},
		{"insufficient lower bound", fullMeminfo, linux, SurveyUnknown},
		{"sub-MiB shortage", below, linux, SurveyUnknown},
		{"Windows host unread", enough, "Linux version 6.6.1-microsoft-standard-WSL2", SurveyUnknown},
		{"kernel unidentified", enough, "", SurveyUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, why := ReadSurvey(fakeHost(t, tt.meminfo, tt.version), DefaultMinRAMMB)
			if got != tt.want {
				t.Fatalf("survey = %s (%s), want %s", got, why, tt.want)
			}
		})
	}
}
