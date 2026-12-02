package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The sanctions over held pay (G120, R164: "the held pay is only taken by a cheating sanction, never by an
// absence"). A cheating sanction (slash_miner.go, minerSlash.cheat) takes every held entry of the miner to
// the treasury, whatever its height; no other slash reaches a held entry (stake_queue.go::liableUnbonding).

// hpHeldTrio pays two unanimous jobs through Payout to "ka", "kb" and "kc", none of them staked, at heights
// hpHeight and hpHeight+1, and returns what is held from each: two entries, both queued below the freeze of any
// later job. The two pays are a slice of the hold apart (held_pay_seconds / 48 = 25 200 s), so that the second
// does not join the first (held_pay.go::queueHeldPay); the trio ends at hpGenesis+hpDay, as hpLaunch set it.
func hpHeldTrio(t *testing.T, f *fixture) uint64 {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	for _, id := range []string{"ka", "kb", "kc"} {
		hpMiner(t, f, id, 0)
	}
	const fee = uint64(10_001)
	for i, job := range []string{"j1", "j1b"} {
		at(f, hpHeight+int64(i), hpGenesis+hpDay-int64(1-i)*25_200)
		hpJob(t, f, job, fee, hpSame("ka", "kb", "kc"))
		_, err = keeper.NewMsgServerImpl(f.keeper).Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: job})
		require.NoError(t, err)
	}
	held := 2 * hpHalf((fee-fee*p.FeeBurnBps/10000)/3)
	q, es := hpQueue(t, f, "kc")
	require.Equal(t, held, q, "the bench needs held entries to sanction")
	require.Len(t, es, 2, "two slices, two entries")
	return held
}

// hpForfeitEvent is the amount the held_pay_forfeited events name for a miner.
func hpForfeitEvent(f *fixture, minerID string) (amount string, jobID string, n int) {
	for _, ev := range sdk.UnwrapSDKContext(f.ctx).EventManager().Events() {
		if ev.Type != "held_pay_forfeited" {
			continue
		}
		attrs := map[string]string{}
		for _, a := range ev.Attributes {
			attrs[a.Key] = a.Value
		}
		if attrs["miner_id"] == minerID {
			amount, jobID, n = attrs["amount_udndr"], attrs["job_id"], n+1
		}
	}
	return amount, jobID, n
}

// A cheating sanction on each path that judges a job takes the held pay of the miner it convicts, and only its.
// The semantic outlier, at settlement or at verification, is no longer a path: both compared embeddings, retired
// since G154 (g154_sealed_embedding_test.go::TestG154RedundantSemanticSettlementIsRetired).
func TestHeldPayCheatingSanctionsForfeitIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, f *fixture, srv types.MsgServer)
	}{
		{"outlier at finalization", func(t *testing.T, f *fixture, srv types.MsgServer) {
			hpJob(t, f, "j2", 0, map[string]string{"ka": "A", "kb": "A", "kc": "B"})
			_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
			require.NoError(t, err)
		}},
		{"divergence proven by the authority", func(t *testing.T, f *fixture, srv types.MsgServer) {
			require.NoError(t, gvSetJob(f, f.ctx, "j2", types.Job{JobId: "j2", MinerId: "kc", State: "open+paid"}))
			_, err := srv.ReportDivergence(f.ctx, &types.MsgReportDivergence{Creator: f.authority, JobId: "j2", MinerCommit: "x", CorrectCommit: "y"})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			hpLaunch(t, f)
			held := hpHeldTrio(t, f)
			qa, _ := hpQueue(t, f, "ka")
			treasury := hpTreasury(t, f)
			tc.run(t, f, keeper.NewMsgServerImpl(f.keeper))
			q, _ := hpQueue(t, f, "kc")
			require.Zero(t, q, "every held entry of the convicted miner is taken")
			require.Equal(t, treasury+held, hpTreasury(t, f), "to the treasury (no stake: the ordinary slash takes 0)")
			amt, job, n := hpForfeitEvent(f, "kc")
			require.Equal(t, 1, n)
			require.Equal(t, math.NewIntFromUint64(held).String(), amt)
			require.Equal(t, "j2", job)
			qa2, _ := hpQueue(t, f, "ka")
			require.GreaterOrEqual(t, qa2, qa, "the miners of the majority keep theirs")
			hpBacked(t, f)
		})
	}
}

