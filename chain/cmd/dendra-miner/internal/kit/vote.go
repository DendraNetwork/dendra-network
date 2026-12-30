package kit

import (
	"fmt"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// VotedMinimum reads a query pinned to height. Only omitted proto3 fields are zero.
// A vote is independent of the relay announcement and never changes judge policy.
func VotedMinimum(params wire.Object, height int64, now time.Time) wire.Object {
	current, a := wire.ZeroUint(params, "min_kit_version")
	next, b := wire.ZeroUint(params, "next_min_kit_version")
	start, c := wire.ZeroUint(params, "next_min_kit_version_height")
	if params == nil || height <= 0 || !a || !b || !c || (next == 0) != (start == 0) {
		return nil
	}
	return wire.Object{"at": uint64(now.Unix()), "height": uint64(height), "min_kit_version": current, "next_min_kit_version": next, "next_min_kit_version_height": start}
}

// VoteEvery is how often the voted minimum is read: a vote is known days before the block where it applies. A reading
// counts for three times as long.
const VoteEvery = 10 * time.Minute

// VoteNotice returns the text, whether this kit needs an update and whether the reading is complete.
func VoteNotice(block wire.Object, now time.Time) (string, bool, bool) {
	vote := wire.Obj(block["vote"])
	mine, m := wire.UintValue(block["version"])
	at, a := wire.UintValue(vote["at"])
	height, h := wire.UintValue(vote["height"])
	current, c := wire.UintValue(vote["min_kit_version"])
	next, n := wire.UintValue(vote["next_min_kit_version"])
	start, s := wire.UintValue(vote["next_min_kit_version_height"])
	if !m || !a || !h || !c || !n || !s || mine == 0 || height == 0 || (next == 0) != (start == 0) || at > uint64(now.Unix()+15) || int64(at) < now.Unix()-int64(3*VoteEvery/time.Second) {
		return "The voted minimum kit is unknown. Check the node and the next status report.", false, false
	}
	if next > 0 && height >= start {
		current = next
	}
	text := fmt.Sprintf("At block %d the minimum kit %d is in force. This miner runs kit %d.", height, current, mine)
	needs := mine < current
	if next > 0 && height < start {
		left := start - height
		unit := "blocks"
		if left == 1 {
			unit = "block"
		}
		text += fmt.Sprintf(" The vote sets minimum kit %d at block %d (%d %s left, about %.0f seconds at %d seconds per block).", next, start, left, unit, float64(left)*float64(chaintime.TargetBlockSeconds), chaintime.TargetBlockSeconds)
		needs = needs || mine < next
	}
	if needs {
		text += " Open Updates and install a signed release that meets the minimum."
	}
	return text, needs, true
}
