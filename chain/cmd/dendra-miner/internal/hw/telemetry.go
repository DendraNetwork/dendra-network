package hw

import "regexp"

var cudaBanner = regexp.MustCompile(`(?im)^\s*(?:CUDA|CUDA UMD) version\s*:\s*([0-9]+[.][0-9]+)\s*$`)

// ReadCardTelemetry keeps readings for the same cards whose inventory was read.
func ReadCardTelemetry(run Run, cards []Card) map[string]map[string]*int64 {
	if len(cards) == 0 {
		return nil
	}
	selected := make(map[string]bool, len(cards))
	for _, c := range cards {
		selected[c.Fingerprint] = true
	}
	out := make(map[string]map[string]*int64, len(cards))
	fields := []string{"clocks.gr", "clocks.mem", "utilization.gpu", "temperature.gpu", "power.draw"}
	record := func(t *table) {
		for _, id := range t.order {
			fingerprint := Fingerprint(id)
			if !selected[fingerprint] {
				continue
			}
			if out[fingerprint] == nil {
				out[fingerprint] = map[string]*int64{}
			}
			for k, v := range t.rows[id] {
				out[fingerprint][k] = number(v)
			}
		}
	}
	t, err := query(run, append([]string{"uuid"}, fields...))
	if err == nil {
		record(t)
		return out
	}
	for _, field := range fields {
		if t, err := query(run, []string{"uuid", field}); err == nil {
			record(t)
		}
	}
	return out
}

// DriverCUDA reads the driver's supported CUDA version from the utility's banner.
func DriverCUDA(run Run) string {
	rc, out, _, err := run([]string{"nvidia-smi", "--version"}, SMITimeout)
	if err != nil || rc != 0 {
		return ""
	}
	match := cudaBanner.FindStringSubmatch(out)
	if len(match) == 2 {
		return match[1]
	}
	return ""
}
