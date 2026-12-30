package judgeseat

import (
	"os"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// Task checks the drain signal, epoch and declaration in that order. The presence task
// shares the epoch reader and kit CLI and runs after this task.
type Task struct {
	Seat  *Seat
	Epoch *presence.Epoch
	Drain *Drain
	// Role is the judge role of this process, fixed for its life (judge=on, or judge=auto read on).
	Role            bool
	HoldConfirmed   func(ticket string, height uint64)
	updateTicket    string
	retryWithdrawal time.Time
}

// Start reads the drain signal before registration and the epoch before any proof or declaration.
func (t *Task) Start(now time.Time) {
	t.Drain.Start()
	t.Epoch.Tick(now, true)
}

// Pass wakes the seat when draining or the acting epoch changes. Registration requires
// the chain to name this key as the operator.
func (t *Task) Pass(now time.Time, registered bool) string {
	if t.Drain.Check() {
		t.Seat.Wake()
	}
	if t.Epoch.Tick(now, false) {
		t.Seat.Wake()
	}
	if path := os.Getenv("DENDRA_JUDGE_UPDATE_LOCK"); path != "" {
		lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
		shared, err := lock.TryRLock()
		defer lock.Close()
		if err != nil {
			return ""
		}
		if !shared {
			raw, err := os.ReadFile(path)
			if err == nil && t.Epoch.Applied() && registered {
				t.withdrawForUpdate(now, strings.TrimSpace(string(raw)))
			}
			return ""
		}
		if t.updateTicket != "" {
			t.Seat.Wake()
			t.updateTicket = ""
		}
		t.retryWithdrawal = time.Time{}
	}
	return t.Seat.Turn(now, t.Epoch.Acting, t.Role, t.Drain.Draining(), registered)
}

// Confirm a withdrawal for this update even if a previous declaration has an unknown
// fate. Its inclusion orders this fence after earlier transactions from the signer.
func (t *Task) withdrawForUpdate(now time.Time, ticket string) {
	if len(ticket) != 36 || ticket == t.updateTicket || now.Before(t.retryWithdrawal) {
		return
	}
	t.retryWithdrawal = now.Add(5 * time.Second)
	out, err := t.Seat.Chain.Tx("declare-judge", []string{t.Seat.ID, "false"}, nil)
	if err != nil {
		return
	}
	if height, ok := t.Seat.Chain.Fate(out); ok && height > 0 {
		t.updateTicket = ticket
		t.Seat.pending, t.Seat.returned = nil, nil
		if t.HoldConfirmed != nil {
			t.HoldConfirmed(ticket, height)
		}
	}
}
