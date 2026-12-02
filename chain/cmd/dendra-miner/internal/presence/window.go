// Package presence proves the miner's availability once per epoch: the challenge read on the chain, the
// window settled once and remembered across restarts, a test inference on the served model before every
// proof, and the proof's kit flags decided by the chain's epoch and this kit's CLI.
//
// It is the port of the presence part of services/miner.py (prove_availability_once,
// avail_window, _avail_record, _avail_remember, _window_closed, _tx_on_chain, presence_probe,
// serving_probe, recorded_probe, engine_answered_since, EpochProbe, KitCli, cli_offers, proof_kit_flags).
// Each rule names the Python function that decides it.
package presence

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Window states (miner.py::avail_window): three answers and one more, never a guess.
const (
	Open    = "open"
	Closed  = "closed"
	Stale   = "stale"
	Unknown = "unknown"
)

// Window is miner.py::avail_window. deadline nil is "not read", 0 is a reading (no deadline);
// height nil is "not read". It returns the state and the first block of the next challenge, nil when the
// epoch length was not read.
func Window(epoch, blocks int64, deadline, height *int64) (string, *int64) {
	if blocks <= 0 {
		return Unknown, nil
	}
	next := (epoch + 1) * blocks
	if deadline == nil || height == nil {
		return Unknown, &next
	}
	if floorDiv(*height, blocks) != epoch {
		return Stale, &next
	}
	if *deadline == 0 {
		return Open, &next
	}
	if *height > epoch*blocks+*deadline {
		return Closed, &next
	}
	return Open, &next
}

// floorDiv is Python's // on integers.
func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// falsy is Python's truth test on a decoded JSON value: the `or 0` of the reference.
func falsy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err == nil && f == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// pyInt is Python's int(v or 0) on a decoded JSON value: ok false where Python raises.
func pyInt(v any) (int64, bool) {
	if falsy(v) {
		return 0, true
	}
	switch v.(type) {
	case []any, map[string]any:
		return 0, false
	}
	if s, isText := v.(string); isText {
		// int() on text takes digits with an optional sign and surrounding spaces, never a fraction.
		t := strings.TrimSpace(s)
		n, err := strconv.ParseInt(strings.ReplaceAll(t, "_", ""), 10, 64)
		if err != nil || strings.HasPrefix(t, "_") || strings.HasSuffix(t, "_") || strings.Contains(t, "__") {
			return 0, false
		}
		return n, true
	}
	if num, isNumber := v.(json.Number); isNumber {
		if n, err := strconv.ParseInt(string(num), 10, 64); err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(string(num), 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f >= 1<<63 || f < -1<<63 {
			return 0, false
		}
		return int64(f), true
	}
	n, err := wire.PythonInt(v)
	return int64(n), err == nil
}

// heightOf is miner.py::_chain_height on a `dendrad status` answer: int(sync_info.latest_block_height),
// nil when it was not read (never 0 for "not read").
func heightOf(out string) *int64 {
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return nil
	}
	si := wire.Obj(d["sync_info"])
	if si == nil {
		si = wire.Obj(d["SyncInfo"])
	}
	if si == nil {
		return nil
	}
	v, ok := si["latest_block_height"]
	if !ok || v == nil {
		return nil
	}
	switch v.(type) {
	case []any, map[string]any:
		return nil
	}
	if s, isText := v.(string); isText && strings.TrimSpace(s) == "" {
		return nil
	}
	n, ok := pyInt(v)
	if !ok {
		return nil
	}
	return &n
}

// deadlineOf is miner.py::_avail_deadline on a `query jobs params` answer: 0 when the answer omits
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
	n, ok := pyInt(p["avail_deadline_blocks"])
	if !ok {
		return nil
	}
	return &n
}

// prefix12 is Python's s[:12], on characters.
func prefix12(s string) string {
	r := []rune(s)
	if len(r) > 12 {
		r = r[:12]
	}
	return string(r)
}

// clip is Python's s[:n], on characters.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// pyFloat is Python's str() of a float, for the figures the reference prints.
func pyFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eEn") {
		s += ".0"
	}
	return s
}

// round1 is Python's round(x, 1).
func round1(x float64) float64 { return math.RoundToEven(x*10) / 10 }

// nextText is the block the window-closed line names.
func nextText(next *int64) string {
	if next == nil {
		return "? (avail_epoch_blocks not read)"
	}
	return fmt.Sprint(*next)
}
