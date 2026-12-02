package keeper_test

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The third pass of G125. A withdrawal of the welcome removes privileges, never a restriction: for each bound
// the welcome sets, a convicted miner gets the stricter of the bound it would have without the withdrawal and
// the ordinary bound on its own stake (stake.go::welcomeOf).

// g125Bounds is what a stored miner gets now: its draw weight, the largest fee it covers holding no open job (0:
// none), and what is held of a pay of g125MinerNet released to it.
type g125Bounds struct {
	weight, maxFee, held uint64
}

func (b g125Bounds) String() string {
	return fmt.Sprintf("weight %d, covers up to %d, holds %d of %d", b.weight, b.maxFee, b.held, g125MinerNet)
}

// g125BoundsOf reads the bounds of a stored miner. The held part is measured on a released pay
// (antievasion.go::releaseHeld), job id the id given.
func g125BoundsOf(t *testing.T, f *fixture, p types.Params, id, payJob string) g125Bounds {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	covers := func(fee uint64) bool { return f.keeper.CoversJobForTest(f.ctx, id, m, p, fee) }
	var maxFee uint64
	if covers(1) {
		lo, hi := uint64(1), 1000*dndr
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if covers(mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		maxFee = lo
	}
	g125Job(t, f, payJob, id, r189NewcomerMaxFee, g125MinerNet)
	job, err := f.keeper.Job.Get(f.ctx, payJob)
	require.NoError(t, err)
	before := g125Held(t, f, id)
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	return g125Bounds{weight: f.keeper.DrawWeightForTest(f.ctx, id, m, p), maxFee: maxFee, held: g125Held(t, f, id) - before}
}

// g125PresenceIn is what a miner counts for in the GPU presence window (from, to], at its mark over the window and
// with a commit in it (presence_source.go::GPUPresence); 0 when it earns nothing. It closes the window.
func g125PresenceIn(t *testing.T, f *fixture, id string, from, to int64, mark uint64) uint64 {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, id, types.StakeLow{SinceHeight: from, Low: mark}))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, id, uint64(from+1)))
	at(f, to, sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix())
	return presenceOf(t, f, uint64(from), uint64(to))[m.Creator]
}

// g125Convict convicts a stored miner of a cheat (slash_leak_bps of its stake, its held pay forfeited, its
// welcome withdrawn) and returns it as stored after.
func g125Convict(t *testing.T, f *fixture, id string) types.Miner {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, r189SlashLeakBps))
	m, err = f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return m
}

// A newcomer that staked 200 DNDR keeps, once convicted, the newcomer's cap and the entry weight, though the
// conviction left it 40 DNDR, which would cover jobs past the cap and weigh more. Before this pass the
// withdrawal made it an ordinary miner on its own stake, and lifted both bounds.
func TestG125AConvictedStakedNewcomerKeepsTheCapAndTheEntryWeight(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	n := g125Newcomer(t, f, 1, 200*dndr)
	before := g125BoundsOf(t, f, p, n.MinerId, "before")
	require.Equal(t, g125Bounds{weight: r189ZeroStakeDrawWeight, maxFee: r189NewcomerMaxFee}, before, "premise: the newcomer's rules")

	stored := g125Convict(t, f, n.MinerId)
	require.Equal(t, 40*dndr, stored.Stake, "premise: 80 % slashed")
	require.LessOrEqual(t, keeper.NashMinStakeForTest(5*dndr, p), stored.Stake, "premise: its stake alone covers 5 DNDR")
	after := g125BoundsOf(t, f, p, n.MinerId, "after")
	require.Equal(t, g125Bounds{weight: r189ZeroStakeDrawWeight, maxFee: r189NewcomerMaxFee}, after, "convicted: no more than before")
}

// A welcomed miner without stake, convicted: no weight, no job covered.
func TestG125AConvictedWelcomedMinerWithoutStakeGetsNothing(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	g125Convict(t, f, w.MinerId)
	b := g125BoundsOf(t, f, p, w.MinerId, "after")
	require.Zero(t, b.weight)
	require.Zero(t, b.maxFee)
}

// A welcomed miner at 20 DNDR, convicted to 4 DNDR: its own stake alone covers it, by the deterrence guard
// (5 x fee + 1 on the table), not the cap: up to 799 999 udndr. It weighs its stake.
func TestG125AConvictedWelcomedStakerIsCoveredByItsStakeAlone(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 20*dndr)
	stored := g125Convict(t, f, w.MinerId)
	require.Equal(t, 4*dndr, stored.Stake)
	b := g125BoundsOf(t, f, p, w.MinerId, "after")
	require.Equal(t, 4*dndr, b.weight)
	require.Equal(t, uint64(799_999), b.maxFee)
	require.LessOrEqual(t, keeper.NashMinStakeForTest(799_999, p), 4*dndr)
	require.Greater(t, keeper.NashMinStakeForTest(800_000, p), 4*dndr)
}

