package keeper_test

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of R169: GPU presence paid in proportion to the availability challenges passed in the presence
// window (presence_source.go), with challenges every 10 blocks (an hour, scaled), a deadline of 5 and one
// challenge forgiven, over a window of 24 challenges (240 blocks). x/emission applies the share it is sent
// (x/emission/keeper/presence_prorata_test.go: 18/23, 23/23 and 1/23 of a pay of 100 give 78, 100 and 4).

const (
	prEpoch  = 10
	prWindow = 24 * prEpoch
)

func prorataParams(t *testing.T, f *fixture) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.AvailEpochBlocks, p.AvailDeadlineBlocks = prEpoch, 5
	p.PresenceProrata = &types.PresenceProrataParams{Enabled: true, ForgivenChecks: 1}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

// prorataMiner registers a working miner at regHeight, with its stake mark opened there.
func prorataMiner(t *testing.T, f *fixture, seed byte, regHeight uint64) (types.Miner, sdk.AccAddress) {
	t.Helper()
	m, addr := stakeMiner(t, f, seed, 5000)
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, m.MinerId, regHeight))
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: int64(regHeight), Low: 5000}))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, prWindow-1))
	return m, addr
}

// prove answers the challenge of availability epoch e, one block after it rolled.
func prove(t *testing.T, f *fixture, srv types.MsgServer, m types.Miner, e int64) {
	t.Helper()
	at(f, e*prEpoch+1, 1_000_000+e*prEpoch)
	c := fmt.Sprintf("challenge-%d", e)
	require.NoError(t, f.keeper.AvailChallenge.Set(f.ctx, c))
	p, _ := f.keeper.Params.Get(f.ctx)
	_, err := srv.ProveAvailability(f.ctx, &types.MsgProveAvailability{Creator: m.Operator, MinerId: m.MinerId, Challenge: c, KitVersion: p.MinKitVersion})
	require.NoError(t, err)
}

// shares closes the window (from, to] and returns each address's share in millionths.
func shares(t *testing.T, f *fixture, from, to uint64) map[string]uint64 {
	t.Helper()
	at(f, int64(to), 1_000_000+int64(to))
	got, err := keeper.NewPresenceSource(f.keeper).GPUPresence(f.ctx, from, to)
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, g := range got {
		out[g.Address.String()] = g.PassedPpm
	}
	return out
}

func TestPresenceProrataSharesOfTheWindow(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	six, sixAddr := prorataMiner(t, f, 1, 0)
	one, oneAddr := prorataMiner(t, f, 40, 0)
	last, lastAddr := prorataMiner(t, f, 80, 0)
	all, allAddr := prorataMiner(t, f, 120, 0)
	for e := int64(0); e < 24; e++ {
		prove(t, f, srv, all, e)
		if e < 6 || e >= 12 { // out for six hours: challenges 6 to 11
			prove(t, f, srv, six, e)
		}
		if e != 9 { // out for one hour, forgiven
			prove(t, f, srv, one, e)
		}
		if e == 23 {
			prove(t, f, srv, last, e)
		}
	}
	got := shares(t, f, 0, prWindow)
	require.Equal(t, uint64(18*emissiontypes.FullPresencePpm/23), got[sixAddr.String()], "18 passed of 24, one forgiven: 18/23")
	require.Equal(t, uint64(emissiontypes.FullPresencePpm), got[oneAddr.String()], "23 of 24, one forgiven: the whole window")
	require.Equal(t, uint64(emissiontypes.FullPresencePpm/23), got[lastAddr.String()], "seen only at the last challenge: 1/23")
	require.Equal(t, uint64(emissiontypes.FullPresencePpm), got[allAddr.String()], "all 24: the whole window, never more")

	// The close resets the count: the next window starts at none passed.
	for _, m := range []types.Miner{six, one, last, all} {
		_, err := f.keeper.PresenceChecksPassed.Get(f.ctx, m.MinerId)
		require.Error(t, err, "the count restarts with the window")
	}
}

