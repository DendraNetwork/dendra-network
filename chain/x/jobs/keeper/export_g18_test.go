package keeper

import "context"

// G18 hooks (job_prune.go).

// The compiled bounds of the deletion pass.
const (
	PruneMaxPerBlockForTest     = pruneMaxPerBlock
	PruneScanMaxPerBlockForTest = pruneScanMaxPerBlock
	PruneMaxKeysPerBlockForTest = pruneMaxKeysPerBlock
	PruneAuditScanMaxForTest    = pruneAuditScanMax
)

// ErrAuditLotteryTooLongForTest is the error of a pass whose audit lottery queue is too long to read.
var ErrAuditLotteryTooLongForTest = errAuditLotteryTooLong

// PruneReportForTest is what one pass did: jobs deleted, jobs kept for an obligation, queue entries that
// named no finished job, commit keys read to delete them, and the error that stopped the pass, if any.
type PruneReportForTest struct {
	Deleted, Kept, Stray, Keys int
	Err                        error
}

// PruneFinishedJobsForTest runs the deletion pass of the end blocker at height h.
func (k Keeper) PruneFinishedJobsForTest(ctx context.Context, h int64) PruneReportForTest {
	r := k.pruneFinishedJobs(ctx, h)
	return PruneReportForTest{Deleted: r.deleted, Kept: r.kept, Stray: r.stray, Keys: r.keys, Err: r.err}
}

// JobObligationForTest names the obligation that keeps the stored job id, "" when none does, with an empty
// lottery.
func (k Keeper) JobObligationForTest(ctx context.Context, id string) (string, error) {
	job, err := k.Job.Get(ctx, id)
	if err != nil {
		return "", err
	}
	return k.jobObligation(ctx, id, job, nil)
}

// RecordAnswerAnchorForTest is work_committee.go::recordAnswerAnchor (G16).
func (k Keeper) RecordAnswerAnchorForTest(ctx context.Context, jobId string, anchor uint64) error {
	return k.recordAnswerAnchor(ctx, jobId, anchor)
}

// HumanDisputeKeyForTest is the key of the human dispute mark of job `jobId` (redo_committee.go::humanDisputeKey).
func HumanDisputeKeyForTest(jobId string) string { return humanDisputeKey(jobId) }
