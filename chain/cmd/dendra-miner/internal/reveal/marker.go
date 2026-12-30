package reveal

import (
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/internal/revealmark"
)

// The reveal marker: one commit per epoch and per miner, rooting the jobs it revealed.
const (
	MarkerKind         = "revealmark"
	EpochBlocksDefault = 600
)

func uniqueSorted(jobs []string) []string { return revealmark.UniqueSorted(jobs) }
func MerkleRoot(jobs []string) string     { return revealmark.MerkleRoot(jobs) }

func EpochOf(height, blocks uint64) uint64 { return height / blocks }

func MarkerKey(epoch uint64, miner string) string {
	return fmt.Sprintf("e%d__reveals__%s", epoch, miner)
}

func ListKey(epoch uint64, miner string) string {
	return fmt.Sprintf("markerlist__e%d__%s", epoch, miner)
}