// The audit lost at the timeout (antievasion.go::slashCheatedPrimary, EndBlock), the primary registered or
// vanished: its held pay is taken all the same.
func TestHeldPayAuditLostForfeitsIt(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		name := "primary registered"
		if vanished {
			name = "primary vanished"
		}
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			hpLaunch(t, f)
			held := hpHeldTrio(t, f)
			hpSet(t, f, func(p *types.Params) { p.VerificationMode = 1 })
			for _, j := range []string{"mJ1", "mJ2", "mJ3", "mJ4"} {
				aeReg(f, t, j, 1)
				aeVerdict(f, t, "jC", j, "0")
			}
			aeAnchor(f, t, "jC", "mJ1", "mJ2", "mJ3", "mJ4")
			client := ssAddr20(t, f, "hp-cl-jC")
			require.NoError(t, gvSetJob(f, f.ctx, "jC", types.Job{JobId: "jC", State: "open+paid+optimistic+disputed", MinerId: "kc", Client: client}))
			require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(6), "jC")))
			if vanished {
				require.NoError(t, f.keeper.Miner.Remove(f.ctx, "kc"))
			}
			treasury := hpTreasury(t, f)
			require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
			job, err := f.keeper.Job.Get(f.ctx, "jC")
			require.NoError(t, err)
			require.Contains(t, job.State, "clawed", "the audit was lost")
			q, _ := hpQueue(t, f, "kc")
			require.Zero(t, q, "every held entry of the cheater is taken")
			require.Equal(t, treasury+held, hpTreasury(t, f))
			_, _, n := hpForfeitEvent(f, "kc")
			require.Equal(t, 1, n)
			qa, _ := hpQueue(t, f, "ka")
			require.Equal(t, held, qa, "another miner keeps its held pay")
		})
	}
}

// The dispute lost on adjudication (msg_server_adjudicate.go::AdjudicateDispute), the primary registered or
// vanished: its held pay is taken to the treasury, where it funds the whistleblower's reward as a slash does.
func TestHeldPayDisputeLostForfeitsIt(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		name := "primary registered"
		if vanished {
			name = "primary vanished"
		}
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			hpLaunch(t, f)
			held := hpHeldTrio(t, f)
			hpSet(t, f, func(p *types.Params) {
				p.VerificationMode, p.DisputeWindow, p.AuditMinQuorum, p.HoldBps, p.ProtocolFeeBps = 1, 10, 4, 10000, 0
			})
			at(f, 20, hpGenesis+hpDay) // past the dispute window
			hpFund(f, 1_000_000_000)
			dispAcc := sdk.AccAddress([]byte("hp-disputer-20bytes!"))
			disp, err := f.addressCodec.BytesToString(dispAcc)
			require.NoError(t, err)
			f.bank.setBalance(dispAcc, sdk.NewCoins())
			client := ssAddr20(t, f, "hp-cl-jA")
			hpZero(t, f, client)
			sedSeats(f, t, "jA", "sj", 10) // cheating at the relative bar
			const bond = uint64(50_000)
			require.NoError(t, gvSetJob(f, f.ctx, "jA", types.Job{
				JobId: "jA", State: "open+paid+optimistic+disputed", MinerId: "kc", Fee: 100000,
				Client: client, Disputer: disp, DisputeBond: bond, DisputeHeight: 1,
			}))
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jA", 80000))
			if vanished {
				require.NoError(t, f.keeper.Miner.Remove(f.ctx, "kc"))
			}
			_, err = keeper.NewMsgServerImpl(f.keeper).AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "jA"})
			require.NoError(t, err)
			q, _ := hpQueue(t, f, "kc")
			require.Zero(t, q, "every held entry of the cheater is taken")
			_, _, n := hpForfeitEvent(f, "kc")
			require.Equal(t, 1, n)
			require.Equal(t, bond+min(bond, held), ssBal(t, f, disp), "the bond back, and a reward the held pay funds")
			qa, _ := hpQueue(t, f, "ka")
			require.Equal(t, held, qa, "another miner keeps its held pay")
		})
	}
}

