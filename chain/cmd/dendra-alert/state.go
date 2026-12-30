package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// alertState is what one pass leaves for the next: the last block height seen and when it last moved,
// how many passes in a row each check could not read, the alerts that are firing, and the board.
type alertState struct {
	/*
	*/
	Blocks  blockState             `json:"blocks"`
	Halt    *blockState            `json:"halt,omitempty"`
	Unknown map[string]int         `json:"unknown"`
	Alerts  map[string]alertRecord `json:"alerts"`
	// Board is nil, and out of the file, while the board is off (runBoard drops it then): a state
	// written while it is off reads with a binary older than the board.
	Board *boardState `json:"board,omitempty"`
	// Slashes are the readings of the slash counters of the proof feed over the window of the slash-burst alert.
	// Out of the file while there are none (the proof check is skipped, or has read nothing yet), so that a
	// state written then reads with a binary older than that check.
	Slashes []slashSample `json:"slashes,omitempty"`
	// Memory baselines have their own file so older binaries can still read state.json.
	memoryOOM map[string]memoryBaseline
}

type memoryBaseline struct {
	Kills          uint64      `json:"kills"`
	Inode          uint64      `json:"inode"`
	Container      string      `json:"container,omitempty"`
	Restarts       uint64      `json:"restarts,omitempty"`
	OOMKilled      bool        `json:"oom_killed,omitempty"`
	Sequence       uint64      `json:"sequence"`
	RestartPending bool        `json:"restart_pending,omitempty"`
	RestartKills   *uint64     `json:"restart_kills,omitempty"`
	OOMPending     bool        `json:"oom_pending,omitempty"`
	DownOOM        string      `json:"down_oom,omitempty"`
	DownDelivered  string      `json:"down_delivered,omitempty"`
	StartedAt      string      `json:"started_at,omitempty"`
	Group          string      `json:"group,omitempty"`
	ObservedAt     int64       `json:"observed_at_us,omitempty"`
	JournalOOM     bool        `json:"journal_oom,omitempty"`
	Plan           *blockState `json:"plan,omitempty"`
}

const (
	memoryStateFile  = "memory-oom.json"
	memoryBackupFile = "memory-oom-backup.json"
)

// slashSample is the slash counters of the proof feed as one snapshot of it held them. At is the time the feed
// built that snapshot, not the time of the pass, so that a snapshot it kept for hours is dated when its figures
// are true.
type slashSample struct {
	At     int64 `json:"at"`
	Events int64 `json:"events"`
	Total  int64 `json:"total_udndr"`
}

// boardState is what the board keeps between passes: the live message to rewrite and the last
// summary, with the figures it showed so that the next one can give the differences. The fields are
// those of the binaries that posted once per UTC day, so that a state of either kind reads with both.
type boardState struct {
	MessageID   string         `json:"message_id"`
	SummaryDate string         `json:"summary_date"` // UTC date of the last summary posted, YYYY-MM-DD
	SummaryAt   int64          `json:"summary_at"`   // when it was posted, unix seconds
	Snapshot    *boardSnapshot `json:"snapshot"`
}

// boardSnapshot holds the figures of the last summary. A figure that could not be read is null, never
// 0, so that the next difference shows "?" and not a made-up number.
type boardSnapshot struct {
	Height          *int64 `json:"height"`
	JobsSettled     *int64 `json:"jobs_settled"`
	AuditsOpened    *int64 `json:"audits_opened"`
	AuditsConcluded *int64 `json:"audits_concluded"`
}

type blockState struct {
	Height  int64 `json:"height"`
	MovedAt int64 `json:"moved_at"`
	Seen    bool  `json:"seen"`
}

type alertRecord struct {
	Check       string `json:"check"`
	Fingerprint string `json:"fingerprint"`
	Since       int64  `json:"since"`
	LastSent    int64  `json:"last_sent"`
}

func newState() alertState {
	return alertState{Unknown: map[string]int{}, Alerts: map[string]alertRecord{}}
}

func statePath(dir string) string { return filepath.Join(dir, "state.json") }

// loadState reads state.json and the independent memory baselines. If state.json does not parse,
// the pass sets it aside and reports that in the second result.
func loadState(dir string, now time.Time) (alertState, string, error) {
	p := statePath(dir)
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return newState(), "", fmt.Errorf("cannot read %s: %w", p, err)
	}
	st := newState()
	var note string
	if err == nil {
		if err := decodeState(b, &st); err != nil {
			aside := fmt.Sprintf("%s.bad-%d", p, now.Unix())
			if rerr := os.Rename(p, aside); rerr != nil {
				return newState(), "", fmt.Errorf("%s does not parse (%v) and cannot be set aside: %w", p, err, rerr)
			}
			st = newState()
			note = fmt.Sprintf("%s did not parse (%v); set aside as %s", p, err, filepath.Base(aside))
		}
	}
	note = strings.TrimSpace(note + "\n" + readMemoryState(dir, &st))
	return st, note, nil
}

func readMemoryState(dir string, st *alertState) string {
	baselines, err := readMemoryBaselines(filepath.Join(dir, memoryStateFile))
	if err == nil {
		st.memoryOOM = baselines
		return ""
	}
	backup, backupErr := readMemoryBaselines(filepath.Join(dir, memoryBackupFile))
	if backupErr == nil {
		st.memoryOOM = backup
		return fmt.Sprintf("%s is unavailable (%v); using the backup memory baselines", memoryStateFile, err)
	}
	if errors.Is(err, os.ErrNotExist) && errors.Is(backupErr, os.ErrNotExist) {
		return ""
	}
	return fmt.Sprintf("%s is unavailable (%v) and the backup could not be read (%v); establishing new memory baselines",
		memoryStateFile, err, backupErr)
}

func readMemoryBaselines(path string) (map[string]memoryBaseline, error) {
	memory, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var baselines map[string]memoryBaseline
	if err := json.Unmarshal(memory, &baselines); err != nil {
		return nil, fmt.Errorf("does not parse: %w", err)
	}
	if baselines == nil {
		return nil, errors.New("expected a map of memory baselines")
	}
	return baselines, nil
}

// decodeState parses state.json strictly: an unknown field is an error, and the maps are never nil.
func decodeState(b []byte, st *alertState) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(st); err != nil {
		return err
	}
	if st.Unknown == nil {
		st.Unknown = map[string]int{}
	}
	if st.Alerts == nil {
		st.Alerts = map[string]alertRecord{}
	}
	return nil
}

func saveState(dir string, st alertState) error {
	for _, file := range []string{memoryStateFile, memoryBackupFile} {
		path := filepath.Join(dir, file)
		if len(st.memoryOOM) > 0 {
			if err := writeStateFile(path, st.memoryOOM); err != nil {
				return err
			}
		} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return writeStateFile(statePath(dir), st)
}

// writeStateFile replaces the file in one rename, mode 600.
func writeStateFile(p string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
