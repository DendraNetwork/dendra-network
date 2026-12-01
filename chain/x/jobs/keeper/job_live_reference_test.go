package keeper

import (
	"context"
	"errors"
	"math"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The four walks as they stood before G99 (base 805324c68), one walk of every job each, kept verbatim as
// the reference the live-job walks are compared with (job_live_index_test.go). Only the walked collection
// changed in the shipped code; these bodies are the ones it had.

// CheckLiveJobIndexForTest exposes genesis.go::checkLiveJobIndex.
func (k Keeper) CheckLiveJobIndexForTest(ctx context.Context) error { return k.checkLiveJobIndex(ctx) }

// JobIsLiveForTest exposes job_live.go::jobIsLive.
func JobIsLiveForTest(state string) bool { return jobIsLive(state) }

// RefOpenJobFeesForTest is stake.go::openJobFees at the base.
func (k Keeper) RefOpenJobFeesForTest(ctx context.Context, except string) (map[string]uint64, error) {
	out := map[string]uint64{}
	err := k.Job.Walk(ctx, nil, func(id string, job types.Job) (bool, error) {
		if id == except || jobEscrowReturned(job.State) || jobIsResolved(job.State) {
			return false, nil
		}
		if jobIsPaid(job.State) && !jobIsDisputed(job.State) {
			if held, hErr := k.HeldFee.Has(ctx, id); hErr == nil && !held {
				return false, nil
			}
		}
		raw, err := k.WorkCommittee.Get(ctx, id)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return true, err
		}
		if err != nil || raw == "" || raw == emptyWorkCommittee {
			return false, nil
		}
		for _, mid := range strings.Split(raw, ",") {
			if s := out[mid] + job.Fee; s >= out[mid] {
				out[mid] = s
			} else {
				out[mid] = math.MaxUint64
			}
		}
		return false, nil
	})
	return out, err
}

// RefObligationFreezeFloorForTest is stake_queue.go::obligationFreezeFloor at the base.
func (k Keeper) RefObligationFreezeFloorForTest(ctx context.Context, miners map[string]bool) (map[string]int64, error) {
	out := map[string]int64{}
	note := func(minerID, jobID string) {
		var f int64
		if h, err := k.JobPoolFreezeHeight.Get(ctx, jobID); err == nil {
			f = int64(h)
		}
		if cur, ok := out[minerID]; !ok || f < cur {
			out[minerID] = f
		}
	}
	if err := k.HeldFee.Walk(ctx, nil, func(jobID string, _ uint64) (bool, error) {
		if job, err := k.Job.Get(ctx, jobID); err == nil && miners[job.MinerId] {
			note(job.MinerId, jobID)
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	h := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())
	if err := k.AuditCommittee.Walk(ctx, nil, func(key, members string) (bool, error) {
		base := baseJobIdFromCommitteeKey(key)
		if job, err := k.Job.Get(ctx, base); err == nil && jobIsResolved(job.State) {
			return false, nil
		}
		for _, mid := range strings.Split(members, ",") {
			if miners[mid] && k.eligibleAsJuror(ctx, mid, h) {
				note(mid, base)
			}
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Job.Walk(ctx, nil, func(jobID string, job types.Job) (bool, error) {
		if miners[job.MinerId] && jobIsDisputed(job.State) && !jobIsResolved(job.State) {
			note(job.MinerId, jobID)
		}
		if jobIsPaid(job.State) || jobEscrowReturned(job.State) || jobIsResolved(job.State) {
			return false, nil
		}
		var members []string
		if raw, err := k.WorkCommittee.Get(ctx, jobID); err == nil && raw != "" {
			if raw != emptyWorkCommittee {
				members = strings.Split(raw, ",")
			}
		} else if job.MinerId != "" {
			members = []string{job.MinerId}
		}
		for _, mid := range members {
			if !miners[mid] {
				continue
			}
			if has, err := k.Commit.Has(ctx, jobID+"__"+mid); err != nil || has {
				note(mid, jobID)
			}
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// RefHasOpenObligationForTest is miner_vitality.go::hasOpenObligation at the base.
func (k Keeper) RefHasOpenObligationForTest(ctx context.Context, minerId string) (bool, error) {
	open := false
	if err := k.HeldFee.Walk(ctx, nil, func(jobId string, _ uint64) (bool, error) {
		if job, err := k.Job.Get(ctx, jobId); err == nil && job.MinerId == minerId {
			open = true
			return true, nil
		}
		return false, nil
	}); err != nil {
		return true, err
	}
	if open {
		return true, nil
	}
	if k.eligibleAsJuror(ctx, minerId, uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())) {
		if err := k.AuditCommittee.Walk(ctx, nil, func(key string, members string) (bool, error) {
			if !committeeContains(members, minerId) {
				return false, nil
			}
			if job, err := k.Job.Get(ctx, baseJobIdFromCommitteeKey(key)); err == nil && jobIsResolved(job.State) {
				return false, nil
			}
			open = true
			return true, nil
		}); err != nil {
			return true, err
		}
		if open {
			return true, nil
		}
	}
	if err := k.Job.Walk(ctx, nil, func(jobId string, job types.Job) (bool, error) {
		if job.MinerId == minerId && jobIsDisputed(job.State) && !jobIsResolved(job.State) {
			open = true
			return true, nil
		}
		if jobIsPaid(job.State) || jobEscrowReturned(job.State) || jobIsResolved(job.State) {
			return false, nil
		}
		if _, cErr := k.Commit.Get(ctx, jobId+"__"+minerId); cErr == nil {
			open = true
			return true, nil
		}
		return false, nil
	}); err != nil {
		return true, err
	}
	return open, nil
}

// RefBondEscrowedForTest is the second pocket of query_held_summary.go::HeldSummary at the base.
func (k Keeper) RefBondEscrowedForTest(ctx context.Context) (total, count uint64, err error) {
	err = k.Job.Walk(ctx, nil, func(_ string, job types.Job) (bool, error) {
		if job.DisputeBond > 0 && jobIsDisputed(job.State) && !jobIsResolved(job.State) {
			total += job.DisputeBond
			count++
		}
		return false, nil
	})
	return total, count, err
}
