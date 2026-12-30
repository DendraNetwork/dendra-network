// Package presence proves the miner's availability in each challenge window.
package presence

import (
	"fmt"
	"math"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Window states: keep an unknown window distinct from a closed one.
const (
	Open    = "open"
	Closed  = "closed"
	Stale   = "stale"
	Unknown = "unknown"
)

// Window treats an unknown deadline and a disabled deadline separately.
func Window(epoch, blocks int64, deadline, height *int64) (string, *int64) {
	if blocks <= 0 {
		return Unknown, nil
	}
	next := (epoch + 1) * blocks
	if deadline == nil || height == nil {
		return Unknown, &next
	}
	current := *height / blocks
	if *height%blocks < 0 {
		current--
	}
	if current != epoch {
		return Stale, &next
	}
	if *deadline == 0 {
		return Open, &next
	}
	if *height-epoch*blocks > *deadline {
		return Closed, &next
	}
	return Open, &next
}

// heightOf reads sync_info.latest_block_height from dendrad status,
// nil when it was not read (never 0 for "not read").
func heightOf(out string) *int64 {
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return nil
	}
	return wire.StatusHeight(d)
}

// deadlineOf reads the jobs parameters. It returns 0 when the answer omits
// it (proto3 zero, no deadline), nil when the params were not read.
func deadlineOf(out string) *int64 {
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return nil
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return nil
	}
	n, ok := wire.ZeroUint63(p, "avail_deadline_blocks")
	if !ok {
		return nil
	}
	return &n
}

// prefix12 keeps up to twelve Unicode code points.
func prefix12(s string) string {
	return wire.Clip(s, 12)
}

// round1 rounds to one decimal place with ties to even.
func round1(x float64) float64 { return math.RoundToEven(x*10) / 10 }

func nextText(next *int64) string {
	if next == nil {
		return "? (avail_epoch_blocks not read)"
	}
	return fmt.Sprint(*next)
}
