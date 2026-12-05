package judgeseat

import (
	"os"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// Task is the seat's share of one daemon pass (miner.py::main): the drain read again
// (main::_drain_check), the epoch read on its period, then the judge declaration (main::_judge_turn). The
// epoch reader and the kit's CLI are shared with the presence task, as main shares _epoch and _kit_cli: the
// integration runs this Pass, then the presence turn, in one goroutine.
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

// Start is what main does once before its loop: the drain read before the first registration attempt, then
// the epoch read at once (EpochProbe.tick(force=True)), before the first proof and the first declaration.
func (t *Task) Start(now time.Time) {
	t.Drain.Start()
	t.Epoch.Tick(now, true)
}

// Pass is one pass of main's loop for the seat: _drain_check wakes the seat on a change of the drain,
// _judge_turn wakes it on a change of the acting epoch, then JudgeSeat.turn. registered is the daemon's
// reading: the chain records this miner, with this key as operator.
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
