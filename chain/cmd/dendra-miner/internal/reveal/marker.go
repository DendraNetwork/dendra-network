package reveal

import (
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/internal/revealmark"
)

// The reveal marker: one commit per epoch and per miner, rooting the jobs it revealed (reveal_marker.py).
const (
	MarkerDomain       = revealmark.Domain
	MarkerKind         = "revealmark"
	EpochBlocksDefault = 600
)

func Leaf(job string) []byte              { return revealmark.Leaf(job) }
func uniqueSorted(jobs []string) []string { return revealmark.UniqueSorted(jobs) }
func MerkleRoot(jobs []string) string     { return revealmark.MerkleRoot(jobs) }

// EpochOf is the epoch of a height (reveal_marker.py::epoch_of).
func EpochOf(height, blocks uint64) uint64 { return height / blocks }

// MarkerKey is the commit key of a marker (reveal_marker.py::marker_key).
func MarkerKey(epoch uint64, miner string) string {
	return fmt.Sprintf("e%d__reveals__%s", epoch, miner)
}

// ListKey is the relay key of a marker's job list (reveal_marker.py::list_key).
func ListKey(epoch uint64, miner string) string {
	return fmt.Sprintf("markerlist__e%d__%s", epoch, miner)
}
