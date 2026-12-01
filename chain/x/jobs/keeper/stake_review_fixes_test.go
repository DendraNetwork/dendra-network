package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of the fixes the two adversarial reviews of s4-mise asked for, beyond the reviewers' own tests
// (relecture_mise_test.go, review_s4_*_test.go): the paths those tests do not reach.

// R1b. A due entry whose miner holds an open obligation is not paid: it moves forward by the retry interval
// and stays in the queue. Once the obligation closes, the next check pays it.
func TestStakeUnbondHeldWhileObligatedThenPaid(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, addr := stakeMiner(t, f, 1, 1000)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}))
	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "j", 50)) // an obligation after the withdrawal
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()

	at(f, 6, res.CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.Len(t, es, 1, "obligated: the entry stays in the queue")
	require.Equal(t, res.CompletionTime+3600, es[0].CompletionTime, "moved forward by the retry interval")
	require.Equal(t, before, f.bank.balOf(addr).AmountOf("udndr").Uint64())

	require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "j")) // the audit closes
	at(f, 7, res.CompletionTime+3599)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before, f.bank.balOf(addr).AmountOf("udndr").Uint64(), "not before the next check")
	at(f, 8, res.CompletionTime+3600)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before+400, f.bank.balOf(addr).AmountOf("udndr").Uint64())
}

// R1, N1, N2. A withdrawal under an open obligation is accepted, and held at maturity by an obligation that
// can reach it (a job frozen at or below the entry's height), not by one that cannot (a job frozen after).
func TestStakeHeldOnlyByAnObligationThatReachesTheEntry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		freeze uint64
		held   bool
	}{
		{"the job froze before the withdrawal: held", 4, true},
		{"the job froze at the withdrawal: held", 5, true},
		{"the job froze after the withdrawal: paid", 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			at(f, 5, 1_000_000)
			m, addr := stakeMiner(t, f, 1, 1000)
			require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}))
			require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", tc.freeze))
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "j", 50))
			res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
			require.NoError(t, err, "no obligation refuses the withdrawal itself")
			before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
			at(f, 6, res.CompletionTime)
			require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
			paid := f.bank.balOf(addr).AmountOf("udndr").Uint64() - before
			if tc.held {
				require.Zero(t, paid)
				require.Equal(t, uint64(400), queuedOf(t, f, m.MinerId))
				return
			}
			require.Equal(t, uint64(400), paid)
		})
	}
}

// M1. The obligations of every miner with a due entry are read in one pass: with many jobs in store, the
// cost of a maturity grows with the jobs once, not with the jobs times the due miners.
func TestStakeMaturityReadsTheObligationsOnce(t *testing.T) {
	cost := func(t *testing.T, miners, jobs int) uint64 {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		at(f, 5, 1_000_000)
		for i := 0; i < jobs; i++ {
			id := fmt.Sprintf("job-%05d", i)
			require.NoError(t, f.keeper.Job.Set(f.ctx, id, types.Job{JobId: id, MinerId: "someone-else"}))
		}
		var due int64
		for s := 0; s < miners; s++ {
			m, _ := stakeMiner(t, f, byte(s*5+1), 1000)
			res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
			require.NoError(t, err)
			due = res.CompletionTime
		}
		at(f, 6, due)
		ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
		require.NoError(t, f.keeper.MatureUnbondingForTest(ctx))
		return ctx.GasMeter().GasConsumed()
	}
	one, fifty := cost(t, 1, 2000), cost(t, 50, 2000)
	walk := one - cost(t, 1, 0) // what the pass over 2000 jobs costs
	perEntry := (cost(t, 50, 0) - cost(t, 1, 0)) / 49
	t.Logf("2000 jobs: one due miner %d gas, fifty %d gas; the pass %d gas, an entry %d gas", one, fifty, walk, perEntry)
	require.Less(t, fifty, one+50*perEntry+walk/2, "fifty due miners read the jobs once, not fifty times")
}

// N2 with the queue: a working miner withdraws part of its stake, and the part stays liable for the job it
// answered (queued after its freeze), as a slash for that job shows.
func TestStakeAWorkingMinerWithdrawsAndTheEntryAnswers(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	job := types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", job))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 4))
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__"+m.MinerId, types.Commit{ResultCommit: "r"}))
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)
	m, _ = f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, 10000, &job, 0, false))
	require.Zero(t, queuedOf(t, f, m.MinerId), "the withdrawn part answered the job it was committed to")
}

// The dispute window must not outlast the unbonding queue, or a withdrawal is paid before a dispute that
// would have reached it can be opened.
func TestStakeDisputeWindowWithinTheUnbondingDelay(t *testing.T) {
	p := keeper.RedundantTestParams()
	// The longest window the queue outlasts at the target interval: its blocks last exactly the delay.
	p.DisputeWindow = p.Stake.UnbondingSeconds / chaintime.TargetBlockSeconds
	require.Equal(t, p.Stake.UnbondingSeconds, chaintime.Seconds(p.DisputeWindow), "premise: the delay is a whole number of blocks")
	p.AuditResolveTimeout = p.DisputeWindow + 10
	if p.EffectiveMinerPruneBlocks() < p.DisputeWindow+1 {
		p.MinerPruneBlocks = p.DisputeWindow + 1
	}
	if p.DisputeBond == 0 {
		p.DisputeBond = 1
	}
	keeper.RequireValidButForTheMode(t, p)
	p.DisputeWindow++
	require.ErrorContains(t, keeper.ValidateButForTheMode(p), "outlasts stake.unbonding_seconds")
}

