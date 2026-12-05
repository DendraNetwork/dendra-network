package hwsend

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

type memoryRecord struct {
	State     string  `json:"state"`
	Reason    string  `json:"reason"`
	Bytes     *uint64 `json:"bytes_tested"`
	Write     *uint64 `json:"write_mb_s"`
	Read      *uint64 `json:"read_mb_s"`
	WDDM      *bool   `json:"wddm"`
	Overclock *bool   `json:"overclock"`
}

type memoryReport struct {
	fresh   bool
	Unread  string                  `json:"unread"`
	At      int64                   `json:"at"`
	Kit     uint64                  `json:"kit_version"`
	Results map[string]memoryRecord `json:"results"`
}

func readMemory(dir string, now time.Time) memoryReport {
	f, err := os.Open(filepath.Join(dir, "result.json"))
	if err != nil {
		return memoryReport{}
	}
	defer f.Close()
	const limit = 128 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	var m memoryReport
	if err != nil || len(data) > limit || json.Unmarshal(data, &m) != nil || m.At <= 0 || m.At > now.Unix() {
		return memoryReport{}
	}
	m.fresh = now.Unix()-m.At <= DetailMaxAge
	return m
}

var cardHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (m memoryReport) rows(cards []any, kit *uint64, inventoryRead bool) []any {
	rows := []any{}
	if kit == nil || *kit == 0 || m.Kit != *kit {
		return rows
	}
	if m.fresh && m.Unread == "no_toolkit" && len(cards) == 0 && len(m.Results) == 0 {
		return []any{NewObject("state", "not_read", "reason", "no_toolkit")}
	}
	var fingerprints []string
	if inventoryRead {
		for _, c := range cards {
			if card, ok := c.(*Object); ok {
				fp, _ := card.Get("fingerprint").(string)
				fingerprints = append(fingerprints, fp)
			}
		}
	} else if m.fresh {
		// The host can read a card even when the container's detailed inventory is unavailable.
		for fp := range m.Results {
			fingerprints = append(fingerprints, fp)
		}
		sort.Strings(fingerprints)
	}
	for _, fp := range fingerprints {
		if !cardHash.MatchString(fp) {
			continue
		}
		r, ok := m.Results[fp]
		if !ok {
			if m.Unread != "no_toolkit" {
				continue
			}
			r = memoryRecord{State: "not_read", Reason: "no_toolkit"}
		}
		row := NewObject("fingerprint", fp)
		switch {
		case (r.State == "failed" || (r.State == "passed" && r.Read != nil && r.Write != nil)) && r.Bytes != nil && *r.Bytes > 0:
			row.set("state", r.State)
			row.set("bytes_tested", *r.Bytes)
			if r.Write != nil {
				row.set("write_mb_s", *r.Write)
			}
			if r.Read != nil {
				row.set("read_mb_s", *r.Read)
			}
		default:
			row.set("state", "not_read")
			switch r.Reason {
			case "busy", "no_cuda", "no_toolkit", "gpu_off", "wrong_card", "timeout", "budget", "interrupted", "crashed_before", "driver_lost", "alloc_refused":
				row.set("reason", r.Reason)
			}
		}
		if r.WDDM != nil {
			row.set("wddm", *r.WDDM)
		}
		if r.Overclock != nil {
			row.set("overclock", *r.Overclock)
		}
		rows = append(rows, row)
		if len(rows) == 32 {
			break
		} // The registry accepts at most 32 cards per report.
	}
	return rows
}