// One challenge counts once, whatever the number of proofs of it.
func TestPresenceProrataAChallengeCountsOnce(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, _ := prorataMiner(t, f, 1, 0)
	prove(t, f, srv, m, 3)
	prove(t, f, srv, m, 3)
	n, err := f.keeper.PresenceChecksPassed.Get(f.ctx, m.MinerId)
	require.NoError(t, err)
	require.Equal(t, uint64(1), n.Passed)
}

// A miner registered in the window counts from its first complete challenge, over the challenges of the
// whole window: the challenge rolled before its registration does not count, and it earns the part of the
// window it proved. With the prorata off, the same late miner earns nothing for the window.
func TestPresenceProrataLateMinerCountsFromItsFirstCompleteChallenge(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, addr := prorataMiner(t, f, 1, 55) // registered after the challenge of epoch 5 rolled at 50
	for e := int64(5); e < 24; e++ {
		prove(t, f, srv, m, e)
	}
	n, _ := f.keeper.PresenceChecksPassed.Get(f.ctx, m.MinerId)
	require.Equal(t, uint64(18), n.Passed, "epochs 6 to 23: the challenge of epoch 5 rolled before the registration")
	got := shares(t, f, 0, prWindow)
	require.Equal(t, uint64(18*emissiontypes.FullPresencePpm/23), got[addr.String()])

	g := initFixture(t)
	gsrv := keeper.NewMsgServerImpl(g.keeper)
	p := prorataParams(t, g)
	p.PresenceProrata.Enabled = false
	require.NoError(t, g.keeper.Params.Set(g.ctx, p))
	lm, laddr := prorataMiner(t, g, 1, 55)
	for e := int64(5); e < 24; e++ {
		prove(t, g, gsrv, lm, e)
	}
	_, ok := shares(t, g, 0, prWindow)[laddr.String()]
	require.False(t, ok, "prorata off: a mark opened in the window pays nothing for it")
}

// The count travels with the genesis: exported, validated, imported as it is.
func TestPresenceProrataCountSurvivesAGenesis(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, _ := prorataMiner(t, f, 1, 0)
	prove(t, f, srv, m, 2)
	prove(t, f, srv, m, 3)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	require.Equal(t, []types.PresenceCountEntry{{MinerId: m.MinerId, Count: types.PresenceCount{Window: 0, Passed: 2}}}, gs.PresenceChecksPassed)
	g := initFixture(t)
	at(g, 1, 1_000_050)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Equal(t, gs.PresenceChecksPassed, again.PresenceChecksPassed)
	gs.PresenceChecksPassed = append(gs.PresenceChecksPassed, types.PresenceCountEntry{MinerId: "not-a-miner", Count: types.PresenceCount{Passed: 1}})
	require.ErrorContains(t, keeper.ValidateButForTheMode(gs), "presence_checks_passed")
}

// A window of any length is measured by the challenges rolled in it, [from, to): (0, 245] holds 25 of
// them (0 to 240), one forgiven, so 24 passed earn it in full and 12 earn half.
func TestPresenceProrataCountsTheChallengesOfAnyWindow(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	full, fullAddr := prorataMiner(t, f, 1, 0)
	half, halfAddr := prorataMiner(t, f, 40, 0)
	for e := int64(0); e < 24; e++ {
		prove(t, f, srv, full, e)
		if e%2 == 0 {
			prove(t, f, srv, half, e)
		}
	}
	got := shares(t, f, 0, prWindow+5)
	require.Equal(t, uint64(emissiontypes.FullPresencePpm), got[fullAddr.String()], "24 of 25, one forgiven")
	require.Equal(t, uint64(emissiontypes.FullPresencePpm/2), got[halfAddr.String()], "12 of 25, one forgiven")
	require.Equal(t, uint64(25), keeper.WindowChallengesForTest(0, prWindow+5, prEpoch))
	require.Equal(t, uint64(12), keeper.WindowChallengesForTest(205, 325, prEpoch))
	require.Equal(t, uint64(0), keeper.WindowChallengesForTest(201, 209, prEpoch))
}

