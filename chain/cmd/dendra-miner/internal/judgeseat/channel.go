package judgeseat

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Memory is the first named channel of G73 section 1.1: the daemon's memory decision for the judge. The
// Python daemon writes it into its heartbeat (miner.py::memwatch_for publishes `judge_memory`) and the
// juror reads it back from that file (memwatch.py::daemon_decision). Here the Watcher publishes the same
// document in memory and the judge task reads it (judge_memory.go::judgeDaemonMemory): one process, no file.
// The document is kept as the JSON bytes the heartbeat would hold, so the judge reads exactly what it read
// from the file, numbers included.
type Memory struct {
	mu  sync.Mutex
	doc []byte
}

// Publish replaces the decision; a document that cannot be encoded is refused and the last one kept.
func (m *Memory) Publish(doc map[string]any) error {
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.doc = b
	m.mu.Unlock()
	return nil
}

// Decision is the last published document, decoded as the juror decodes the heartbeat (numbers stay
// json.Number), or nil when nothing was published. A nil channel holds nothing.
func (m *Memory) Decision() map[string]any {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	b := m.doc
	m.mu.Unlock()
	if b == nil {
		return nil
	}
	d, err := wire.Parse(b)
	if err != nil {
		return nil
	}
	return d
}

// Judge is what the judge task of this process says of itself: the model it resolved at its start, while it
// runs. It replaces the reading of a running judge_worker.py in /proc (miner_selftest.py::judge_worker_model):
// in one process, the task that judges is the one that publishes.
type Judge struct {
	mu    sync.Mutex
	model string
}

// Started records the model the judge resolved; Stopped clears it when the judge task ends.
func (j *Judge) Started(model string) {
	j.mu.Lock()
	j.model = model
	j.mu.Unlock()
}

// Stopped says no judge runs any more.
func (j *Judge) Stopped() { j.Started("") }

// Model is (model, "") while a judge runs with its model, ("", why) otherwise.
func (j *Judge) Model() (string, string) {
	if j == nil {
		return "", "no judge task runs in this process"
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.model == "" {
		return "", "no judge task runs in this process"
	}
	return j.model, ""
}

// Drain is the second named channel: the drain signal of the key directory (miner.py::DRAIN_FILE,
// drain_state), read once per pass and published, so that the seat and the daemon act on one reading. An
// unreadable directory keeps the state it had.
type Drain struct {
	ID, Dir string
	Log     func(string)

	mu       sync.Mutex
	draining bool
}

// Draining is the last reading.
func (d *Drain) Draining() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.draining
}

func (d *Drain) log(s string) {
	if d.Log != nil {
		d.Log(s)
	}
}

// Start is main's first reading, before the first registration attempt (`_draining = drain_state(a.keydir,
// False)`), said once when it drains.
func (d *Drain) Start() bool {
	now := presence.Drain(d.Dir, false)
	d.mu.Lock()
	d.draining = now
	d.mu.Unlock()
	if now {
		d.log(fmt.Sprintf("[daemon] %s starts draining (%s/%s exists): no availability proof and no new request; what this miner committed to is finished, and the reveal worker keeps running. Remove the file to resume.", d.ID, d.Dir, presence.DrainName))
	}
	return now
}

// Check is main::_drain_check: the file read again, a change said once. It says whether the state changed,
// which wakes the seat.
func (d *Drain) Check() bool {
	d.mu.Lock()
	before := d.draining
	now := presence.Drain(d.Dir, before)
	d.draining = now
	d.mu.Unlock()
	if now == before {
		return false
	}
	if now {
		d.log(fmt.Sprintf("[daemon] %s draining (%s/%s appeared): no availability proof and no new request from now on; what this miner committed to is finished, and the reveal worker keeps running.", d.ID, d.Dir, presence.DrainName))
	} else {
		d.log(fmt.Sprintf("[daemon] %s no longer draining (%s/%s is gone): proofs and requests resume.", d.ID, d.Dir, presence.DrainName))
	}
	return true
}
