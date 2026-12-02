package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Optimistic mode requires the full hold (R114): Params.Validate refuses verification_mode 1 with hold_bps
// below 10000 (types/params_mode1_full_hold_test.go::TestMode1RequiresTheFullHold). This bench holds the two
// paths that install parameters to that rule, the vote (msg_update_params.go::UpdateParams) and the genesis
// import (genesis.go::InitGenesis, which InitChain calls without GenesisState.Validate): a path that stopped
// calling Validate would install a partial hold, whose part paid at settlement escapes the clawback.
func TestMode1FullHoldOnTheParamsWritePaths(t *testing.T) {
	// The reference optimistic set of types/params_mode1_crosschecks_test.go::mode1Coherent, at a given hold.
	mode1 := func(hold uint64) types.Params {
		p := keeper.RedundantTestParams()
		p.VerificationMode = 1
		p.AuditSampleBps = 1000
		p.DisputeWindow = 10
		p.AuditResolveTimeout = 120
		p.DisputeBond = 1000
		p.CommitteeRevealDelay = 1
		p.HoldBps = hold
		return p
	}
	// The vote starts from a network already in mode 1 with the full hold, as a genesis or an upgrade installs
	// it: a vote does not change verification_mode (g8_mode_vote_test.go::TestG8S1R1_AVoteMayNotChangeTheMode),
	// so the hold rule is reached by a vote that keeps mode 1. The base audits 20%, the votes 10%: a refused
	// vote leaves the 20%.
	base := mode1(10000)
	base.AuditSampleBps = 2000
	vote := func(hold uint64) (types.Params, error) {
		f := initFixture(t)
		require.NoError(t, f.keeper.Params.Set(f.ctx, base))
		authority, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
		require.NoError(t, err)
		_, err = keeper.NewMsgServerImpl(f.keeper).UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: mode1(hold)})
		stored, gErr := f.keeper.Params.Get(f.ctx)
		require.NoError(t, gErr)
		return stored, err
	}
	genesis := func(hold uint64) (types.Params, bool, error) {
		f := initFixture(t)
		require.NoError(t, f.keeper.Params.Remove(f.ctx))
		err := f.keeper.InitGenesis(f.ctx, types.GenesisState{Params: mode1(hold)})
		has, hErr := f.keeper.Params.Has(f.ctx)
		require.NoError(t, hErr)
		if !has {
			return types.Params{}, false, err
		}
		stored, gErr := f.keeper.Params.Get(f.ctx)
		require.NoError(t, gErr)
		return stored, true, err
	}

	for _, hold := range []uint64{0, 1, 5000, 9999} {
		stored, err := vote(hold)
		require.ErrorContains(t, err, "hold_bps", "the vote of mode 1 with hold_bps=%d is refused by the hold rule", hold)
		require.Equal(t, base.HoldBps, stored.HoldBps, "hold_bps=%d: the vote installed nothing", hold)
		require.Equal(t, base.AuditSampleBps, stored.AuditSampleBps, "hold_bps=%d: the vote installed nothing", hold)

		_, has, err := genesis(hold)
		require.ErrorContains(t, err, "hold_bps", "a genesis of mode 1 with hold_bps=%d is refused at load time", hold)
		require.False(t, has, "hold_bps=%d: the genesis installed no params", hold)
	}

	stored, err := vote(10000)
	require.NoError(t, err, "the full hold is the one value mode 1 accepts, by a vote")
	require.Equal(t, uint64(1), stored.VerificationMode)
	require.Equal(t, uint64(10000), stored.HoldBps)
	require.Equal(t, uint64(1000), stored.AuditSampleBps, "witness: the vote is applied")
	stored, has, err := genesis(10000)
	require.NoError(t, err, "the full hold is the one value mode 1 accepts, at genesis")
	require.True(t, has)
	require.Equal(t, uint64(1), stored.VerificationMode)
	require.Equal(t, uint64(10000), stored.HoldBps)
}
