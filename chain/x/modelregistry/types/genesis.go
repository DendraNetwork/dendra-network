package types

import (
	"fmt"
	"math"
)

// DefaultGenesis returns the default genesis state
func DefaultGenesis() *GenesisState {
	return &GenesisState{
		Params: DefaultParams(),
	}
}

// Validate performs basic genesis state validation returning an error upon any failure. It applies to
// the models laid down at genesis the same record rules as `MsgRegisterModel`, and the cross-record
// rules that do not depend on a height: unique ids, references to known ids, one judge or embedding
// model per activation height, and no two records carrying the same weights digest or the same weights
// merkle root over overlapping activity (`activityOverlaps`), a record's activity ending at the earlier of
// its sunset and its revocation.
//
// The overlap is the rule `RegisterModel` builds, written without a height: it admits a second record on
// the same weights only once the first is no longer declarable, so after its end or its revocation, and
// the second activates at or after the height of its registration, so after that end too. A state the
// messages produce therefore always loads, and an end or a revocation that is not reached at the other's
// activation is still refused.
func (gs GenesisState) Validate() error {
	if err := gs.Params.Validate(); err != nil {
		return err
	}
	byId := map[string]Model{}
	for _, m := range gs.Models {
		if err := m.ValidateBasic(); err != nil {
			return fmt.Errorf("genesis model: %w", err)
		}
		if _, dup := byId[m.Id]; dup {
			return fmt.Errorf("duplicate model id in genesis: %s", m.Id)
		}
		byId[m.Id] = m
	}
	schedule := map[ScheduleSlot]string{}
	digests := map[string][]Model{}
	roots := map[string][]Model{}
	for _, m := range gs.Models {
		if m.Replaces != "" {
			prev, ok := byId[m.Replaces]
			if !ok {
				return fmt.Errorf("genesis model %s replaces an unknown model %s", m.Id, m.Replaces)
			}
			if prev.Kind != m.Kind {
				return fmt.Errorf("genesis model %s replaces %s of another kind", m.Id, m.Replaces)
			}
		}
		if m.BaseModelId != "" {
			if _, ok := byId[m.BaseModelId]; !ok {
				return fmt.Errorf("genesis model %s has an unknown base model %s", m.Id, m.BaseModelId)
			}
		}
		if IsScheduledKind(m.Kind) {
			slot := ScheduleSlot{Kind: m.Kind, ActivateHeight: m.ActivateHeight}
			if other, taken := schedule[slot]; taken {
				return fmt.Errorf("genesis models %s and %s: two %s models activate at height %d",
					other, m.Id, m.Kind, m.ActivateHeight)
			}
			schedule[slot] = m.Id
		}
		for _, d := range m.PayloadDigests() {
			for _, other := range digests[d] {
				if activityOverlaps(other, m) {
					return fmt.Errorf("genesis models %s and %s carry the same weights %s over overlapping activity", other.Id, m.Id, d)
				}
			}
			digests[d] = append(digests[d], m)
		}
		for _, r := range m.PayloadMerkleRoots() {
			for _, other := range roots[r] {
				if activityOverlaps(other, m) {
					return fmt.Errorf("genesis models %s and %s carry the same merkle root %s over overlapping activity", other.Id, m.Id, r)
				}
			}
			roots[r] = append(roots[r], m)
		}
	}
	return nil
}

// activityOverlaps reports whether two records are active at a common height (`Model.ActiveAt`): each is
// active on [activate_height, activityEnd), and two such intervals meet when the later start is before the
// earlier end. The form holds for an empty interval too, a record revoked before its activation.
func activityOverlaps(a, b Model) bool {
	start, end := a.ActivateHeight, activityEnd(a)
	if b.ActivateHeight > start {
		start = b.ActivateHeight
	}
	if e := activityEnd(b); e < end {
		end = e
	}
	return start < end
}

// activityEnd is the first height at which a record is no longer active: the earlier of its sunset and its
// revocation, either 0 meaning none, and no end at all when both are 0.
func activityEnd(m Model) int64 {
	end := int64(math.MaxInt64)
	if m.SunsetHeight != 0 && m.SunsetHeight < end {
		end = m.SunsetHeight
	}
	if m.RevokedHeight != 0 && m.RevokedHeight < end {
		end = m.RevokedHeight
	}
	return end
}

// ScheduleSlot is one entry of the schedule of a judge or embedding kind.
type ScheduleSlot struct {
	Kind           ModelKind
	ActivateHeight int64
}