// The held share is a restriction: a convicted miner still below min_stake during the phase keeps half its pay
// held (stake.go::heldPayShare), where the withdrawal used to pay it all at once.
func TestG125AConvictedMinerStillHasHalfItsPayHeld(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	g125Convict(t, f, w.MinerId)
	b := g125BoundsOf(t, f, p, w.MinerId, "after")
	require.Equal(t, g125MinerNet/2, b.held)
}

// GPU presence with a floor below min_stake, which Params.Validate allows: a convicted miner counts for the
// smaller of the floor and its own stake, never for more than a welcomed one. Without stake it counts for
// nothing, and a miner not convicted keeps the floor.
func TestG125AConvictedMinerCountsForNoMoreThanTheFloor(t *testing.T) {
	floor := 10 * dndr // below min_stake (20 DNDR, R273), so that a welcomed stake can sit between them
	for _, c := range []struct {
		name      string
		stake     uint64
		convicted bool
		want      uint64
	}{
		{"welcomed at 15 DNDR", 15 * dndr, false, floor},
		{"convicted at 15 DNDR", 15 * dndr, true, floor},
		{"welcomed at 5 DNDR", 5 * dndr, false, floor},
		{"convicted at 5 DNDR", 5 * dndr, true, 5 * dndr},
		{"convicted without stake", 0, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			p := g125Params(t, f)
			p.OpenPhase.PresenceFloorStakeUdndr = floor
			keeper.RequireValidButForTheMode(t, p)
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			at(f, 1, welcomeGenesis+9*welcomeDay)
			w := welcomeMiner(t, f, 1, c.stake)
			if c.convicted {
				g125Convict(t, f, w.MinerId)
				w.Stake = c.stake // staked again after its conviction, still below min_stake
				require.NoError(t, f.keeper.Miner.Set(f.ctx, w.MinerId, w))
			}
			require.Equal(t, c.want, g125PresenceIn(t, f, w.MinerId, 1, 100, c.stake))
		})
	}
}

// For each profile, newcomer or welcomed, without stake, with a small or a large one, every bound after a
// conviction is at most the bound before: the draw weight, the fees covered, the GPU presence; and the held
// share, a restriction, is at least the one before.
func TestG125AConvictionNeverLoosensABound(t *testing.T) {
	for _, c := range []struct {
		name     string
		newcomer bool
		stake    uint64
	}{
		{"newcomer, no stake", true, 0},
		{"newcomer, small stake", true, 3 * dndr},
		{"newcomer, large stake", true, 200 * dndr},
		{"welcomed, no stake", false, 0},
		{"welcomed, small stake", false, 3 * dndr},
		{"welcomed, large stake", false, r189MinStake - dndr},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			p := g125Params(t, f)
			at(f, 1, welcomeGenesis+9*welcomeDay)
			var m types.Miner
			if c.newcomer {
				m = g125Newcomer(t, f, 1, c.stake)
			} else {
				m = welcomeMiner(t, f, 1, c.stake)
			}
			before := g125BoundsOf(t, f, p, m.MinerId, "before")
			presBefore := g125PresenceIn(t, f, m.MinerId, 1, 100, c.stake)
			stored := g125Convict(t, f, m.MinerId)
			after := g125BoundsOf(t, f, p, m.MinerId, "after")
			presAfter := g125PresenceIn(t, f, m.MinerId, 100, 200, stored.Stake)
			t.Logf("%s: before %v, presence %d; after %v, presence %d", c.name, before, presBefore, after, presAfter)
			require.LessOrEqual(t, after.weight, before.weight, "draw weight")
			require.LessOrEqual(t, after.maxFee, before.maxFee, "fees covered")
			require.LessOrEqual(t, presAfter, presBefore, "GPU presence")
			require.GreaterOrEqual(t, after.held, before.held, "held share")
		})
	}
}

// g125SeedAccount is the address lateMinerErr registers for a seed, and its bytes.
func g125SeedAccount(t *testing.T, f *fixture, seed byte) (string, []byte) {
	t.Helper()
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	addr, err := f.addressCodec.BytesToString(raw)
	require.NoError(t, err)
	return addr, raw
}