// R169 at InitGenesis: a genesis whose availability cadence cannot measure the GPU presence its emission
// pays is refused, whoever wrote it.
func TestStakeGenesisChecksThePresenceCadence(t *testing.T) {
	f := initFixture(t)
	gs := types.DefaultGenesis()
	gs.Params.AvailEpochBlocks = 0
	f.emission.epochBlocks, f.emission.gpuPaid = 240, true
	require.ErrorContains(t, f.keeper.InitGenesis(f.ctx, *gs), "presence cadence")
	gs.Params.AvailEpochBlocks = 10
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *gs))
}

// R2. A slash voted by governance names no job and reaches the whole queue.
func TestStakeGovernanceSlashReachesTheWholeQueue(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	authority, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1000})
	require.NoError(t, err)
	at(f, 9, 1_000_100)
	_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: authority, MinerId: m.MinerId})
	require.NoError(t, err)
	p, _ := f.keeper.Params.Get(f.ctx)
	pools, _ := f.keeper.Pools.Get(f.ctx)
	require.Equal(t, 1000*p.SlashLeakBps/10000, pools.Treasury, "the queued stake answers for the voted slash")
}

// R4. A miner that withdraws its whole stake during the epoch still answers for its absence in it: the
// obligation reads the stake it queued since the epoch began, and the slash takes it from the queue.
func TestStakeFullWithdrawalDuringTheEpochStillAnswers(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.AvailEpochBlocks, p.AvailSlashBps, p.AvailFailK, p.AvailFailWindow, p.AvailSampleBps = 10, 500, 1, 1, 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, 5, 1_000_000)
	b, _ := stakeMiner(t, f, 40, p.MinStake)
	at(f, 12, 1_000_060) // inside epoch 1 (heights 10..19)
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: b.Creator, MinerId: b.MinerId, Amount: p.MinStake})
	require.NoError(t, err)
	at(f, 20, 1_000_100)
	require.NoError(t, f.keeper.RunAvailabilitySlashForReview(f.ctx, 1, p))
	require.Less(t, queuedOf(t, f, b.MinerId), p.MinStake, "the absence of the epoch is slashed from the queued stake")
}

// C4. A verdict given in the epoch block counts in the next window, like a commit.
func TestPresenceSourceVerdictOfTheEpochBlockCounts(t *testing.T) {
	f := initFixture(t)
	at(f, 100, 1_000_100)
	m, addr := stakeMiner(t, f, 1, 5000)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 100, Low: 5000}))
	require.NoError(t, f.keeper.MinerLastVerdictHeight.Set(f.ctx, m.MinerId, 100))
	at(f, 200, 1_000_200)
	_, ok := presenceOf(t, f, 100, 200)[addr.String()]
	require.True(t, ok, "the verdict of block 100 counts in the window that starts at 100")
}

// R5. The weight fixed at the seating is lowered by a later slash or withdrawal (the lower of the two),
// never raised, and it leaves with the seats when the audit is purged.
func TestStakeSeatWeightIsTheLowerAndLeavesWithTheSeats(t *testing.T) {
	f := initFixture(t)
	x, _ := stakeMiner(t, f, 1, 50*dndr)
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", x.MinerId))
	require.Equal(t, 50*dndr, f.keeper.SeatWeightForTest(f.ctx, "j", x.MinerId, 150*dndr), "raised after the seating: the fixed weight")
	require.Equal(t, 10*dndr, f.keeper.SeatWeightForTest(f.ctx, "j", x.MinerId, 10*dndr), "lowered after the seating: the live weight")
	require.Equal(t, 150*dndr, f.keeper.SeatWeightForTest(f.ctx, "other", x.MinerId, 150*dndr), "no fixed weight: the live one")
	f.keeper.ClearAuditCommitteeForTest(f.ctx, "j")
	_, err := f.keeper.SeatWeight.Get(f.ctx, collections.Join("j", x.MinerId))
	require.Error(t, err, "the fixed weight leaves with the seats")
}

// C1. An expired card keeps its epoch as the address's mark: the same attestation replayed does not bring
// it back after the purge, and a newer one does.
func TestCardExpiredCardDoesNotComeBackWithItsEpoch(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 4, 1_000_100)})
	require.NoError(t, err)
	at(f, 6, 1_000_200)
	require.NoError(t, f.keeper.PurgeExpiredCardsForTest(f.ctx, 1_000_200))
	res, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 4, 1_000_300)})
	require.NoError(t, err)
	require.Equal(t, uint64(0), res.Recorded, "the expired epoch 4 replayed changes nothing")
	res, err = srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 5, 1_000_300)})
	require.NoError(t, err)
	require.Equal(t, uint64(1), res.Recorded)
	require.True(t, f.keeper.CardAllowsForTest(f.ctx, holder, true))
}

// C1 and R5 across a genesis: the card epoch marks and the seat weights are exported and imported.
func TestStakeCardMarksAndSeatWeightsSurviveAGenesis(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 7, 1_000_100)})
	require.NoError(t, err)
	_, err = srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{holder}})
	require.NoError(t, err)
	x, _ := stakeMiner(t, f, 1, 50*dndr)
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", x.MinerId))
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	require.Equal(t, []types.Uint64Entry{{Key: holder, Value: 7}}, gs.AddressCardEpochs)
	require.Len(t, gs.SeatWeights, 1)

	g := initFixture(t)
	at(g, 1, 1_000_050)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Equal(t, gs.AddressCardEpochs, again.AddressCardEpochs)
	require.Equal(t, gs.SeatWeights, again.SeatWeights)
}

// C2. A card address that is not canonical is refused at genesis validation.
func TestStakeGenesisRefusesANonCanonicalCardAddress(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 1, 1_000_100)})
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	gs.AddressCards[0].Address = strings.ToUpper(gs.AddressCards[0].Address)
	require.ErrorContains(t, keeper.ValidateButForTheMode(gs), "non-canonical")
}