// The absence slash (availability.go, a burn) never takes held pay: a miner with a stake is slashed on its
// stake alone, and a miner with no stake but held pay owes no availability proof for it.
func TestHeldPayAbsenceNeverTakesIt(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	held := hpHeldTrio(t, f)
	m, err := f.keeper.Miner.Get(f.ctx, "ka")
	require.NoError(t, err)
	require.NoError(t, f.keeper.CreditStakeForTest(f.ctx, &m, 10*dndr)) // a stake below min_stake, credited for the bench
	hpFund(f, 10*dndr)
	p := hpSet(t, f, func(p *types.Params) {
		p.AvailEpochBlocks, p.AvailSlashBps, p.AvailFailK, p.AvailFailWindow, p.AvailSampleBps = 10, 500, 1, 1, 0
	})
	at(f, 20, hpGenesis+hpDay+100)
	burned := hpBurned(f)
	require.NoError(t, f.keeper.RunAvailabilitySlashForReview(f.ctx, 1, p))
	want := 10 * dndr * p.AvailSlashBps / 10000
	if p.AvailSlashMax > 0 && want > p.AvailSlashMax {
		want = p.AvailSlashMax
	}
	require.Equal(t, 10*dndr-want, hpStake(t, f, "ka"), "the absence is slashed on the stake")
	require.Equal(t, burned+want, hpBurned(f), "and burned")
	for _, id := range []string{"ka", "kb", "kc"} {
		q, _ := hpQueue(t, f, id)
		require.Equal(t, held, q, "miner %s keeps its held pay", id)
		_, _, n := hpForfeitEvent(f, id)
		require.Zero(t, n)
	}
	require.Zero(t, hpStake(t, f, "kb"), "no stake, nothing to burn")
	hpBacked(t, f)
}

// An ordinary slash (the governance slash, which reaches the whole queue) weighs and takes the stake and the
// withdrawals, never the held pay.
func TestHeldPayOrdinarySlashNeverReachesIt(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	held := hpHeldTrio(t, f)
	m, err := f.keeper.Miner.Get(f.ctx, "ka")
	require.NoError(t, err)
	require.NoError(t, f.keeper.CreditStakeForTest(f.ctx, &m, 10*dndr))
	hpFund(f, 10*dndr)
	srv := keeper.NewMsgServerImpl(f.keeper)
	_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: f.authority, MinerId: "ka"})
	require.NoError(t, err)
	slashed := 10 * dndr * p.SlashLeakBps / 10000
	require.Equal(t, 10*dndr-slashed, hpStake(t, f, "ka"), "the base is the stake: the held pay does not weigh")
	require.Equal(t, slashed, hpTreasury(t, f))
	q, _ := hpQueue(t, f, "ka")
	require.Equal(t, held, q, "the held pay is untouched")
	_, _, n := hpForfeitEvent(f, "ka")
	require.Zero(t, n)
	hpBacked(t, f)
}

