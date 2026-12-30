package judgerole

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Read kernel memory counters in KiB.
func meminfo(root string) map[string]int64 {
	out := map[string]int64{}
	b, err := os.ReadFile(filepath.Join(root, "proc", "meminfo"))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		var kb int64
		digits := f[1] != ""
		for _, c := range f[1] {
			if c < '0' || c > '9' || kb > (1<<62)/10 {
				digits = false
				break
			}
			kb = kb*10 + int64(c-'0')
		}
		if digits {
			out[strings.TrimSuffix(f[0], ":")] = kb
		}
	}
	return out
}

// MemTotalMB is `free -m`'s total of deploy/hw_probe.sh (RAM_MB): MemTotal of root/proc/meminfo in MiB, nil when it
// cannot be read (the file is missing, or has no MemTotal of digits).
func MemTotalMB(root string) *int64 {
	if v, ok := meminfo(root)["MemTotal"]; ok {
		mb := v / 1024
		return &mb
	}
	return nil
}

// A container cannot measure the judge engine's share of host memory.
const EngineShareUnseen = "this container cannot measure the judge engine's share of memory. A first seat waits for the host's reading. An existing seat is kept"

// ReadSurvey estimates available room from kernel counters.
func ReadSurvey(root string, floorMB int64) (Survey, string) {
	m := meminfo(root)
	need := []string{"MemTotal", "MemAvailable", "Active(file)", "SwapTotal", "SwapFree"}
	wsl := hw.IsWSL(root)
	if wsl {
		need = append(need, "MemFree")
	}
	var missing []string
	for _, k := range need {
		if _, ok := m[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return SurveyUnknown, strings.Join(missing, ", ") + " could not be read in " + filepath.Join(root, "proc", "meminfo")
	}
	total, available, active := m["MemTotal"], m["MemAvailable"], m["Active(file)"]
	swapTotal, swapFree := m["SwapTotal"], m["SwapFree"]
	if available > total || active > total || swapFree > swapTotal {
		return SurveyUnknown, "the memory counters are inconsistent"
	}
	if roomMB := (max(available-active, 0) - (swapTotal - swapFree)) / 1024; !wsl && roomMB >= floorMB {
		version, err := os.ReadFile(filepath.Join(root, "proc", "version"))
		if err != nil || len(strings.TrimSpace(string(version))) == 0 {
			return SurveyUnknown, "the kernel could not be identified for the memory survey"
		}
		return SurveyOnDemand, fmt.Sprintf("the kernel counters show at least %d MiB of room for the judge", roomMB)
	}
	return SurveyUnknown, EngineShareUnseen
}

// DiskGB rounds free space up to GiB to match the installer.
func DiskGB(root, path string) (*int64, string) {
	if hw.IsWSL(root) {
		return nil, "this container cannot measure free space on the Windows drive under WSL"
	}
	if path == "" {
		return nil, "no judge model volume is named (DENDRA_JUDGE_MODELS_DIR)"
	}
	free, err := statfsAvail(path)
	if err != nil {
		return nil, fmt.Sprintf("the free disk of %s could not be read (%v)", path, err)
	}
	gib := ceilGiB(free)
	return &gib, ""
}

// ceilGiB is the bytes in GiB rounded up, the rounding of df's -B suffixes.
func ceilGiB(bytes uint64) int64 {
	const gib = 1 << 30
	return int64(bytes/gib) + int64(min(bytes%gib, 1))
}

// engineTimeout bounds the judge engine guard (a chosen bound: the engine answers /api/version at once when it runs).
var engineTimeout = 5 * time.Second

// EngineAnswers requires a timely JSON object from the engine's version endpoint.
func EngineAnswers(endpoint string) (bool, string) {
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		return false, "no judge engine endpoint is set"
	}
	b, code, err := wire.HTTPJSON("GET", ep+"/api/version", nil, nil, engineTimeout)
	switch {
	case err != nil:
		return false, fmt.Sprintf("the judge engine at %s did not answer /api/version", ep)
	case code != 200:
		return false, fmt.Sprintf("the judge engine at %s answered HTTP %d on /api/version", ep, code)
	}
	if _, err := wire.Parse(b); err != nil {
		return false, fmt.Sprintf("the judge engine at %s did not answer a JSON object on /api/version", ep)
	}
	return true, ""
}
