package main

import (
	"context"
	"fmt"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// The interval check measures the time between blocks over a window of DENDRA_ALERT_INTERVAL_WINDOW_BLOCKS blocks
// and sets it beside the assumption the parameters were written with. Every chain parameter counted in blocks
// (epoch length, timeouts, pruning) means a duration only through a block interval, and the one the code assumes is
// chaintime.TargetBlockSeconds. CometBFT does not enforce it: the real interval comes from node configuration and the
// network, so the two numbers can drift apart with no test failing.
//
// The check reports and does not judge. It never fires: it states the measured interval, the assumed one and their
// ratio, on the board and in the status. What to do with a ratio is the owner's call (the drift guard of G92 builds
// on this reading). It stays in the note while the node answers; a node that cannot be read is an error like for any
// check, except at a stop the owner planned.

// intervalReading is one measurement set beside the assumption.
type intervalReading struct {
	measured time.Duration // mean time between two blocks over the window
	assumed  uint64        // seconds per block the parameters assume
	blocks   int64         // blocks in the window
	from, to int64         // heights at the two ends of the window
}

// ratio is how many times longer a block lasts than the parameters assume.
func (r intervalReading) ratio() float64 { return r.measured.Seconds() / float64(r.assumed) }

// text states the two numbers and their ratio, in words that carry no verdict.
func (r intervalReading) text() string {
	return fmt.Sprintf("%.2f s per block over the last %s blocks (heights %s to %s); the parameters assume %d s per block (chaintime.TargetBlockSeconds), so a duration counted in blocks lasts %.2f times what it reads at that assumption",
		r.measured.Seconds(), thousands(r.blocks), thousands(r.from), thousands(r.to), r.assumed, r.ratio())
}

// short is the line of the board.
func (r intervalReading) short() string {
	return fmt.Sprintf("%.2f s per block over %s blocks, assumed %d s (x%.2f)", r.measured.Seconds(), thousands(r.blocks), r.assumed, r.ratio())
}

// checkInterval measures the interval with the reader the network command uses (readChain).
func (a *app) checkInterval(ctx context.Context, v chainView) checkResult {
	planned, why := a.stopPlanned(v)
	assumed := chaintime.TargetBlockSeconds
	c := a.readChain(ctx, int64(a.cfg.intervalBlocks))
	if len(c.Errs) > 0 {
		if planned {
			return checkResult{Note: why + "; the interval was not measured (" + clean(c.Errs[0].Error(), 160) + ")"}
		}
		return checkResult{Err: c.Errs[0]}
	}
	r := intervalReading{measured: c.Interval, assumed: assumed, blocks: c.Blocks, from: c.FromHeight, to: c.Height.n}
	note := r.text()
	if p := a.cfg.planHeight; p > 0 && r.from < p && p <= r.to {
		note += fmt.Sprintf("; the window holds the stop at the plan height %d, whose downtime lengthens the mean", p)
	}
	return checkResult{Note: note, fig: checkFigures{interval: r.short()}}
}
