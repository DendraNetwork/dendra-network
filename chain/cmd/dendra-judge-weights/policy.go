package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The weight list of one period and the root of its traps (README.md, "What it lists" and "Trap root format").

const (
	// uniformWeight is the weight of every listed judge under the launch policy. PostJudgeWeights refuses a weight
	// above 10000 (x/jobs/keeper/msg_server_judge_weights.go::PostJudgeWeights).
	uniformWeight = 10000
	// maxEntries is the chain's bound on one list (x/jobs/keeper/msg_server_judge_weights.go::maxJudgeWeightEntries).
	maxEntries = 1000
	// trapDomain separates this root from every other hash, and the period in the preimage separates two periods.
	trapDomain = "dendra-judge-traps/v1"
)

// candidates is who can be paid at the next boundary, read at the snapshot height: the units already counted
// (JudgeSeatUnits) and the seats of the sealed juries still open (their anchored members and their seal holders). A
// unit is born of a sealed reveal only (x/jobs/keeper/judge_pay.go::noteJudgeSeat, called by
// x/jobs/keeper/msg_server_verdict.go::RevealVerdict), and a reveal needs a seal on an anchored seat.
type candidates struct {
	units map[string]uint64
	seats map[string]bool
}

// list is a weight list ready to post, with what the cap left out.
type list struct {
	entries []jobstypes.JudgeWeight
	// cutHolders counts the judges with units the cap left out: their share goes to the listed judges.
	cutHolders int
	// cutSeats counts the open seats without units the cap left out.
	cutSeats int
}

// uniformList lists every candidate at weight 10000. Under the cap, the judges with units come first (most units
// first, then by id), then the open seats by id; the end is cut. An id with no unit and no open seat earns nothing
// before the boundary and is not listed.
func uniformList(c candidates) list {
	type holder struct {
		id    string
		units uint64
	}
	var holders []holder
	for id, u := range c.units {
		if id != "" && u > 0 {
			holders = append(holders, holder{id, u})
		}
	}
	sort.Slice(holders, func(i, j int) bool {
		if holders[i].units != holders[j].units {
			return holders[i].units > holders[j].units
		}
		return holders[i].id < holders[j].id
	})
	var seats []string
	for id, ok := range c.seats {
		if ok && id != "" && c.units[id] == 0 {
			seats = append(seats, id)
		}
	}
	sort.Strings(seats)
	var out list
	for _, h := range holders {
		if len(out.entries) == maxEntries {
			out.cutHolders++
			continue
		}
		out.entries = append(out.entries, jobstypes.JudgeWeight{MinerId: h.id, WeightBps: uniformWeight})
	}
	for _, id := range seats {
		if len(out.entries) == maxEntries {
			out.cutSeats++
			continue
		}
		out.entries = append(out.entries, jobstypes.JudgeWeight{MinerId: id, WeightBps: uniformWeight})
	}
	return out
}

// trapRoot is hex(sha256("dendra-judge-traps/v1\nperiod=<period>\n" + one line "<trap id>\n" per trap, sorted, each
// once)). No trap gives the hash of the header alone. A trap id holding a line break is refused: it would let two
// different sets give one preimage.
func trapRoot(period uint64, traps []string) (string, error) {
	if period == 0 {
		return "", errors.New("period must be above 0")
	}
	ids := append([]string(nil), traps...)
	sort.Strings(ids)
	h := sha256.New()
	h.Write([]byte(trapDomain + "\nperiod=" + strconv.FormatUint(period, 10) + "\n"))
	for i, id := range ids {
		if id == "" || strings.ContainsAny(id, "\r\n") {
			return "", errors.New("a trap id is empty or holds a line break")
		}
		if i > 0 && ids[i-1] == id {
			continue
		}
		h.Write([]byte(id + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