// The count is dated by the window it was made in: once x/emission opened a new window (an epoch, paid or
// not), the count of the old one is worth nothing and the first challenge of the new one starts again at 1.
func TestPresenceProrataCountOfAnEarlierWindowIsNothing(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, addr := prorataMiner(t, f, 1, 0)
	for e := int64(0); e < 24; e++ {
		prove(t, f, srv, m, e)
	}
	// x/emission closed the window at 240 without calling the source (GPU presence off, or deferred).
	f.emission.windowStart = prWindow
	got := shares(t, f, prWindow, 2*prWindow)
	require.Zero(t, got[addr.String()], "24 challenges of the earlier window count for nothing in this one")
	f.emission.windowStart = 2 * prWindow
	prove(t, f, srv, m, 48)
	n, _ := f.keeper.PresenceChecksPassed.Get(f.ctx, m.MinerId)
	require.Equal(t, types.PresenceCount{Window: 2 * prWindow, Passed: 1}, n, "a new window starts its count again")
}

// The disarmed challenge is refused: by Validate with the prorata on, and by the cadence rule with GPU
// presence paid; and so are a deadline outside the window, a window of a fraction of challenges and a
// forgiveness at or above the challenges of the window.
func TestPresenceProrataRules(t *testing.T) {
	base := keeper.RedundantTestParams()
	base.AvailEpochBlocks, base.AvailDeadlineBlocks = prEpoch, 5
	base.PresenceProrata = &types.PresenceProrataParams{Enabled: true, ForgivenChecks: 1}
	keeper.RequireValidButForTheMode(t, base)
	require.NoError(t, types.CheckPresenceCadence(base, prWindow, true))

	off := base
	off.AvailEpochBlocks = 0
	require.ErrorContains(t, keeper.ValidateButForTheMode(off), "avail_epoch_blocks is 0")
	require.ErrorContains(t, types.CheckPresenceCadence(off, prWindow, true), "avail_epoch_blocks is 0")
	noProrata := off
	noProrata.PresenceProrata = nil
	require.ErrorContains(t, types.CheckPresenceCadence(noProrata, prWindow, true), "avail_epoch_blocks is 0", "GPU presence paid with no challenge, prorata or not")
	require.NoError(t, types.CheckPresenceCadence(noProrata, prWindow, false), "GPU presence not paid: nothing to measure")

	for _, dl := range []uint64{0, prEpoch} {
		d := base
		d.AvailDeadlineBlocks = dl
		require.ErrorContains(t, keeper.ValidateButForTheMode(d), "0 < avail_deadline_blocks < avail_epoch_blocks", "deadline %d", dl)
	}
	require.ErrorContains(t, types.CheckPresenceCadence(base, prWindow+5, true), "not a whole number of availability windows")
	many := base
	many.PresenceProrata = &types.PresenceProrataParams{Enabled: true, ForgivenChecks: 24}
	require.ErrorContains(t, types.CheckPresenceCadence(many, prWindow, true), "forgiven_checks 24 is at or above the 24 challenges")
	many.PresenceProrata.ForgivenChecks = 23
	require.NoError(t, types.CheckPresenceCadence(many, prWindow, true))
}

// A vote of the new group by MsgUpdateParams: accepted and stored when the cadence agrees with the emission
// epoch, refused when it does not.
func TestPresenceProrataVotedByMsgUpdateParams(t *testing.T) {
	f := initFixture(t)
	f.emission.epochBlocks, f.emission.gpuPaid = prWindow, true
	ms := keeper.NewMsgServerImpl(f.keeper)
	keeper.OptimisticInForce(t, f.keeper, f.ctx)
	p := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	p.AvailEpochBlocks, p.AvailDeadlineBlocks = prEpoch, 5
	p.PresenceProrata = &types.PresenceProrataParams{Enabled: true, ForgivenChecks: 1}
	_, err := ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
	require.NoError(t, err)
	got, _ := f.keeper.Params.Get(f.ctx)
	require.Equal(t, p.PresenceProrata, got.PresenceProrata, "the voted group is in force")

	p.PresenceProrata = &types.PresenceProrataParams{Enabled: true, ForgivenChecks: 24}
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
	require.ErrorContains(t, err, "forgiven_checks 24")
	f.emission.epochBlocks = prWindow + 5
	p.PresenceProrata.ForgivenChecks = 1
	_, err = ms.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
	require.ErrorContains(t, err, "not a whole number of availability windows")
}
