package judgeseat

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Memory carries the watcher's decision to the judge as heartbeat JSON to preserve numeric values.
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

// Judge publishes the model resolved at startup while the judge task runs.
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

// Drain shares one reading per pass so the seat and daemon act on the same signal. An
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

// Start checks for a drain request before the first registration attempt.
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

// Check reports a change once so the seat can wake up.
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
