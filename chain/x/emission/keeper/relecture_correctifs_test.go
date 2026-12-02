package keeper_test

import (
	"testing"

	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// Adversarial review of the fixes of bffd856, x/emission side of R169.

// N7. gpuClaims keeps, per address, the largest own stake and the largest share, taken from different
// claims. Two claims of one address, one at the cap that passed nothing, one at 1 udndr that passed
// everything, are each worth 0, and together they are paid the full rate.
func TestCorrectifsMergeMixesTheStakeOfOneClaimWithTheShareOfAnother(t *testing.T) {
	p := launchPresence()
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	x := acct("one-address-two-rows")
	f.src.asSent = true
	f.src.claims = []types.GPUPresence{
		{Address: x, OwnStake: p.Presence.GpuStakeCap, PassedPpm: 0},
		{Address: x, OwnStake: 1, PassedPpm: types.FullPresencePpm},
	}
	ev := f.epoch(t)
	t.Logf("gpu=%s paid=%d", ev["gpu"], f.bank.bal(f.ctx, x))
	require.LessOrEqual(t, f.bank.bal(f.ctx, x), uint64(1), "paid the full rate for two claims each worth nothing")
}

// N8. A vote that shortens the emission epoch, passed when h - last is already above the new length, fires
// the epoch at once over (last, h]: a length the x/jobs prorata refuses when it is not whole challenge
// windows (x/jobs/types::CheckPresenceCadence, presence_source.go). GPU presence then pays nothing for it.
func TestCorrectifsShorterEpochVotedAsksForAWindowOfNoWholeChallenges(t *testing.T) {
	p := launchPresence()
	p.EpochBlocks = 240
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	f.epoch(t) // (0, 240]
	ms := keeper.NewMsgServerImpl(f.k)
	authority, err := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()).BytesToString(f.k.GetAuthority())
	require.NoError(t, err)
	short := p
	short.EpochBlocks = 120
	f.ctx = f.ctx.WithBlockHeight(445)
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: short})
	require.NoError(t, err, "the cadence check accepts 120 blocks: 12 windows of 10")
	f.ctx = f.ctx.WithBlockHeight(446)
	require.NoError(t, f.k.RunEpoch(f.ctx))
	t.Logf("window asked of the source after the vote: (%d, %d], %d blocks", f.src.from, f.src.to, f.src.to-f.src.from)
	require.Zero(t, (f.src.to-f.src.from)%10, "the window is not a whole number of challenge windows: the source refuses it")
}
