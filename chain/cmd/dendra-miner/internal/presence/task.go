package presence

import "time"

// Task is the presence task of `run`: one identity's prover, its epoch reader and its kit's CLI. Pass is one
// turn of miner.py::main: _judge_turn's epoch reading, then _presence_turn with main::_kit_flags.
type Task struct {
	Prover *Prover
	Epoch  *Epoch
	CLI    *KitCLI
	Kit    *uint64
	ticked bool
}

// Pass reads the epoch on its period, forced at the first pass, and makes one presence turn. The first
// pass starts the challenge clock and proves at once (main: _avail_at at start, then _presence_turn(force)).
func (t *Task) Pass(now time.Time) {
	first := !t.ticked
	t.ticked = true
	if first && t.Prover.at.IsZero() {
		t.Prover.at = now
	}
	t.Epoch.Tick(now, first)
	if t.Epoch.State == EpochUnknown {
		t.Prover.note(map[string]any{"at": now.Unix(), "result": "not attempted", "why": t.Epoch.Why})
		return
	}
	t.Prover.Pass(now, first, func() []string { return KitFlags(t.Prover.ID, t.Epoch, t.CLI, t.Kit) })
}
