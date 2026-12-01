package keeper_test

import (
	"errors"
	"testing"

	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// R169: GPU presence is paid rate x min(stake, cap) / cap x min(1, the share of challenges passed). The
// source sends the share in millionths; with 24 challenges and one forgiven, the shares are those of the
// x/jobs bench (presence_prorata_test.go there): 18 of 23 passed, all 23, and the last one only. A full pay
// of 100 then gives 78, 100 and 4 (one division, rounded down).
func TestPresenceGPUPaysTheShareOfChallengesPassed(t *testing.T) {
	p := launchPresence()
	p.Presence.GpuRatePerEpoch = 100
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	sixHours, oneHour, lastOnly, none := acct("six-hours-out"), acct("one-hour-out"), acct("last-challenge"), acct("no-challenge")
	full := p.Presence.GpuStakeCap
	f.src.asSent = true
	f.src.claims = []types.GPUPresence{
		{Address: sixHours, OwnStake: full, PassedPpm: 18 * types.FullPresencePpm / 23},
		{Address: oneHour, OwnStake: full, PassedPpm: types.FullPresencePpm},
		{Address: lastOnly, OwnStake: full, PassedPpm: types.FullPresencePpm / 23},
		{Address: none, OwnStake: full, PassedPpm: 0},
	}
	ev := f.epoch(t)
	require.Equal(t, "paid", ev["gpu"])
	require.Equal(t, uint64(78), f.bank.bal(f.ctx, sixHours), "18 of 23: 100 x 18 / 23, rounded down")
	require.Equal(t, uint64(100), f.bank.bal(f.ctx, oneHour), "one hour out, forgiven: the whole epoch")
	require.Equal(t, uint64(4), f.bank.bal(f.ctx, lastOnly), "the last challenge only: 100 / 23, rounded down")
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, none), "no challenge passed, nothing paid")
	f.requireBacked(t)
}

// R169: MsgUpdateParams of x/emission asks the presence source whether it can measure an epoch that pays
// GPU presence, and refuses one it cannot.
func TestPresenceEpochTheSourceCannotMeasureIsRefused(t *testing.T) {
	p := launchPresence()
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	ms := keeper.NewMsgServerImpl(f.k)
	authority, err := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()).BytesToString(f.k.GetAuthority())
	require.NoError(t, err)

	f.src.epochErr = errors.New("not a whole number of availability windows")
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.ErrorContains(t, err, "not a whole number of availability windows")

	f.src.epochErr = nil
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	require.Equal(t, []uint64{p.EpochBlocks, p.EpochBlocks}, f.src.checked, "the source was asked for the epoch of the vote")

	off := p
	off.Presence = &types.PresenceParams{}
	*off.Presence = *p.Presence
	off.Presence.GpuEnabled = false
	f.src.epochErr = errors.New("would refuse")
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: off})
	require.NoError(t, err, "GPU presence not paid: nothing to measure")
}
