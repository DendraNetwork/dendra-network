package main

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// The interval check measures the time between blocks over a window of DENDRA_ALERT_INTERVAL_WINDOW_BLOCKS blocks
// and sets it beside the assumption the parameters were written with. Every chain parameter counted in blocks
// (epoch length, timeouts, pruning) means a duration only through a block interval, and the one the code assumes is
// chaintime.TargetBlockSeconds. CometBFT does not enforce it: the real interval comes from node configuration and the
// network, so the two numbers can drift apart with no test failing.
//
// A positive tolerance enables private drift alerts. A measurement spanning a
// configured upgrade includes its downtime and is reported without an alert.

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
	result := checkResult{Note: note, fig: checkFigures{interval: r.short()}}
	if p := a.cfg.planHeight; p > 0 && r.from < p && p <= r.to {
		result.Note += fmt.Sprintf("; the window holds the stop at the plan height %d, whose downtime lengthens the mean", p)
		return result
	}
	if pct := a.cfg.tolerancePct; pct > 0 && !planned {
		deviation := math.Abs(r.measured.Seconds()-float64(assumed)) * 100
		if deviation > float64(pct)*float64(assumed) {
			result.Findings = []finding{{Key: "interval-drift", Fingerprint: "outside tolerance",
				Text: fmt.Sprintf("The measured block interval is outside the %d%% tolerance: %s.", pct, r.short()),
				Read: "dendra-alert status"}}
		}
	}
	return result
}