// The mass is conserved from the pay to its end: what a job paid is paid, held, burned or refunded; the held
// part is then stake or treasury; the module holds every stake, the queue and the treasury at each step, and
// nothing outside the planned burn is created or lost.
func TestHeldPayConservesTheMass(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pays := map[string]string{}
	for _, id := range []string{"ka", "kb", "kc"} {
		pays[id] = hpMiner(t, f, id, 0)
	}
	pays["kd"] = hpMiner(t, f, "kd", 30*dndr)
	const fee = uint64(100_003)
	client := hpJob(t, f, "j1", fee, hpSame("ka", "kb", "kc"))
	world := func() uint64 { // every coin the bench can see, burned ones included
		s := moduleUdndr(f) + hpBurned(f) + ssBal(t, f, client)
		for _, a := range pays {
			s += ssBal(t, f, a)
		}
		return s
	}
	total := world()
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "j1"})
	require.NoError(t, err)
	var paid, queued uint64
	for _, id := range []string{"ka", "kb", "kc"} {
		q, _ := hpQueue(t, f, id)
		paid, queued = paid+ssBal(t, f, pays[id]), queued+q
	}
	require.Positive(t, queued, "the bench needs held pay")
	require.Equal(t, fee, paid+queued+hpBurned(f)+ssBal(t, f, client), "fee = paid + held + burned + refunded")
	require.Equal(t, fee*p.FeeBurnBps/10000, hpBurned(f), "only the planned burn")
	require.Equal(t, total, world())
	hpBacked(t, f)

	// A cheating sanction moves kc's held pay to the treasury: the module holds as much as before.
	module := moduleUdndr(f)
	qc, _ := hpQueue(t, f, "kc")
	require.NoError(t, gvSetJob(f, f.ctx, "j2", types.Job{JobId: "j2", MinerId: "kc", State: "open+paid"}))
	_, err = srv.ReportDivergence(f.ctx, &types.MsgReportDivergence{Creator: f.authority, JobId: "j2", MinerCommit: "x", CorrectCommit: "y"})
	require.NoError(t, err)
	require.Equal(t, qc, hpTreasury(t, f), "kc's held pay is in the treasury")
	qc, _ = hpQueue(t, f, "kc")
	require.Zero(t, qc)
	require.Equal(t, module, moduleUdndr(f))
	require.Equal(t, total, world())
	hpBacked(t, f)

	// Maturity: the held pay of ka and kb becomes stake (held_pay_to_stake); the module holds as much as before.
	qa, _ := hpQueue(t, f, "ka")
	at(f, hpHeight+1, hpGenesis+hpDay+hpHold)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, qa, hpStake(t, f, "ka"))
	require.Equal(t, qa, hpStake(t, f, "kb"))
	require.Equal(t, module, moduleUdndr(f))
	require.Equal(t, total, world())
	hpBacked(t, f)
	tot, err := f.keeper.UnbondingTotal(f.ctx)
	require.NoError(t, err)
	require.Zero(t, tot, "the queue is empty: every held part ended as stake or treasury")
}

// A conviction later overturned gives back what it took. The redundant paths of mode 0 record each slash on
// the job (SlashRecord) so that an upheld dispute reverses it (msg_server_dispute.go::ResolveDispute, "the
// slashes recorded at settlement are reversed"). The fresh committee that vindicated such a conviction compared
// embeddings, retired since G154: AdjudicateDispute refuses the job (TestHeldPayForfeitIsNotRestoredByAnAdjudication).
// The same conviction forfeits the miner's held pay (held_pay.go::forfeitHeldPay); the record carries it, and the
// restitution gives it back with the slash, to the stake, bounded by the treasury as the slash alone was
// (dispute_restitution_bound_test.go).

// hpFinalizeThenPay convicts kc as the outlier of j2 by FinalizeJob, then pays the majority by Payout: the job
// ends "+finalized+paid", which DisputeVerdict accepts. kc's answer differs from the two others', so its commit
// differs from theirs and FinalizeJob, which compares the commits as they are, convicts it.
func hpFinalizeThenPay(t *testing.T, f *fixture, srv types.MsgServer) {
	t.Helper()
	hpJob(t, f, "j2", 10_001, map[string]string{"ka": "1,0,0", "kb": "1,0,0", "kc": "0,1,0"})
	_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
	_, err = srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
}

// hpDisputer is a funded disputer at the bond, its address returned.
func hpDisputer(t *testing.T, f *fixture, bond uint64) string {
	t.Helper()
	acc := sdk.AccAddress([]byte("hp-disputer-overturn"))
	disp, err := f.addressCodec.BytesToString(acc)
	require.NoError(t, err)
	f.bank.setBalance(acc, hpCoins(bond))
	return disp
}

