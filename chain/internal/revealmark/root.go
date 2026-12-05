// Package revealmark verifies the on-chain commitment to an epoch's revealed jobs.
package revealmark

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

const Domain = "dendra/revealmark/v1"

func hashOf(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// Leaf is H(0x00 || domain || job id) (reveal_marker.py::leaf).
func Leaf(job string) []byte { return hashOf([]byte{0}, []byte(Domain), []byte(job)) }

// UniqueSorted returns the sorted set of job IDs in a marker.
func UniqueSorted(jobs []string) []string {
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
	jobs = UniqueSorted(jobs)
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
