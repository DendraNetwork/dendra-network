package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Adversarial review of s4-mise, GPU presence source. x/emission calls GPUPresence(last, h) from its
// BeginBlock (x/emission/module/module.go::BeginBlock -> RunEpoch), not from an end blocker as
// presence_source.go says. A commit delivered in block h, the epoch block, happens after the call, so it is
// not in the window (last, h]; workedSince of the next window asks for a height > h, so it is not in (h, h']
// either. A miner whose only work of the next window is that commit earns nothing although its stake window
// (reset at h, before the block's transactions) covers it.
func TestReviewS4CommitInTheEpochBlockCountsInNoWindow(t *testing.T) {
	f := initFixture(t)
	at(f, 1, 1_000_000)
	m, addr := stakeMiner(t, f, 1, 5000)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: 5000}))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 50))

	// BeginBlock of block 100: the epoch closes (1, 100].
	at(f, 100, 1_000_100)
	require.Contains(t, presenceOf(t, f, 1, 100), addr.String())
	// Then the transactions of block 100: the miner commits.
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 100))

	// BeginBlock of block 200: the epoch closes (100, 200]. The commit of block 100 is the only work.
	at(f, 200, 1_000_200)
	_, ok := presenceOf(t, f, 100, 200)[addr.String()]
	require.True(t, ok, "the commit of block 100 counts in no window")
}
