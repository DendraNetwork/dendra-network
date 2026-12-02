package keeper_test

import (
	"context"
	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"strings"
)

// jobsSurplus counts retained coin liabilities, using wide integer sums so the
// checker cannot hide a deficit through integer wrap.
func jobsSurplus(ctx context.Context, k keeper.Keeper, balance math.Int) (math.Int, error) {
	total := math.ZeroInt()
	add := func(n uint64) { total = total.Add(math.NewIntFromUint64(n)) }
	// msg_server_miner.go::CreateMiner / DeleteMiner: refundable bonds.
	if err := k.Miner.Walk(ctx, nil, func(_ string, miner types.Miner) (bool, error) {
		add(miner.Stake)
		return false, nil
	}); err != nil {
		return math.Int{}, err
	}
	// job_state.go::jobIsPaid / jobEscrowReturned / jobIsDisputed / jobIsResolved.
	if err := k.Job.Walk(ctx, nil, func(_ string, job types.Job) (bool, error) {
		paid := strings.Contains(job.State, "paid") || strings.Contains(job.State, "settled")
		if !paid && !strings.Contains(job.State, "refunded") {
			add(job.Fee)
		}
		if strings.Contains(job.State, "disputed") && !strings.Contains(job.State, "resolved") {
			add(job.DisputeBond)
		}
		return false, nil
	}); err != nil {
		return math.Int{}, err
	}
	// protocol_cut.go::retainCut and msg_server_settle_semantic.go::settleOptimistic, the judges' share
	// included: the module keeps it until payRetainedCut pays it or refundRetainedCut returns it.
	for _, held := range []collections.Map[string, uint64]{k.HeldFee, k.HeldBurn, k.HeldValidatorShare, k.HeldTeamShare, k.HeldTreasuryShare, k.HeldJudgeShare} {
		if err := held.Walk(ctx, nil, func(_ string, n uint64) (bool, error) {
			add(n)
			return false, nil
		}); err != nil {
			return math.Int{}, err
		}
	}
	// stake_queue.go: withdrawn stake waiting for its completion time, owed to the creators.
	if err := k.UnbondingQueue.Walk(ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		add(e.Amount)
		return false, nil
	}); err != nil {
		return math.Int{}, err
	}
	pools, err := k.Pools.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return math.Int{}, err
	}
	// protocol_cut.go::payRetainedCut: retained legacy shares and treasury.
	// MinerPaid, TrainingPaid and HeldDemand are cumulative totals or rights.
	add(pools.Treasury)
	add(pools.Team)
	add(pools.Validators)
	add(pools.MinerLocked)
	surplus := balance.Sub(total)
	if surplus.IsNegative() {
		return surplus, fmt.Errorf("jobs underbacked: balance=%s liabilities=%s deficit=%s", balance, total, surplus.Neg())
	}
	return surplus, nil
}
