package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Test hooks of G125 (welcome_cheat_g125_test.go). Compiled by go test only, like export_test.go. Each one
// drives a shipped function as it is, so that the bench builds on the tree before G125 and is red there by
// assertion.

// AuditDrawForTest exposes the lottery's draw for a seed and a job (audit_sampling.go::auditDraw), so a bench
// picks a job the ordinary rate leaves undrawn, and asserts what the lottery then does with it.
func AuditDrawForTest(seed, jobID string) uint64 { return auditDraw(seed, jobID) }

// RunOptimisticAuditForTest runs the audit lottery of the jobs due at h on this seed, as the end blocker does.
func (k Keeper) RunOptimisticAuditForTest(ctx context.Context, h int64, seed string) error {
	return k.runOptimisticAudit(ctx, h, seed)
}

// ResolveDisputedAuditForTest runs the deadline of an audit (audit_sampling.go::resolveDisputedAudit), the
// path that convicts or vindicates the primary on its jury's verdicts.
func (k Keeper) ResolveDisputedAuditForTest(ctx context.Context, h int64, jobID string, p types.Params) error {
	return k.resolveDisputedAudit(ctx, h, jobID, p, true)
}

// SlashCheatedPrimaryForTest runs the conviction of an audit's primary (antievasion.go::slashCheatedPrimary), the
// path a jury's "invalid" quorum takes on the mainnet's optimistic mode.
func (k Keeper) SlashCheatedPrimaryForTest(ctx context.Context, job *types.Job, p types.Params) error {
	return k.slashCheatedPrimary(ctx, job, p)
}

// CheatConvictForTest runs a cheating sanction as the settlement sites run it
// (msg_server_finalize_job.go, msg_server_verify_semantic.go): slash_leak_bps of the stake, recorded on the job
// when there is one, the held pay forfeited.
func (k Keeper) CheatConvictForTest(ctx context.Context, m *types.Miner, job *types.Job, bps uint64) error {
	return k.slashMiner(ctx, m, minerSlash{
		bps: bps, key: m.MinerId, job: job, record: job != nil, recordID: m.MinerId, recordZero: true, cheat: true,
	})
}
