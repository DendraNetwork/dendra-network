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

// Mirror the chain's stake calculation only when it lacks the required-stake query.

// Attester requests a card statement for the registering identity.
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

type StakeParams struct {
	MinStake uint64
	Open     OpenPhase
}

// Allow time for inclusion when calculating stake on the rising part of the ramp.
const LowStakeMargin = 300

// RequiredStake mirrors the chain's linear ramp with wide intermediate arithmetic.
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

// ParseStakeParams reads the parameters needed to compute the stake locally.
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

// RenewCard requests renewal only for a registered miner relying on the stake exemption.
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