func TestHeldPayForfeitRestoredWhenConvictionOverturned(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stake uint64
		judge func(t *testing.T, f *fixture, srv types.MsgServer)
	}{
		{"finalize outlier, no stake", 0, hpFinalizeThenPay},
		{"finalize outlier, stake below min_stake", 10 * dndr, hpFinalizeThenPay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			hpLaunch(t, f)
			held := hpHeldTrio(t, f)
			payee := ssAddr20(t, f, "hp-op-kc")
			if tc.stake > 0 {
				m, err := f.keeper.Miner.Get(f.ctx, "kc")
				require.NoError(t, err)
				require.NoError(t, f.keeper.CreditStakeForTest(f.ctx, &m, tc.stake))
				hpFund(f, tc.stake)
			}
			p := hpSet(t, f, func(p *types.Params) { p.DisputeWindow, p.DisputeBond = 100, 1000 })
			srv := keeper.NewMsgServerImpl(f.keeper)
			payeeBefore := ssBal(t, f, payee)
			treasury0 := hpTreasury(t, f)

			tc.judge(t, f, srv)
			q, _ := hpQueue(t, f, "kc")
			require.Zero(t, q, "the conviction took the held pay")
			treasury1 := hpTreasury(t, f)
			slashed := tc.stake - hpStake(t, f, "kc")
			require.Equal(t, treasury0+held+slashed, treasury1, "the treasury holds the slash and the held pay")
			job, err := f.keeper.Job.Get(f.ctx, "j2")
			require.NoError(t, err)
			require.Len(t, job.SlashRecords, 1, "the conviction is on record, slash or none, so a dispute can reverse it")

			disp := hpDisputer(t, f, p.DisputeBond)
			_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j2"})
			require.NoError(t, err)
			msg := &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: true}
			_, err = srv.ResolveDispute(f.ctx, msg)
			require.NoError(t, err)

			q2, _ := hpQueue(t, f, "kc")
			stake2 := hpStake(t, f, "kc")
			back := q2 + (stake2 - tc.stake) + (ssBal(t, f, payee) - payeeBefore)
			t.Logf("%s: held %d slashed %d; treasury %d -> %d -> %d; kc stake %d (was %d); disputer %d",
				tc.name, held, slashed, treasury0, treasury1, hpTreasury(t, f), stake2, tc.stake, ssBal(t, f, disp))
			require.Equal(t, held, back, "the held pay the overturned conviction took comes back")
			require.Equal(t, tc.stake+held, stake2, "with the slash, into the stake")
			reward := min(p.DisputeBond, treasury0)
			require.Equal(t, treasury0-reward, hpTreasury(t, f), "the treasury gives back all it took, then the reward")
			require.Equal(t, p.DisputeBond+reward, ssBal(t, f, disp), "the disputer is not paid out of the miner's held pay")

			// Once: a second resolution, by either path, is refused and moves nothing.
			_, err = srv.ResolveDispute(f.ctx, msg)
			require.Error(t, err)
			_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "j2"})
			require.Error(t, err)
			require.Equal(t, stake2, hpStake(t, f, "kc"), "no second restitution")
		})
	}
}

// The permissionless path no longer restores it (G154). A fresh committee anchored on the job, at the participation
// floor and unanimous for the outlier, once gave back the held pay with the slash through AdjudicateDispute, by
// comparing embeddings the chain no longer holds. AdjudicateDispute now judges an optimistic primary only: it refuses
// the finalized job and moves nothing, neither the held pay, the stake, the treasury nor the bond. The authority's
// restitution (ResolveDispute) still gives the held pay back, once.
func TestHeldPayForfeitIsNotRestoredByAnAdjudication(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	held := hpHeldTrio(t, f)
	jurors := []string{"rd", "re", "rf", "rg"}
	for _, id := range jurors {
		hpMiner(t, f, id, 1)
	}
	p := hpSet(t, f, func(p *types.Params) { p.DisputeWindow, p.DisputeBond = 10, 1000 })
	srv := keeper.NewMsgServerImpl(f.keeper)
	treasury0 := hpTreasury(t, f)
	hpFinalizeThenPay(t, f, srv)
	require.Equal(t, treasury0+held, hpTreasury(t, f), "the conviction took the held pay")

	disp := hpDisputer(t, f, p.DisputeBond)
	_, err := srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j2"})
	require.NoError(t, err)
	redoAnchor(f, t, "j2", jurors...)
	redoVotes(f, t, "j2", types.RedoVerdictValid, jurors...)
	at(f, hpHeight+20, hpGenesis+hpDay+60)
	treasury1, disputer1 := hpTreasury(t, f), ssBal(t, f, disp)
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "j2"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "judges an optimistic primary only")
	job, err := f.keeper.Job.Get(f.ctx, "j2")
	require.NoError(t, err)
	require.NotContains(t, job.State, "resolved", "the dispute stays open")
	require.Zero(t, hpStake(t, f, "kc"), "nothing given back by the refused adjudication")
	q, _ := hpQueue(t, f, "kc")
	require.Zero(t, q)
	require.Equal(t, treasury1, hpTreasury(t, f), "the treasury keeps the held pay")
	require.Equal(t, disputer1, ssBal(t, f, disp), "the bond stays escrowed")

	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: true})
	require.NoError(t, err)
	require.Equal(t, held, hpStake(t, f, "kc"), "the authority gives the held pay back, into the stake")
	reward := min(p.DisputeBond, treasury0)
	require.Equal(t, treasury0-reward, hpTreasury(t, f))
	require.Equal(t, p.DisputeBond+reward, ssBal(t, f, disp))
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "j2"})
	require.Error(t, err, "resolved once")
	require.Equal(t, held, hpStake(t, f, "kc"))
}

