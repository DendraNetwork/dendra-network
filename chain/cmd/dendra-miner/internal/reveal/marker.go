package reveal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
)

// The reveal marker: one commit per epoch and per miner, rooting the jobs it revealed (reveal_marker.py).
const (
	MarkerDomain       = "dendra/revealmark/v1"
	MarkerKind         = "revealmark"
	EpochBlocksDefault = 600
)

func hashOf(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// Leaf is H(0x00 || domain || job id) (reveal_marker.py::leaf).
func Leaf(job string) []byte { return hashOf([]byte{0}, []byte(MarkerDomain), []byte(job)) }

func uniqueSorted(jobs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, j := range jobs {
		if !seen[j] {
			seen[j] = true
			out = append(out, j)
		}
	}
	sort.Strings(out)
	return out
}

// MerkleRoot is the hex root over the deduplicated, sorted jobs, the last node duplicated on an odd count,
// or "" for no job (reveal_marker.py::merkle_root).
func MerkleRoot(jobs []string) string {
	jobs = uniqueSorted(jobs)
	if len(jobs) == 0 {
		return ""
	}
	cur := make([][]byte, len(jobs))
	for i, j := range jobs {
		cur[i] = Leaf(j)
	}
	for len(cur) > 1 {
		var next [][]byte
		for i := 0; i < len(cur); i += 2 {
			a, b := cur[i], cur[i]
			if i+1 < len(cur) {
				b = cur[i+1]
			}
			next = append(next, hashOf([]byte{1}, a, b))
		}
		cur = next
	}
	return hex.EncodeToString(cur[0])
}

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
