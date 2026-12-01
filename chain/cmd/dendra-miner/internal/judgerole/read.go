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

// meminfo is the figures of root/proc/meminfo in MiB, the field names as deploy/hw_probe.sh::_sv_meminfo takes them:
// the first word without its colon, a second word made of digits only (a line without one is skipped, and a later
// line of the same name replaces an earlier one), kB cut to MiB by truncation as `free -m` does.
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
			out[strings.TrimSuffix(f[0], ":")] = kb / 1024
		}
	}
	return out
}

// MemTotalMB is `free -m`'s total of deploy/hw_probe.sh (RAM_MB): MemTotal of root/proc/meminfo in MiB, nil when it
// cannot be read (the file is missing, or has no MemTotal of digits).
func MemTotalMB(root string) *int64 {
	if v, ok := meminfo(root)["MemTotal"]; ok {
		return &v
	}
	return nil
}

// EngineShareUnseen is why the survey of a container is unknown when its meminfo is read: join.sh runs the survey on
// the host, where Docker gives the judge engine's share (hw_probe.sh::_sv_dendra, 0 with the engine stopped), and
// the room it computes can come out impossible, which keeps a first seat out (judge_survey_apply).
const EngineShareUnseen = "the judge engine's share of the memory is not visible from this container, and the survey join.sh runs on the host measures it and can find no room for the judge: a first seat waits for that reading, a seat already taken is kept"

// ReadSurvey is the part of `hw_probe.sh --judge-survey` a miner container can run. It sees neither the judge
// engine's share (that is Docker's) nor the Windows side of a WSL machine, so it never measures a room: unknown,
// with the figures of root/proc/meminfo the survey needs that are not read (MemTotal, MemAvailable, Active(file),
// SwapTotal, SwapFree, and MemFree under WSL), and unknown with EngineShareUnseen when they are all read. Where the
// probe, without Docker, gives on-demand by its branch "the judge engine's share could not be told apart", that
// figure is a reading this container is missing, so unread here, never a pass.
func ReadSurvey(root string) (Survey, string) {
	m := meminfo(root)
	need := []string{"MemTotal", "MemAvailable", "Active(file)", "SwapTotal", "SwapFree"}
	if hw.IsWSL(root) {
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
	return SurveyUnknown, EngineShareUnseen
}

// DiskGB is the free disk of the volume that holds the judge model, in GiB rounded up as `df -BG` does, the figure
// join.sh::check_prereqs reads. Under WSL join.sh reads the Windows drive, which a container does not see: unread.
// A path that cannot be read is unread too.
func DiskGB(root, path string) (*int64, string) {
	if hw.IsWSL(root) {
		return nil, "under WSL join.sh reads the Windows drive, which this container does not see"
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

// EngineAnswers is the guard of the judge engine: it answers GET /api/version, within engineTimeout, with a JSON
// object. join.sh starts that engine itself; the miner's kit has it only when its judge profile runs, and a seat
// taken without it would declare a judge that cannot answer.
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
