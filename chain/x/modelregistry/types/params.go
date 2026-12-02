package types

import (
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// DefaultMinAnnounceBlocks and DefaultMinTransitionBlocks are seven days at the target interval of
// x/chaintime: 120 960 blocks at 5 s (17 280 blocks per day). The values of a given network belong to
// its genesis.
const (
	DefaultMinAnnounceBlocks   = 7 * chaintime.Day / chaintime.TargetBlockSeconds
	DefaultMinTransitionBlocks = 7 * chaintime.Day / chaintime.TargetBlockSeconds
)

// MaxDelayBlocks bounds both delays: ten years of blocks at the target interval, 63 072 000 at 5 s. It
// keeps `h + delay` far from the int64 limit and refuses a value that would make a registration or a
// retirement unreachable.
const MaxDelayBlocks = 10 * chaintime.Year / chaintime.TargetBlockSeconds

// NewParams creates a new Params instance.
func NewParams(minAnnounceBlocks, minTransitionBlocks uint64) Params {
	return Params{
		MinAnnounceBlocks:   minAnnounceBlocks,
		MinTransitionBlocks: minTransitionBlocks,
	}
}

// DefaultParams returns a default set of parameters.
func DefaultParams() Params {
	return NewParams(DefaultMinAnnounceBlocks, DefaultMinTransitionBlocks)
}

// Validate validates the set of params. A zero delay is refused: it would let a model be used, or be
// withdrawn, in the block that votes it, before any operator could react.
func (p Params) Validate() error {
	if err := validateDelay("min_announce_blocks", p.MinAnnounceBlocks); err != nil {
		return err
	}
	return validateDelay("min_transition_blocks", p.MinTransitionBlocks)
}

func validateDelay(name string, v uint64) error {
	if v == 0 {
		return fmt.Errorf("%s must be > 0", name)
	}
	if v > MaxDelayBlocks {
		return fmt.Errorf("%s must be <= %d, got %d", name, MaxDelayBlocks, v)
	}
	return nil
}
