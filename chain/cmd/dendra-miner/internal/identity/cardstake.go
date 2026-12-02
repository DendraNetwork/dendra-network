package identity

import (
	"encoding/json"
	"math/big"
	"math/bits"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The chain's required stake (x/jobs/keeper/stake.go::requiredStake), and the card attestor (R227). Since R273 every
// registration carries the stake the chain requires at its time (register.go::Attempt, arrival.go::ReadRoleStake); a
// card no longer lowers it, it keeps a registration under min_stake out of the registration cap
// (x/jobs/keeper/registration_cap.go::admitRegistration, validCard). The kit's copy of the rule below is the fallback
// of a chain whose binary has no required-stake query, held to the chain's vectors.

// Attester asks the card attestor for this identity's statement (internal/cardattest.Client). Attest is true only for
// a statement read on the chain: recorded, naming this identity's address and still in force; anything else, the
// attestor's "not attested" included, is false.
type Attester interface {
	Configured() bool
	Attest() bool
}

// OpenPhase is the part of the chain's open phase requiredStake reads (x/jobs/types/params.pb.go::OpenPhaseParams).
type OpenPhase struct {
	Enabled                   bool
	EntryStake                uint64
	RampStart, RampEnd, EndAt int64
}

// StakeParams are the params requiredStake reads.
type StakeParams struct {
	MinStake uint64
	Open     OpenPhase
}

// LowStakeMargin is how far past the latest block a registration reads the required stake, in seconds. The required stake
// only rises with time (Validate keeps the entry stake at or below min_stake), so a registration landing within it
// carries at least what the chain requires then.
const LowStakeMargin = 300

// RequiredStake is x/jobs/keeper/stake.go::requiredStake, line for line: min_stake, or during the open phase the
// entry stake rising in a straight line to min_stake between ramp_start_time and ramp_end_time, in 128 bits
// (testdata/required_stake_vectors.json, read by the keeper's required_stake_vectors_test.go too).
func RequiredStake(minStake uint64, o OpenPhase, now int64) uint64 {
	if !(o.Enabled && now < o.EndAt) || now >= o.RampEnd {
		return minStake
	}
	if now <= o.RampStart || o.EntryStake >= minStake {
		return o.EntryStake
	}
	span := gap(o.RampEnd, o.RampStart)
	elapsed := gap(now, o.RampStart)
	hi, lo := bits.Mul64(minStake-o.EntryStake, elapsed)
	if hi >= span {
		// The chain's Div64 cannot meet this (elapsed < span); the kit never divides past it: min_stake.
		return minStake
	}
	q, _ := bits.Div64(hi, lo, span)
	return o.EntryStake + q
}

// gap is hi - lo for hi > lo, as an unsigned span: exact when the difference does not fit an int64, as the chain's
// uint64(RampEndTime - RampStartTime) is (x/jobs/types/params_stake.go keeps only ramp_start <= ramp_end <= end).
func gap(hi, lo int64) uint64 {
	return new(big.Int).Sub(big.NewInt(hi), big.NewInt(lo)).Uint64()
}

// ParseStakeParams reads `dendrad query jobs params --output json`: min_stake, and the open phase when the params
// carry one. A field the answer omits is the proto3 zero, as autocli writes the params (zeros omitted) and as
// MinStake reads min_stake; a field present and not a value of its type is not read, and nothing is.
func ParseStakeParams(out []byte) (StakeParams, bool) {
	d, err := wire.Parse(out)
	if err != nil {
		return StakeParams{}, false
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return StakeParams{}, false
	}
	min, ok := wire.ZeroUint(p, "min_stake")
	if !ok {
		return StakeParams{}, false
	}
	sp := StakeParams{MinStake: min}
	raw, present := p["open_phase"]
	if !present || raw == nil {
		return sp, true
	}
	o := wire.Obj(raw)
	if o == nil {
		return StakeParams{}, false
	}
	if v, present := o["enabled"]; present {
		b, isBool := v.(bool)
		if !isBool {
			return StakeParams{}, false
		}
		sp.Open.Enabled = b
	}
	entry, ok := wire.ZeroUint(o, "entry_stake_udndr")
	if !ok {
		return StakeParams{}, false
	}
	sp.Open.EntryStake = entry
	for _, f := range []struct {
		name string
		into *int64
	}{{"ramp_start_time", &sp.Open.RampStart}, {"ramp_end_time", &sp.Open.RampEnd}, {"end_time", &sp.Open.EndAt}} {
		n, ok := zeroInt(o, f.name)
		if !ok {
			return StakeParams{}, false
		}
		*f.into = n
	}
	return sp, true
}

// zeroInt reads field as a signed 64-bit integer, written as digits (a string or a JSON number); omitted is 0.
func zeroInt(d wire.Object, field string) (int64, bool) {
	v, present := d[field]
	if !present {
		return 0, true
	}
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = string(x)
	default:
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// BlockTime is the time of the node's latest block, in unix seconds; ok false when it is not read or the node is
// catching up (its latest block is then not the chain's).
func BlockTime(c *chaincli.Chain) (int64, bool) {
	s := c.Status()
	if s == nil {
		return 0, false
	}
	if v, present := s["catching_up"]; present {
		if b, isBool := v.(bool); !isBool || b {
			return 0, false
		}
	}
	at, err := time.Parse(time.RFC3339Nano, wire.Text(s["latest_block_time"]))
	if err != nil || at.Unix() <= 0 {
		return 0, false
	}
	return at.Unix(), true
}

// RenewCard asks the attestor again for an identity registered under min_stake: its welcome keeps its privileges only
// while its card is valid (x/jobs/keeper/stake.go::welcomeAdmitted). It says whether it asked; nothing is asked at or
// above min_stake, with the registry or min_stake not read, or without an attestor.
func (r *Registrar) RenewCard() bool {
	if r.Attest == nil || !r.Attest.Configured() {
		return false
	}
	rec := Registry(r.Chain, r.ID)
	if rec.State != RegistryPresent {
		return false
	}
	minStake, ok := MinStake(r.Chain)
	if !ok || rec.Stake >= minStake {
		return false
	}
	r.Attest.Attest()
	return true
}
