package main

import (
	"math"
	"testing"
)

// A node's number is never wrapped into a negative price: past the largest int64 it is refused.
func TestToInt64RefusesWhatDoesNotFit(t *testing.T) {
	for _, v := range []uint64{0, 1, 1 << 62, math.MaxInt64} {
		if got, ok := toInt64(v); !ok || got != int64(v) {
			t.Errorf("%d: %d %v", v, got, ok)
		}
	}
	for _, v := range []uint64{math.MaxInt64 + 1, 1 << 63, math.MaxUint64} {
		if got, ok := toInt64(v); ok {
			t.Errorf("%d was read as %d", v, got)
		}
	}
}
