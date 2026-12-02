package keeper_test

import (
	"fmt"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Adversarial review of the fixes of bffd856 (lens: what the fixes open). Each test states the safe
// behaviour; a red test is a finding.

// N1 (R1). The maturity hold reads any open obligation, not one the entry answers for. An entry queued at
// height 5 cannot answer for a job frozen at 10 (liableUnbonding: CreationHeight >= freeze), yet a commit
// of its miner on that live job holds it. Ordinary work keeps the entry held for as long as the miner works.
func TestCorrectifsHoldBlocksAnEntryNoFaultCanReach(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, addr := stakeMiner(t, f, 1, 1000)
	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)

	// Height 10: a job freezes after the withdrawal, and the miner answers it. The job is live.
	at(f, 10, 1_000_100)
	job := types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", job))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 10))
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__"+m.MinerId, types.Commit{ResultCommit: "r"}))
	ob, err := f.keeper.HasOpenObligationForTest(f.ctx, m.MinerId)
	require.NoError(t, err)
	require.True(t, ob, "control: the commit on a live job is an open obligation (clause d)")

	// A full slash for this job takes the stake and nothing of the entry: the entry is out of its reach.
	m, _ = f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, 10000, &job, 0, false))
	require.Equal(t, uint64(400), queuedOf(t, f, m.MinerId), "control: the entry is not liable for the job")

	// The entry is due: nothing can slash it any more, yet it is held, and again an hour later.
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	for i := int64(0); i < 3; i++ {
		at(f, 11+i, res.CompletionTime+i*3600)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	}
	paid := f.bank.balOf(addr).AmountOf("udndr").Uint64() - before
	t.Logf("paid after three checks: %d of 400; queue %d", paid, queuedOf(t, f, m.MinerId))
	require.Equal(t, uint64(400), paid, "an entry no fault can reach is held by an unrelated obligation")
}

// N2 (R1). UnbondStake refuses under any open obligation, and answering a live job is one (clause d). A
// working miner can therefore lower its stake only by stopping work, although the queued amount would stay
// liable for every job it answered (it was queued after their freeze).
func TestCorrectifsAWorkingMinerCannotWithdraw(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 4))
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__"+m.MinerId, types.Commit{ResultCommit: "r"}))
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 100})
	t.Logf("unbond of 100 of 1000 by a miner with one answered live job: %v", err)
	require.NoError(t, err, "a partial withdrawal stays liable for the job; refusing it locks every working miner's stake")
}

// N3 (R169). The count of challenges passed is reset only when x/emission calls the source. When it does
// not (GPU presence off, the reserve model, an epoch deferred) the count carries over: the next window pays
// a miner that answered none of its challenges in full.
func TestCorrectifsPresenceCountCarriesAcrossAnUnclosedWindow(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, addr := prorataMiner(t, f, 1, 0)
	for e := int64(0); e < 24; e++ {
		prove(t, f, srv, m, e)
	}
	// No call at 240. Window (240, 480]: the miner works and answers no challenge.
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 300))
	got := shares(t, f, prWindow, 2*prWindow)
	t.Logf("share of a window with no challenge passed: %d ppm", got[addr.String()])
	require.Zero(t, got[addr.String()], "absent from every challenge of the window, paid for it")
}

// N4 (R169). A vote that shortens the emission epoch makes x/emission ask for a window of h - last blocks
// (x/emission/keeper/epoch.go::RunEpoch), a length the prorata refuses when it is not whole challenge
// windows. The refused window closes nothing, so its count also flows into the next one.
func TestCorrectifsRefusedWindowKeepsTheCount(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	prorataParams(t, f)
	m, addr := prorataMiner(t, f, 1, 0)
	for e := int64(0); e < 20; e++ {
		prove(t, f, srv, m, e)
	}
	at(f, 205, 1_000_205)
	// After the fix the source no longer refuses such a window: it counts the challenges rolled in it
	// (presence_source.go::windowChallenges), and the window closes.
	_, err := keeper.NewPresenceSource(f.keeper).GPUPresence(f.ctx, 0, 205)
	require.NoError(t, err)
	n, _ := f.keeper.PresenceChecksPassed.Get(f.ctx, m.MinerId)
	t.Logf("count after the refused window: %d", n)
	// The next window (205, 325], 12 challenges, one forgiven: the miner answers none of them.
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 300))
	got := shares(t, f, 205, 325)
	t.Logf("share of (205, 325]: %d ppm", got[addr.String()])
	require.Zero(t, got[addr.String()], "paid in full for a window it answered no challenge of")
}

