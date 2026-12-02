package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Test exports of the epoch 16 judges (S5), kept apart from export_test.go so that the chantiers
// that touch the keeper in parallel do not edit the same file.

// OpenSealedRoundForTest drives the round opening the audit anchor performs.
func (k Keeper) OpenSealedRoundForTest(ctx context.Context, juryKey string, h int64, p types.Params) (types.VerdictRound, error) {
	return k.openSealedRound(ctx, juryKey, h, p)
}

// SealedJuryFinalForTest exposes the finality rule both conclusion paths read.
func (k Keeper) SealedJuryFinalForTest(ctx context.Context, juryKey string, h int64, inEndBlock bool) (bool, error) {
	final, _, _, err := k.sealedJuryFinal(ctx, juryKey, h, inEndBlock)
	return final, err
}

// AuditVerdictTallyFullForTest exposes the tally (cheated, valid, voters, invalid votes, seats).
func (k Keeper) AuditVerdictTallyFullForTest(ctx context.Context, jobId, primId string) (bool, bool, int, int, int) {
	cheated, valid, voters, invalid, seats, _, _ := k.auditVerdictTally(ctx, jobId, primId)
	return cheated, valid, voters, invalid, seats
}

// RetainedTotalForTest exposes what the module still retains for a job.
func (k Keeper) RetainedTotalForTest(ctx context.Context, jobId string) uint64 {
	return k.retainedTotal(ctx, jobId)
}
