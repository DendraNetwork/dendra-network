// Package status maintains the shared state document read by host scripts and the miner app.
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

const DefaultPath = "/data/state/status.json"

// Blocks lists the permitted sections of the state document.
var Blocks = []string{"identity", "registration", "presence", "jobs", "judge", "capacity", "confinement", "kit",
	"models", "engine", "disk", "settings", "hardware", "reveal", "p2p", "work_model"}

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

type Document struct {
	Schema    int                        `json:"schema"`
	WrittenAt time.Time                  `json:"written_at"`
	PID       int                        `json:"pid"`
	Tasks     []supervise.State          `json:"tasks"`
	Blocks    map[string]json.RawMessage `json:"blocks"`
}

// Board collects each task's latest readings between state writes.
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
	// Some writers run inside callbacks with no error return.
	fmt.Fprintf(os.Stderr, "Unknown status block %q. Only registered blocks can be written. Please report this kit error.\n", name)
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

// NoteWorkModel replaces the whole notice, including when the card recovers.
func (b *Board) NoteWorkModel(message string) {
	_ = b.Set("work_model", map[string]string{"message": message})
}

// SetField preserves the block owner's unread reason and overlays fields from other tasks.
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
