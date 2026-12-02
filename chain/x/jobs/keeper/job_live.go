package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The live-job index (G99). Jobs never leave the store, so a walk of the Job collection reads every job
// ever opened, and its cost grows with the history without bound. Four such walks sat on the consensus
// path (stake_queue.go::obligationFreezeFloor in the end blocker, miner_vitality.go::hasOpenObligation at
// exit and eviction, stake.go::openJobFees at every work draw and every OpenJob) and one in the
// HeldSummary query. Each looks for jobs still in flight; a finished job answers none of them. They now
// walk LiveJob, the ids of the jobs jobIsLive accepts, with the same body as before.
//
// The index is written by the Job collection itself (collections.IndexedMap): every Set and Remove of a
// job, from any path, a handler, the end blocker, InitGenesis or a test, updates it in the same write. No
// call site has to remember it.
//
// Its rule is the exact union of what the walks need, so a walk over it answers what the walk over every
// job answered (job_live_index_test.go::TestLiveJobsWalksAnswerAsTheFullWalk):
//   - a disputed job not yet resolved: the primary's obligation (c), the escrowed bond of HeldSummary, and
//     an open fee in openJobFees;
//   - a job neither paid, refunded nor resolved: the committee obligation (d), and an open fee.
//
// openJobFees also counts a paid job, not disputed, whose fee is still held. Such a job is not live; it is
// reached through HeldFee, which holds only the fees still retained (the pass over HeldFee that
// hasOpenObligation and obligationFreezeFloor already make).
func jobIsLive(state string) bool {
	if jobIsResolved(state) {
		return false
	}
	return jobIsDisputed(state) || (!jobIsPaid(state) && !jobEscrowReturned(state))
}

// liveJobIndex keeps set equal to the ids of the live jobs. It reads only the new value, never the old
// one: a job that stops being live is removed, one that is live is (re)written, whatever it was before.
type liveJobIndex struct {
	set collections.KeySet[string]
}

func (i liveJobIndex) Reference(ctx context.Context, id string, job types.Job, _ func() (types.Job, error)) error {
	if jobIsLive(job.State) {
		return i.set.Set(ctx, id)
	}
	return i.set.Remove(ctx, id)
}

func (i liveJobIndex) Unreference(ctx context.Context, id string, _ func() (types.Job, error)) error {
	return i.set.Remove(ctx, id)
}

// jobIndexes lists the indexes of the Job collection: the live jobs (G99) and the finished jobs by finish
// height (G18, job_prune.go::finishedJobIndex).
type jobIndexes struct {
	live     liveJobIndex
	finished finishedJobIndex
}

func (j jobIndexes) IndexesList() []collections.Index[string, types.Job] {
	return []collections.Index[string, types.Job]{j.live, j.finished}
}

// walkLiveJobs visits the live jobs in id order, the order of a walk over the Job collection. An index
// entry whose job is gone is skipped, as the full walk never met it; any other read error stops the walk
// and is returned, so every caller fails closed as it did on a failed walk. An entry whose job is not live
// is skipped too: no write through the collection leaves one, and none of the walks acts on such a job,
// but openJobFees reaches a paid job with a held fee by its second pass, and would count it twice.
func (k Keeper) walkLiveJobs(ctx context.Context, fn func(id string, job types.Job) (bool, error)) error {
	return k.LiveJob.Walk(ctx, nil, func(id string) (bool, error) {
		job, err := k.Job.Get(ctx, id)
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return true, fmt.Errorf("live job %q unreadable: %w", id, err)
		}
		if !jobIsLive(job.State) {
			return false, nil
		}
		return fn(id, job)
	})
}
