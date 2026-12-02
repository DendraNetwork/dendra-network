package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G155 at import (scelle-durci, borne-poids-s2). A judges' period is an absolute height, a boundary of the
// emission epoch (msg_server_judge_weights.go::maxPostablePeriod). A zero-height export restarts the heights:
// a last period carried from the former chain then sits far above the new one, every list the service posts is
// refused (a period must be above the last, and no more than one epoch above the block), and the weighted pay
// reads the carried list until the new heights reach it, the freeze G155 removed. Such an import is refused,
// as the served-model heights are (genesis.go::InitGenesis, R7): the state is exported at a height. An import
// at a height keeps the heights, and the live chain's bound carries over with them.

// importJudgePeriods imports a genesis carrying a last judges' period `period` (with one weight in it) and a trap
// root for `rootPeriod` (none at 0), at height `height`, with an emission epoch of `epochBlocks`.
func importJudgePeriods(t *testing.T, height int64, epochBlocks, period, rootPeriod uint64) error {
	t.Helper()
	f := initFixture(t)
	f.emission.epochBlocks = epochBlocks
	gs := types.DefaultGenesis()
	if period > 0 {
		gs.JudgeWeightsPeriod = period
		gs.JudgeWeights = []types.JudgeWeightEntry{{Period: period, MinerId: "judge-a", WeightBps: 5000}}
	}
	if rootPeriod > 0 {
		gs.JudgeTrapRoots = []types.TrapRootEntry{{Period: rootPeriod, Root: g155Root()}}
	}
	require.NoError(t, gs.Validate(), "premise: the genesis passes the stateless check")
	return f.keeper.InitGenesis(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(height), *gs)
}

// A zero-height import (the header height is 0, or 1 with an initial height of 1) is held to the bound of a list
// posted in the first block: at most block 1 plus one emission epoch.
func TestG155_AZeroHeightImportRefusesAPeriodAboveOneEpoch(t *testing.T) {
	const epoch = 100
	for _, h := range []int64{0, 1} {
		require.NoError(t, importJudgePeriods(t, h, epoch, 1+epoch, 0), "height %d: the first block's bound is accepted", h)
		err := importJudgePeriods(t, h, epoch, 2+epoch, 0)
		require.ErrorContains(t, err, "judge_weights_period", "height %d: one above is refused", h)
		require.ErrorContains(t, err, "zero-height", "height %d: the refusal says how to export instead", h)
		// The period of the former chain, the case the refusal is for.
		require.ErrorContains(t, importJudgePeriods(t, h, epoch, 500_000, 0), "judge_weights_period", "height %d", h)
	}
}

// The trap roots name a period under the same bound (MsgPostTrapRoot calls the same checkPeriod).
func TestG155_AZeroHeightImportRefusesATrapRootAboveOneEpoch(t *testing.T) {
	const epoch = 100
	require.NoError(t, importJudgePeriods(t, 0, epoch, 0, 1+epoch))
	require.ErrorContains(t, importJudgePeriods(t, 0, epoch, 0, 2+epoch), "trap root")
}

// A weight entry is bounded on its own: GenesisState.Validate ties it to the last period, but InitChain calls
// InitGenesis without it, so an entry of a far period under no last period reaches the import.
func TestG155_AZeroHeightImportRefusesAWeightEntryAboveOneEpoch(t *testing.T) {
	f := initFixture(t)
	f.emission.epochBlocks = 100
	gs := types.DefaultGenesis()
	gs.JudgeWeights = []types.JudgeWeightEntry{{Period: 500_000, MinerId: "judge-a", WeightBps: 5000}}
	require.Error(t, gs.Validate(), "premise: the stateless check refuses it, and InitChain does not run it")
	require.ErrorContains(t, f.keeper.InitGenesis(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(0), *gs), "judge weight of period")
}

// No bound, no period, as for a post (maxPostablePeriod): an emission epoch of 0 refuses a carried period.
// A genesis without a list, the mainnet one, is not read against the epoch at all.
func TestG155_AZeroHeightImportWithoutAnEpochRefusesAnyPeriod(t *testing.T) {
	require.ErrorContains(t, importJudgePeriods(t, 0, 0, 1, 0), "epoch_blocks is 0")
	require.ErrorContains(t, importJudgePeriods(t, 0, 0, 0, 1), "epoch_blocks is 0")
	require.NoError(t, importJudgePeriods(t, 0, 100, 0, 0), "no list, no trap root: nothing to bound")
}

// At a height the heights go on, and a period the live chain accepted is accepted again, even one more than an
// epoch in force above the import: a list posted at 4001 under an epoch of 1000 names the boundary 5000, and a
// vote then shortens the epoch to 100 before an export at 4002. A bound at the import's own epoch would refuse
// that honest export; the bound of the post (maxPostablePeriod) read the epoch in force when it was written.
func TestG155_AnImportAtAHeightKeepsThePeriodsItCarries(t *testing.T) {
	require.NoError(t, importJudgePeriods(t, 4003, 100, 5000, 5000))
}
