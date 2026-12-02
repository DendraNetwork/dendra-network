package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Four policy constants become bounded parameters.
//
// Each was a Go constant with a comment admitting the debt ("to be made governable through params
// later", committee.go; "stays a Go constant until the next regeneration window", audit_committee.go).
// The regeneration happened at epoch 14, so the debt is paid here, on the module's standard dormant
// pattern: 0 selects the compiled value, which is why the constants stay. They are the defaults, and a
// genesis that omits the fields behaves byte for byte as before. `Params.Validate` bounds a posted value.
//
// One constant keeps its old meaning under a new name, which is where a misreading would be costly.
// Two sites used `CommitteeSize` not as the size of the work committee but as an absolute floor on a
// redo jury (msg_server_adjudicate.go, redo_committee.go). Governing the work committee down to 1,
// legitimate in optimistic mode where only the primary is paid, must not lower a jury floor as a side
// effect, so those sites read `redoQuorumFloor` instead, frozen at the value they always had. Since G154
// the redo jury is tallied like the audit jury (antievasion.go::juryTally), and only the draw reads it
// (redo_committee.go).

// redoQuorumFloor is the absolute floor of a re-adjudication jury. It equals the compiled
// `CommitteeSize` but never follows the governed value: it is not the size of anything governed.
const redoQuorumFloor = 3

func effectiveJobExpiry(p types.Params) int64 {
	if p.JobExpiryBlocks > 0 {
		return int64(p.JobExpiryBlocks)
	}
	return jobExpiryBlocks
}

func effectiveWorkCommitteeSize(p types.Params) int {
	if p.WorkCommitteeSize > 0 {
		return int(p.WorkCommitteeSize)
	}
	return CommitteeSize
}

func effectiveStakeCapMultiple(p types.Params) uint64 {
	if p.AssignmentStakeCapMultiple > 0 {
		return p.AssignmentStakeCapMultiple
	}
	return assignmentStakeCapMultiple
}

func effectiveAuditDrawSize(p types.Params) int {
	if p.AuditCommitteeDrawSize > 0 {
		return int(p.AuditCommitteeDrawSize)
	}
	return auditCommitteeDrawSize
}

// effectiveMinVrfContributorPowerBps is the power bar of the decentralised seed (since epoch 15):
// the governed `committee_min_vrf_power_bps` when it is above 0, otherwise the compiled
// `MinVrfContributorPowerBps`. `Params.Validate` keeps a posted value at or above the compiled bar,
// so governance can raise the bar and never lower it below two thirds of the commit power.
func effectiveMinVrfContributorPowerBps(p types.Params) uint64 {
	if p.CommitteeMinVrfPowerBps > 0 {
		return p.CommitteeMinVrfPowerBps
	}
	return MinVrfContributorPowerBps
}

// workCommitteeSize returns the size of the work committee for a caller that does not already hold the
// params. Unreadable params select the compiled value, the same answer `eligibleAsJuror` gives: the
// behaviour of a chain that never governed the field, never a refusal and never a guess.
func (k Keeper) workCommitteeSize(ctx context.Context) int {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return CommitteeSize
	}
	return effectiveWorkCommitteeSize(p)
}
