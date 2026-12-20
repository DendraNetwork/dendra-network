// Package status is the miner's single state document, read by `dendra-miner status --json` and by every
// reader of the host (G73 section 1.4). It lives in the data volume, not in /tmp (F10 of the kit audit), and is
// written by a temporary file, fsync and rename (modea/heartbeat.py::write_atomic renames without fsync:
// a named difference of the bench).
//
// The rule of zero: a block that was not read is null with its reason, never a value.
package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Schema is the version of the document. A reader refuses a schema it does not know.
const Schema = 1

// DefaultPath is the document's place in the data volume.
const DefaultPath = "/data/state/status.json"

// Blocks are the names a document may carry, each filled by the task that owns it. Among them, "capacity" is
// the last round of the capacity sender (internal/capacity::OneRound, which C8 of the self-test reads), and
// "confinement" the report of the process confinement (internal/confine::Apply), and "hardware" the last
// round of the hardware report sender (internal/hwsend::OneRound), and "reveal" the last round of the reveal
// worker: each disputed job's phase against its window, and the alerts (internal/reveal::Worker.Status, G127).
var Blocks = []string{"identity", "registration", "presence", "jobs", "judge", "capacity", "confinement", "kit",
	"models", "engine", "disk", "settings", "hardware", "reveal", "p2p"}

// unpublished are the reasons of the blocks whose words say more than "not published yet" until their owner
// writes them.
var unpublished = map[string]string{
	"capacity":    "the capacity sender has not finished a round yet",
	"hardware":    "the hardware report sender has not finished a round yet",
	"confinement": "the process confinement was not reported yet",
	"reveal":      "the reveal worker has not finished a round yet",
}

// UnreadKey is the key of a block that was not read.
const UnreadKey = "unread"

// Unread is the value of a block that was not read, and why.
type Unread struct {
	Unread string `json:"unread"`
}

// Document is the state document.
type Document struct {
	Schema    int                        `json:"schema"`
	WrittenAt time.Time                  `json:"written_at"`
	PID       int                        `json:"pid"`
	Tasks     []supervise.State          `json:"tasks"`
	Blocks    map[string]json.RawMessage `json:"blocks"`
}

// Board collects the blocks the tasks publish between two writes: the value each block's owner sets, and
// apart from it the fields the daemon sets into a block (SetField).
type Board struct {
	mu               sync.Mutex
	blocks           map[string]any
	fields           map[string]map[string]any
	proofHeight      uint64
	proofEpoch       uint64
	presenceHeight   uint64
	presenceBlocks   uint64
	relayFailedSince time.Time
}

// NewBoard returns a board where every block is unread, with its reason.
func NewBoard() *Board {
	b := &Board{blocks: map[string]any{}, fields: map[string]map[string]any{}}
	for _, name := range Blocks {
		why, ok := unpublished[name]
		if !ok {
			why = "not published yet"
		}
		b.blocks[name] = Unread{why}
	}
	return b
}

func known(name string) error {
	for _, n := range Blocks {
		if n == name {
			return nil
		}
	}
	return fmt.Errorf("unknown status block %q", name)
}

// Set publishes one block. An unknown name is a programming error and is refused.
func (b *Board) Set(name string, v any) error {
	if err := known(name); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.blocks[name] = v
	return nil
}

// SetField publishes one field of a block beside what the block's owner sets: the daemon writes judge_memory
// and judge_declaration into the judge block, and journal_error and the commit counters into the jobs block,
// under the names of the Python heartbeat (miner.py::_status_note), which the self-test reads
// (internal/selftest). The fields are kept apart from the owner's value, so neither writer erases the other's:
// a Set of the block keeps them, and Document lays them over the owner's object (a field wins over an owner's
// key of the same name). Over a block that is unread they sit beside its reason, which stays. The key
// "unread" is the mark of a block not read, and is refused.
func (b *Board) SetField(name, key string, v any) error {
	if err := known(name); err != nil {
		return err
	}
	if key == UnreadKey {
		return fmt.Errorf("status block %q: the field %q is the mark of a block not read", name, key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fields[name] == nil {
		b.fields[name] = map[string]any{}
	}
	b.fields[name][key] = v
	return nil
}

// render is one block: the owner's value, with the fields SetField laid over it. A value that is not an
// object has no place for a field: the block is then unread, with that reason, and the fields beside it.
func render(v any, fields map[string]any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(fields) == 0 {
		return raw, err
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		why, _ := json.Marshal("the block's value is not an object, so the fields set into it cannot sit beside it")
		obj = map[string]json.RawMessage{UnreadKey: why}
	}
	for k, x := range fields {
		r, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		obj[k] = r
	}
	return json.Marshal(obj)
}

// Document renders the board and the task states.
func (b *Board) Document(tasks []supervise.State, now time.Time) (*Document, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := &Document{Schema: Schema, WrittenAt: now.UTC(), PID: os.Getpid(), Tasks: tasks, Blocks: map[string]json.RawMessage{}}
	sort.Slice(d.Tasks, func(i, j int) bool { return d.Tasks[i].Name < d.Tasks[j].Name })
	for name, v := range b.blocks {
		raw, err := render(v, b.fields[name])
		if err != nil {
			raw, _ = json.Marshal(Unread{"not encodable: " + err.Error()})
		}
		d.Blocks[name] = raw
	}
	return d, nil
}

// Write replaces the document at path.
func Write(path string, d *Document) error {
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return wire.PrivateWrite(path, append(raw, '\n'))
}

// Read reads the document at path and refuses an unknown schema.
func Read(path string) (*Document, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d Document
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("status document unreadable: %w", err)
	}
	if d.Schema != Schema {
		return nil, fmt.Errorf("status schema %d is not %d", d.Schema, Schema)
	}
	return &d, nil
}

// MaxAge bounds the age of a document a health check accepts: three writes missed.
const MaxAge = 90 * time.Second

// Healthy says whether d is fresh and its core task runs.
func Healthy(d *Document, now time.Time) error {
	if age := now.Sub(d.WrittenAt); age > MaxAge || age < -MaxAge {
		return fmt.Errorf("status written %s ago", age.Round(time.Second))
	}
	for _, t := range d.Tasks {
		if t.Core {
			if !t.Running {
				return fmt.Errorf("core task %s is not running", t.Name)
			}
			return nil
		}
	}
	return errors.New("no core task")
}
