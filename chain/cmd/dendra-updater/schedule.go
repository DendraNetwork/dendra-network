package main

// When a verified release may be applied on this machine: after a delay counted from the first time this
// kit saw it (so that a signed revocation can stop it), then at an offset that spreads the machines of the
// network over a window, so that a bad release does not reach every machine in the same minute. The delay
// is measured on this machine's clock and, when the chain is read, in blocks; the stricter of the two
// holds, since a remote RPC in plain text chooses the height it answers (finding M2 of the kit security
// audit) while the clock is local.

import (
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

const (
	// delayNormal and windowNormal: a normal release applies between 6 h and 18 h after it is first
	// seen, within the day.
	delayNormal  = 6 * time.Hour
	windowNormal = 12 * time.Hour
	// delayUrgent and windowUrgent: an urgent release (its signed statement says so, and it changes no
	// signer) applies within 20 minutes of being seen, so within the hour of its publication with the
	// hourly check.
	delayUrgent  = 0
	windowUrgent = 20 * time.Minute
	// blockSeconds is the target block interval of the chain, x/chaintime's (timeout_commit = "5s" in
	// docker/entrypoint-chain.sh, and the mainnet table's block_interval.seconds, which
	// app/block_interval_table_test.go::TestTargetBlockSecondsIsTheTables holds equal); delayNormalBlocks the
	// normal delay in blocks. Blocks come no faster than that cadence, so the block count is the stricter
	// measure on an honest chain.
	blockSeconds      = int64(chaintime.TargetBlockSeconds)
	delayNormalBlocks = int64(delayNormal/time.Second) / blockSeconds
	// checkEvery is the cadence of the service's passes, shifted per machine by up to checkJitter.
	checkEvery  = time.Hour
	checkJitter = 5 * time.Minute
)

// spread is the offset of this machine for one release: SHA-256 of the kit's own random seed and the tag
// object's id, modulo the window. Bound to the release, so that a machine is not always the first.
func spread(seed []byte, objectID string, window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	h := sha256.Sum256(append(append([]byte{}, seed...), []byte(objectID)...))
	secs := binary.BigEndian.Uint64(h[:8]) % uint64(window/time.Second)
	return time.Duration(secs) * time.Second
}

// seenRelease is a release as this kit first saw it.
type seenRelease struct {
	Tag         string    `json:"tag"`
	FirstSeen   time.Time `json:"first_seen"`
	FirstHeight int64     `json:"first_height"` // -1: the chain was not read
}

// observe records the chain's height on a release seen before: a first height once one is read, and a
// height that went down (no honest chain does) starts the block count again.
func (s *seenRelease) observe(height int64) {
	if height < 0 {
		return
	}
	if s.FirstHeight < 0 || height < s.FirstHeight {
		s.FirstHeight = height
	}
}

// readiness says whether a release may be applied now, and from when by the clock.
type readiness struct {
	Ready      bool
	At         time.Time // first seen + delay + offset
	BlocksLeft int64     // blocks still to come, 0 when the block half holds or is not read
}

func ready(s seenRelease, urgent bool, offset time.Duration, now time.Time, height int64) readiness {
	delay := delayNormal
	if urgent {
		delay = delayUrgent
	}
	r := readiness{At: s.FirstSeen.Add(delay + offset)}
	clock := !now.Before(r.At)
	blocks := true
	if !urgent && s.FirstHeight >= 0 && height >= 0 {
		if got := height - s.FirstHeight; got < delayNormalBlocks {
			blocks = false
			r.BlocksLeft = delayNormalBlocks - got
		}
	}
	r.Ready = clock && blocks
	return r
}

// window is the spread window of a release.
func window(urgent bool) time.Duration {
	if urgent {
		return windowUrgent
	}
	return windowNormal
}

// nextCheck is the time of the service's next pass after now.
func nextCheck(seed []byte, now time.Time) time.Time {
	h := sha256.Sum256(append(append([]byte{}, seed...), []byte("check")...))
	j := time.Duration(binary.BigEndian.Uint64(h[:8])%uint64(2*checkJitter/time.Second))*time.Second - checkJitter
	return now.Add(checkEvery + j)
}
