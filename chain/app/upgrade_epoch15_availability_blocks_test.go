package app

import (
	"testing"
	"time"

	"cosmossdk.io/collections"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The epoch 15 plan next to an availability boundary, through the real FinalizeBlock and Commit. This binary
// registers no plan: on an epoch 14 state with the plan pending it refuses the first block it is given, wherever
// the plan's height falls, and the state the epoch 14 binary committed (its challenge, its roll height, the miners
// counted available) stays as it was. Windows of 4 blocks, a deadline of 2.

// availUpgradeArm arms availability on the head state, stores the challenge an epoch 14 binary would
// have rolled, and registers one bonded miner. It returns the miner's operator.
func availUpgradeArm(t *testing.T, c *guardChain) string {
	t.Helper()
	ctx := c.headCtx()
	p, err := c.app.JobsKeeper.Params.Get(ctx)
	require.NoError(t, err)
	p.AvailEpochBlocks = 4
	p.AvailDeadlineBlocks = 2
	require.NoError(t, c.app.JobsKeeper.Params.Set(ctx, p))
	require.NoError(t, c.app.JobsKeeper.AvailChallenge.Set(ctx, "rolled-by-epoch-14"))
	op := sdk.AccAddress([]byte("avail-upgrade-oper01")).String()
	require.NoError(t, c.app.JobsKeeper.Miner.Set(ctx, "mAvail", jobstypes.Miner{MinerId: "mAvail", Creator: op, Operator: op, Stake: p.MinStake}))
	return op
}

func availUpgradeBlocks(t *testing.T, c *guardChain, from, to int64) {
	t.Helper()
	for h := from; h <= to; h++ {
		_, err := c.block(h, guardStart.Add(time.Duration(h)*time.Second))
		require.NoError(t, err, "block %d", h)
		c.commit(t)
	}
}

// availState is what the availability rules keep in the committed state.
type availState struct {
	challenge      string
	rollHeight     int64
	rolled         bool
	available      []bool // epochs 0 to 3, miner mAvail
	committedBlock int64
}

func readAvailState(t *testing.T, c *guardChain) availState {
	t.Helper()
	ctx := c.headCtx()
	s := availState{committedBlock: c.app.LastBlockHeight()}
	var err error
	s.challenge, err = c.app.JobsKeeper.AvailChallenge.Get(ctx)
	require.NoError(t, err)
	s.rollHeight, err = c.app.JobsKeeper.AvailChallengeHeight.Get(ctx)
	if err != nil {
		require.ErrorIs(t, err, collections.ErrNotFound)
	} else {
		s.rolled = true
	}
	for e := int64(0); e < 4; e++ {
		has, err := c.app.JobsKeeper.Available.Has(ctx, collections.Join(e, "mAvail"))
		require.NoError(t, err)
		s.available = append(s.available, has)
	}
	return s
}

// Each case replaces a test of the plan's handler at that height, written when this binary applied the plan:
// TestUpgradeEpoch15PlanOnAnAvailabilityBoundaryRealBlocks, TestUpgradeEpoch15PlanOneBlockBeforeAnAvailabilityBoundaryRealBlocks
// and TestUpgradeEpoch15HaltAfterAnAvailabilityBoundaryRealBlocks.
func TestUpgradeEpoch15NextToAnAvailabilityBoundaryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name            string
		committed, plan int64
		dropRollHeight  bool
	}{
		{"the plan height is the boundary", 3, 4, false},
		{"the plan height is one block before the boundary", 2, 3, false},
		// The epoch 14 binary rolled block 4 without a roll height, removed here after the commit to leave that state.
		{"the plan height is one block after the boundary", 4, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newGuardChain(t, dbm.NewMemDB(), guardStart)
			availUpgradeArm(t, c)
			availUpgradeBlocks(t, c, 2, tc.committed)
			if tc.dropRollHeight {
				require.NoError(t, c.app.JobsKeeper.AvailChallengeHeight.Remove(c.headCtx()))
			}
			c.toEpoch(t, "epoch 14")
			c.schedulePlan(t, UpgradeEpoch15, tc.plan)
			before := readAvailState(t, c)
			working := c.app.CommitMultiStore().WorkingHash()

			_, err := c.block(tc.committed+1, guardStart.Add(time.Duration(tc.committed+1)*time.Second))
			requireNewGenesisRefusal(t, err, "module jobs at version 1 and this binary runs version 5")
			require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")
			require.Equal(t, before, readAvailState(t, c), "the availability state the epoch 14 binary committed is unchanged")
		})
	}
}

// Optimistic execution and replay give the same refusal on the boundary block at the plan's height, and neither
// writes it. Replaces TestUpgradeEpoch15PlanOnAnAvailabilityBoundaryOptimisticAndReplayAgree, written when this
// binary applied the plan.
func TestUpgradeEpoch15PlanOnAnAvailabilityBoundaryOptimisticAndReplayRefuse(t *testing.T) {
	state, valSet := guardGenesis(t)
	mk := func() *guardChain {
		c := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, valSet)
		availUpgradeArm(t, c)
		availUpgradeBlocks(t, c, 2, 3)
		c.toEpoch(t, "epoch 14")
		c.schedulePlan(t, UpgradeEpoch15, 4)
		return c
	}
	at := guardStart.Add(4 * time.Second)
	hash := guardHash("block 4")
	replay := mk()
	working := replay.app.CommitMultiStore().WorkingHash()
	_, ea := replay.blockOf(4, at, hash)
	optimistic := mk()
	optimistic.propose(t, 4, at, hash)
	_, eb := optimistic.blockOf(4, at, hash)
	requireNewGenesisRefusal(t, ea, "module jobs at version 1")
	require.Error(t, eb)
	require.Equal(t, ea.Error(), eb.Error())
	require.Equal(t, working, replay.app.CommitMultiStore().WorkingHash())
	require.Equal(t, working, optimistic.app.CommitMultiStore().WorkingHash())
}

// An export after the boundary, imported at the next height: the roll height is not carried, and the
// first roll of the imported chain writes it.
func TestUpgradeEpoch15RollHeightIsNotExported(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	availUpgradeArm(t, c)
	require.NoError(t, c.app.JobsKeeper.Miner.Remove(c.headCtx(), "mAvail"))
	availUpgradeBlocks(t, c, 2, 4)
	exp, err := c.app.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	n := newGuardApp(t, dbm.NewMemDB())
	require.NoError(t, initGuardChain(n, guardChainID, guardStart, exp.Height, exp.AppState))
	nc := &guardChain{app: n, valSet: c.valSet}
	for h := exp.Height; h <= 8; h++ {
		_, err := nc.block(h, guardStart.Add(time.Duration(h)*time.Second))
		require.NoError(t, err, "height %d", h)
		nc.commit(t)
		if h < 8 {
			_, gErr := n.JobsKeeper.AvailChallengeHeight.Get(nc.headCtx())
			require.ErrorIs(t, gErr, collections.ErrNotFound, "height %d: no roll yet on the imported chain", h)
		}
	}
	rolled, err := n.JobsKeeper.AvailChallengeHeight.Get(nc.headCtx())
	require.NoError(t, err)
	require.Equal(t, int64(8), rolled)
}
