package hwsend

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type memoryRecord struct {
	State        string  `json:"state"`
	Reason       string  `json:"reason"`
	Bytes        *uint64 `json:"bytes_tested"`
	Write        *uint64 `json:"write_mb_s"`
	Read         *uint64 `json:"read_mb_s"`
	WDDM         *bool   `json:"wddm"`
	Overclock    *bool   `json:"overclock"`
	Tested       int64   `json:"tested_at"`
	FirstFailure int64   `json:"first_failure_at"`
	Index        *uint64 `json:"index"`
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

type MemoryResult struct {
	Message string `json:"message"`
	State   string `json:"state"`
	Tested  int64  `json:"tested_at"`
}

// MemoryNotice stays on the miner. A single mismatch cannot trigger the advice.
func MemoryNotice(dir string, kit *uint64, now time.Time) MemoryResult {
	var result MemoryResult
	if kit == nil || *kit == 0 {
		return result
	}
	m := readMemory(dir, now)
	if m.Kit != *kit || len(m.Results) > 64 {
		return result
	}
	var messages []string
	for fp, r := range m.Results {
		if !cardHash.MatchString(fp) || r.Bytes == nil || *r.Bytes == 0 || *r.Bytes > 256<<30 ||
			r.FirstFailure <= 0 || r.FirstFailure >= r.Tested || r.Tested > m.At || r.FirstFailure/86400 != r.Tested/86400 {
			continue
		}
		name := "Card " + fp[:12]
		if r.Index != nil && *r.Index < 64 {
			name = fmt.Sprintf("Card %d (%s)", *r.Index, fp[:12])
		}
		switch r.State {
		case "failed":
			result.State = "failed"
			result.Tested = max(result.Tested, r.Tested)
			messages = append(messages, fmt.Sprintf("%s failed both memory checks. The last check read back %d bytes and found a mismatch. Check cooling, remove any overclock and try another slot. If the problem persists, check the warranty. Mining continues.", name, *r.Bytes))
		case "passed":
			if result.State == "" {
				result.State = "passed"
			}
			result.Tested = max(result.Tested, r.Tested)
			messages = append(messages, fmt.Sprintf("%s passed on retry after a memory mismatch. The check read back %d bytes.", name, *r.Bytes))
		}
	}
	sort.Strings(messages)
	result.Message = strings.Join(messages, " ")
	return result
}

type memoryRow struct {
	Fingerprint string  `json:"fingerprint,omitempty"`
	Tested      int64   `json:"tested_at,omitempty"`
	State       string  `json:"state"`
	Reason      string  `json:"reason,omitempty"`
	Bytes       *uint64 `json:"bytes_tested,omitempty"`
	Write       *uint64 `json:"write_mb_s,omitempty"`
	Read        *uint64 `json:"read_mb_s,omitempty"`
	WDDM        *bool   `json:"wddm,omitempty"`
	Overclock   *bool   `json:"overclock,omitempty"`
}

func (m memoryReport) rows(cards []card, kit *uint64, inventoryRead bool) []memoryRow {
	rows := []memoryRow{}
	if kit == nil || *kit == 0 || m.Kit != *kit {
		return rows
	}
	if m.fresh && m.Unread == "no_toolkit" && len(cards) == 0 && len(m.Results) == 0 {
		return []memoryRow{{State: "not_read", Reason: "no_toolkit"}}
	}
	var fingerprints []string
	if inventoryRead {
		for _, c := range cards {
			fp, _ := c.Fingerprint.(string)
			fingerprints = append(fingerprints, fp)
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
		row := memoryRow{Fingerprint: fp, WDDM: r.WDDM, Overclock: r.Overclock}
		if r.Tested > 0 && r.Tested <= m.At {
			row.Tested = r.Tested
		}
		switch {
		case (r.State == "failed" || (r.State == "passed" && r.Read != nil && r.Write != nil)) && r.Bytes != nil && *r.Bytes > 0:
			row.State, row.Bytes, row.Write, row.Read = r.State, r.Bytes, r.Write, r.Read
		default:
			row.State = "not_read"
			switch r.Reason {
			case "busy", "no_cuda", "no_toolkit", "gpu_off", "wrong_card", "timeout", "budget", "interrupted", "crashed_before", "driver_lost", "alloc_refused":
				row.Reason = r.Reason
			}
		}
		rows = append(rows, row)
		if len(rows) == 32 {
			break
		} // The registry accepts at most 32 cards per report.
	}
	return rows
}