// The bound: a treasury spent since the conviction gives back what it still holds, never more, and the
// resolution succeeds, as for the slash alone (dispute_restitution_bound_test.go).
func TestHeldPayRestitutionBoundedByTheTreasury(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	held := hpHeldTrio(t, f)
	p := hpSet(t, f, func(p *types.Params) { p.DisputeWindow, p.DisputeBond = 100, 1000 })
	srv := keeper.NewMsgServerImpl(f.keeper)
	hpFinalizeThenPay(t, f, srv)
	left := held / 3
	pools, err := f.keeper.Pools.Get(f.ctx)
	require.NoError(t, err)
	pools.Treasury = left // spent since the conviction
	require.NoError(t, f.keeper.Pools.Set(f.ctx, pools))
	disp := hpDisputer(t, f, p.DisputeBond)
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j2"})
	require.NoError(t, err)
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: true})
	require.NoError(t, err)
	require.Equal(t, left, hpStake(t, f, "kc"), "what the treasury still holds, no more")
	require.Zero(t, hpTreasury(t, f), "emptied, never driven below zero")
	require.Equal(t, p.DisputeBond, ssBal(t, f, disp), "the bond back, no reward left")
}

// Nothing is created or lost from the pay to the restitution: through the conviction, the dispute and the
// overturn, every coin the bench can see adds up, and the module holds every stake, the queue and the
// treasury once the bond has left it.
func TestHeldPayOverturnConservesTheMass(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	held := hpHeldTrio(t, f)
	p := hpSet(t, f, func(p *types.Params) { p.DisputeWindow, p.DisputeBond = 100, 1000 })
	srv := keeper.NewMsgServerImpl(f.keeper)
	client := hpJob(t, f, "j2", 10_001, map[string]string{"ka": "1,0,0", "kb": "1,0,0", "kc": "0,1,0"})
	disp := hpDisputer(t, f, p.DisputeBond)
	accounts := []string{client, disp, ssAddr20(t, f, "hp-cl-j1"), ssAddr20(t, f, "hp-cl-j1b")}
	for _, id := range []string{"ka", "kb", "kc"} {
		accounts = append(accounts, ssAddr20(t, f, "hp-op-"+id), ssAddr20(t, f, "hp-cr-"+id))
	}
	world := func() uint64 {
		s := moduleUdndr(f) + hpBurned(f)
		for _, a := range accounts {
			s += ssBal(t, f, a)
		}
		return s
	}
	total := world()
	_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
	_, err = srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
	require.Equal(t, total, world(), "conviction and pay")
	hpBacked(t, f)
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j2"})
	require.NoError(t, err)
	require.Equal(t, total, world(), "the bond moved into the module")
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: true})
	require.NoError(t, err)
	require.Equal(t, total, world(), "overturn")
	require.Equal(t, held, hpStake(t, f, "kc"))
	hpBacked(t, f)
}
