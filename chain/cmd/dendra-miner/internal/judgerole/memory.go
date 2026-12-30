package judgerole

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ContainerLimitMB reads the same MiB value as the CPU engine's mem_limit.
// Outside the kit the older setting may supply the count without a suffix.
func ContainerLimitMB(getenv func(string) string) (*int64, error) {
	docker, raw := getenv("DENDRA_JUDGE_MEMORY"), strings.TrimSpace(getenv("DENDRA_JUDGE_MEM_LIMIT_MB"))
	if docker == "" && raw == "" {
		return nil, nil
	}
	if docker != "" {
		number, ok := strings.CutSuffix(docker, "m")
		if !ok || (raw != "" && raw != number) {
			return nil, fmt.Errorf("DENDRA_JUDGE_MEMORY=%q and DENDRA_JUDGE_MEM_LIMIT_MB=%q must give the same MiB count. Use digits followed by m for Docker and remove the separate override", docker, raw)
		}
		raw = number
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/(1<<20) || strconv.FormatInt(n, 10) != raw {
		return nil, fmt.Errorf("invalid judge memory limit %q (DENDRA_JUDGE_MEMORY=%q). Set a positive whole number of MiB up to %d and rerun the installer", raw, docker, math.MaxInt64/(1<<20))
	}
	return &n, nil
}

// CheckRAMFloor validates a kit setting before the hardware probe can clamp it.
func CheckRAMFloor(getenv func(string) string) error {
	raw := getenv(MinRAMEnv)
	if raw == "" {
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < HardMinRAMMB || n > 999999999 || strconv.FormatInt(n, 10) != raw {
		return fmt.Errorf("%s=%q is invalid. Set a whole number from %d to 999999999 MiB or remove the override for %d and rerun the installer", MinRAMEnv, raw, HardMinRAMMB, DefaultMinRAMMB)
	}
	return nil
}
