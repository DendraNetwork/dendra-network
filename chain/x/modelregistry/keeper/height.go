package keeper

import "math"

// addHeight is h + delay, saturated at the int64 limit: a record loaded from a genesis may carry an activation
// near the limit, and a wrapped sum would accept a sunset below the activation.
func addHeight(h int64, delay uint64) int64 {
	if h < 0 || delay > uint64(math.MaxInt64-h) {
		return math.MaxInt64
	}
	return h + int64(delay)
}