// N5 (C1). An imported card of attestation epoch 0 is a valid genesis (address_cards does not refuse it).
// Revoked, it leaves a mark of 0 (removeCard: max(mark, 0)), and address_card_epochs refuses a mark of 0:
// the chain exports a genesis its own Validate refuses.
func TestCorrectifsCardOfEpochZeroBreaksTheExportAfterItsRevocation(t *testing.T) {
	f, _, att, holder := cardFixture(t)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	gs.AddressCards = append(gs.AddressCards, types.AddressCardEntry{Address: holder,
		Card: &types.AddressCard{Class: types.CardClass_CARD_CLASS_STOCK, ExpiresAt: 1_000_100, AttestationEpoch: 0}})
	// After the fix, Validate refuses it, as MsgAttestCards does. InitGenesis does not validate, so the rest
	// of the bench still plays the path: no mark of 0 is written, and the export imports again.
	require.ErrorContains(t, keeper.ValidateButForTheMode(gs), "attestation epoch 0", "a card of epoch 0 is refused at genesis")

	g := initFixture(t)
	at(g, 1, 1_000_050)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	_, err = keeper.NewMsgServerImpl(g.keeper).RevokeCards(g.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{holder}})
	require.NoError(t, err)
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	t.Logf("address_card_epochs after the revocation: %v", again.AddressCardEpochs)
	keeper.RequireValidButForTheMode(t, again, "the chain's own export is refused")
}

// N6 (R4 with the import). The import re-dates every queue entry at the anchor (genesis.go), and the
// availability obligation now reads the entries queued since the epoch began. A miner that withdrew all
// its stake long before the export owes the first epoch after an import at a non-zero height, and is
// slashed from the queue for an epoch in which it held nothing.
func TestCorrectifsImportedWithdrawalOwesTheFirstEpoch(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.AvailEpochBlocks, p.AvailDeadlineBlocks, p.AvailSlashBps, p.AvailFailK, p.AvailFailWindow, p.AvailSampleBps = 10, 5, 500, 1, 1, 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, 5, 1_000_000)
	b, _ := stakeMiner(t, f, 40, p.MinStake)
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: b.Creator, MinerId: b.MinerId, Amount: p.MinStake})
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)

	g := initFixture(t)
	at(g, 1001, 1_000_050)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	before := queuedOf(t, g, b.MinerId)
	at(g, 1010, 1_000_100)
	require.NoError(t, g.keeper.RunAvailabilitySlashForReview(g.ctx, 100, p))
	after := queuedOf(t, g, b.MinerId)
	t.Logf("queue of a miner with no stake since height 5: %d before the first epoch after the import, %d after", before, after)
	require.Equal(t, before, after, "slashed for an epoch in which it held no stake")
}

// M1 (R1, measure only). matureUnbonding calls hasOpenObligation once per miner with a due entry, and
// hasOpenObligation walks HeldFee, AuditCommittee and every Job. In an EndBlocker, without a gas limit.
func TestCorrectifsMeasureMaturityCost(t *testing.T) {
	for _, jobs := range []int{0, 2000} {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		at(f, 5, 1_000_000)
		for i := 0; i < jobs; i++ {
			id := fmt.Sprintf("job-%05d", i)
			require.NoError(t, f.keeper.Job.Set(f.ctx, id, types.Job{JobId: id, MinerId: "someone-else"}))
		}
		var due int64
		for s := 0; s < 50; s++ {
			m, _ := stakeMiner(t, f, byte(s*5+1), 1000)
			res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
			require.NoError(t, err)
			due = res.CompletionTime
		}
		at(f, 6, due)
		ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
		require.NoError(t, f.keeper.MatureUnbondingForTest(ctx))
		t.Logf("50 due entries, %d jobs in store: %d gas in the end blocker", jobs, ctx.GasMeter().GasConsumed())
	}
}

var _ = emissiontypes.FullPresencePpm
