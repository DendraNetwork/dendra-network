package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The second pass of G125, on the economy and consensus reviews.
//
//   - The gate of the high audit rate counts the eligible jurors of the job's frozen pool besides the primary's
//     own id, never through an exclusion a party chooses: the primary names its operator and its payee
//     (MsgUpdateMiner, free), a disputer names itself (audit_sampling.go::auditRate).
//   - The lottery walks the miners once per pool and block, not once per job (audit_committee.go::juryPools),
//     and draws each selected job from that walk exactly as drawAuditCommittee draws it.
//   - The re-adjudication of a vanished primary withdraws its welcome, and a genesis whose convictions hold the
//     key delimiter is refused at validation.

// g125Gov is the governance account, the disputer of record of an audit the lottery opens.
func g125Gov(t *testing.T, f *fixture) string {
	t.Helper()
	gov, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	return gov
}

// g125JurorsOf registers n declared judges at the jury floor whose operator is op.
func g125JurorsOf(t *testing.T, f *fixture, seed0 byte, n int, op string) []string {
	t.Helper()
	ids := g125Jurors(t, f, seed0, n)
	for _, id := range ids {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		m.Operator = op
		require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
	}
	return ids
}

// g125Committee is the jury the lottery anchored on a job, as a list.
func g125Committee(t *testing.T, f *fixture, id string) []string {
	t.Helper()
	raw, err := f.keeper.AuditCommittee.Get(f.ctx, id)
	require.NoError(t, err, "no jury anchored on %s", id)
	return strings.Split(raw, ",")
}

// E1. A welcomed miner without stake names the operator of a juror as its own operator (MsgUpdateMiner, free)
// between its settlement and its lottery. The juror left its jury, and before this pass the gate counted the
// jury after that exclusion, so the high rate fell to the ordinary one and the job was paid unaudited. The gate
// counts the pool besides the primary's id: the job stays at 10000 and is audited. Since the jury reads only
// the addresses a primary proves it holds, the label it names excludes nobody either (jury_proven_parties_test.go): the juror keeps its seat.
func TestG125TheGateIgnoresTheOperatorThePrimaryNames(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ordinary := g125Ordinary(r189NewcomerMaxFee)
	w := welcomeMiner(t, f, 1, 0)
	jurors := g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	j0, err := f.keeper.Miner.Get(f.ctx, jurors[0])
	require.NoError(t, err)

	id := g125Undrawn("op", ordinary)
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "premise: full jury, take 0")
	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, Operator: j0.Operator, PayoutAddress: w.Creator})
	require.NoError(t, err)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "the operator it names does not disarm the high rate")

	want, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, id, w.MinerId, g125Gov(t, f))
	require.NoError(t, err)
	before := g125Balance(f, w.Creator)
	g125Lottery(t, f, id)
	got := g125Committee(t, f, id)
	require.Equal(t, want, got, "the jury drawAuditCommittee draws")
	require.Contains(t, got, jurors[0], "the juror of the operator it named keeps its seat")
	require.Len(t, got, len(jurors))
	require.Equal(t, before, g125Balance(f, w.Creator), "audited, not paid")
}

// E1, the payee: the same with the payout address the primary names.
func TestG125TheGateIgnoresThePayeeThePrimaryNames(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	w := welcomeMiner(t, f, 1, 0)
	jurors := g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	j0, err := f.keeper.Miner.Get(f.ctx, jurors[0])
	require.NoError(t, err)

	id := g125Undrawn("payee", g125Ordinary(r189NewcomerMaxFee))
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, PayoutAddress: j0.Operator})
	require.NoError(t, err)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "the payee it names does not disarm the high rate")
	g125Lottery(t, f, id)
	require.Contains(t, g125Committee(t, f, id), jurors[0], "the juror of the payee it names keeps its seat")
}

// E1, the accepted consequence: a primary whose work is signed by an operator that holds enough jurors that its
// own jury falls under the floor is drawn at 10000 all the same, deferred, and never paid on that job. It harms
// only itself.
func TestG125APrimaryThatEmptiesItsOwnJuryIsDeferred(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	w := welcomeMiner(t, f, 1, 0)
	y := ssAddr20(t, f, "g125-operator-Y")
	g125JurorsOf(t, f, 100, 12, y)
	g125Jurors(t, f, 140, 3)
	id := g125Undrawn("floor", g125Ordinary(r189NewcomerMaxFee))
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	_, err := srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, Operator: y, PayoutAddress: w.Creator})
	require.NoError(t, err)
	tsPrimaryCommit(t, f, id, w.MinerId, y) // y operates it: y signed its work (CreateCommit)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "15 eligible besides the primary")

	before := g125Balance(f, w.Creator)
	g125Lottery(t, f, id)
	_, aErr := f.keeper.AuditCommittee.Get(f.ctx, id)
	require.Error(t, aErr, "3 jurors left under the floor: no jury anchored")
	sel, err := f.keeper.AuditSelected.Has(f.ctx, id)
	require.NoError(t, err)
	require.True(t, sel, "selected and deferred, unwound past audit_unwind_blocks")
	held, err := f.keeper.HeldFee.Has(f.ctx, id)
	require.NoError(t, err)
	require.True(t, held, "the pay stays held")
	require.Equal(t, before, g125Balance(f, w.Creator), "not paid")
}

// M1, equivalence. One lottery draws several jobs of two pool anchors and two model pairs: a juror's operator
// shared by two jurors and signing a primary's work, a primary that is itself a juror, a human disputer that is a
// juror, a juror paid at that shared operator, a job drawn by its selection marker on a judge only some
// jurors serve, a juror registered between the two anchors. Each jury it anchors is the one
// drawAuditCommittee draws on its own, with the disputer of record.
func TestG125TheMemoisedDrawIsDrawAuditCommittee(t *testing.T) {
	f := initFixture(t)
	g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	jurors := g125Jurors(t, f, 100, 16)
	x := ssAddr20(t, f, "g125-operator-X")
	for i, id := range jurors {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		if i == 3 || i == 4 {
			m.Operator = x
		}
		if i == 6 {
			m.PayoutAddress = x // paid where the operator X is: excluded with it
		}
		if i < 8 {
			m.Served = []types.ServedModel{{ModelId: "g125-judge", SinceHeight: 0}, {ModelId: "g125-embed", SinceHeight: 0}}
		}
		require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
	}
	w := welcomeMiner(t, f, 1, 0)
	n := g125Newcomer(t, f, 2, r189MinStake)
	g125Declare(t, f, n.MinerId)
	w2 := welcomeMiner(t, f, 3, 0)
	w2.Operator = x
	require.NoError(t, f.keeper.Miner.Set(f.ctx, w2.MinerId, w2))
	j5, err := f.keeper.Miner.Get(f.ctx, jurors[5])
	require.NoError(t, err)
	gov := g125Gov(t, f)

	type eqJob struct {
		id, primary, disputer string
		mutate                func(*types.Job)
	}
	jobs := []eqJob{
		{"eq-1", w.MinerId, gov, nil},
		{"eq-2", n.MinerId, gov, nil},
		{"eq-3", w2.MinerId, gov, nil},
		{"eq-4", w.MinerId, j5.Creator, func(j *types.Job) { j.State += "+disputed"; j.Disputer, j.DisputeBond = j5.Creator, 5 }},
		{"eq-5", w.MinerId, gov, func(j *types.Job) { j.JudgeModelId, j.EmbedModelId = "g125-judge", "g125-embed" }},
		{"eq-6", w.MinerId, gov, nil},
	}
	want := map[string][]string{}
	for _, j := range jobs {
		g125Job(t, f, j.id, j.primary, r189NewcomerMaxFee, g125MinerNet)
		if j.mutate != nil {
			job, err := f.keeper.Job.Get(f.ctx, j.id)
			require.NoError(t, err)
			j.mutate(&job)
			require.NoError(t, f.keeper.Job.Set(f.ctx, j.id, job))
		}
	}
	for _, j := range jobs {
		m, err := f.keeper.Miner.Get(f.ctx, j.primary)
		require.NoError(t, err)
		tsPrimaryCommit(t, f, j.id, j.primary, m.Operator) // each primary's work, signed by its operator
	}
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "eq-6", 39), "a second pool anchor")
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, jurors[15], 40), "in the pool frozen at 40, not at 39")
	require.NoError(t, f.keeper.AuditSelected.Set(f.ctx, "eq-5"), "drawn by its marker: 8 jurors serve its judge")
	for _, j := range jobs {
		got, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, j.id, j.primary, j.disputer)
		require.NoError(t, err)
		want[j.id] = got
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(welcomeHeight, j.id)))
	}
	require.NotContains(t, want["eq-2"], n.MinerId, "premise: the primary judges no job of its own")
	require.NotContains(t, want["eq-3"], jurors[3], "premise: the operator the primary names")
	require.NotContains(t, want["eq-3"], jurors[4], "premise: the operator the primary names")
	require.NotContains(t, want["eq-3"], jurors[6], "premise: a juror paid at that operator")
	require.NotContains(t, want["eq-4"], jurors[5], "premise: the human disputer")
	require.Len(t, want["eq-5"], 8, "premise: the jurors of its judge")
	require.NotContains(t, want["eq-6"], jurors[15], "premise: registered after its anchor")

	require.NoError(t, f.keeper.RunOptimisticAuditForTest(f.ctx, welcomeHeight, g125Seed))
	for _, j := range jobs {
		require.Equal(t, want[j.id], g125Committee(t, f, j.id), j.id)
	}
}

// M1, the memo is dropped when a step of the lottery changes who may sit. A deferral that unwinds a job bills
// the unanswered seats of its anchored jury (miner_vitality.go::clearAuditCommittee), and a juror billed to
// judge_missed_draws_max leaves every later pool of the same block. The state is built by hand: a job the
// lottery defers carries no anchored jury through the handlers today, and the memo does not rely on it.
func TestG125TheMemoForgetsTheJurorsAnUnwindBills(t *testing.T) {
	f := initFixture(t)
	g125Params(t, f)
	const h = int64(20_000) // past audit_unwind_blocks, for the job unwound below
	at(f, h, welcomeGenesis+9*welcomeDay)
	jurors := g125Jurors(t, f, 100, 3)
	y := ssAddr20(t, f, "g125-operator-Y")
	jurors = append(jurors, g125JurorsOf(t, f, 110, 14, y)...)
	for _, id := range jurors[:2] {
		require.NoError(t, f.keeper.MinerMissedDraws.Set(f.ctx, id, r189JudgeMissedDrawsMax-1))
	}
	w := welcomeMiner(t, f, 1, 0)
	py := welcomeMiner(t, f, 2, 0)
	py.Operator = y
	require.NoError(t, f.keeper.Miner.Set(f.ctx, py.MinerId, py))

	for _, id := range []string{"m-a", "m-d", "m-z"} {
		primary := w.MinerId
		if id == "m-d" {
			primary = py.MinerId
		}
		g125Job(t, f, id, primary, r189NewcomerMaxFee, g125MinerNet)
		m, err := f.keeper.Miner.Get(f.ctx, primary)
		require.NoError(t, err)
		tsPrimaryCommit(t, f, id, primary, m.Operator) // its work, signed by its operator
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(h, id)))
	}
	// m-d: selected before, its jury of three under the floor once y's jurors are excluded, old enough to unwind,
	// and anchored on the two jurors one draw short of the cap.
	require.NoError(t, f.keeper.AuditSelected.Set(f.ctx, "m-d"))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "m-d", 1))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "m-d", strings.Join(jurors[:2], ",")))
	gov := g125Gov(t, f)
	wantA, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, "m-a", w.MinerId, gov)
	require.NoError(t, err)
	staleZ, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, "m-z", w.MinerId, gov)
	require.NoError(t, err)

	require.NoError(t, f.keeper.RunOptimisticAuditForTest(f.ctx, h, g125Seed))
	job, err := f.keeper.Job.Get(f.ctx, "m-d")
	require.NoError(t, err)
	require.Contains(t, job.State, "+resolved+unwound", "premise: m-d unwound")
	for _, id := range jurors[:2] {
		n, err := f.keeper.MinerMissedDraws.Get(f.ctx, id)
		require.NoError(t, err)
		require.Equal(t, r189JudgeMissedDrawsMax, n, "premise: billed to the cap")
	}
	wantZ, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, "m-z", w.MinerId, gov)
	require.NoError(t, err)
	require.NotEqual(t, staleZ, wantZ, "premise: the billing changed m-z's jury")
	require.Equal(t, wantA, g125Committee(t, f, "m-a"), "drawn before the unwind")
	require.Equal(t, wantZ, g125Committee(t, f, "m-z"), "drawn after it, without the billed jurors")
}

// g125CostWorld is a pool short of a full jury among 300 registered miners that are not judges, a welcomed
// miner without stake and a miner staked at min_stake, the reviewer's set.
func g125CostWorld(t *testing.T) (*fixture, types.Miner, types.Miner) {
	t.Helper()
	f := initFixture(t)
	g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)-1)
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("filler-%03d", i)
		require.NoError(t, f.keeper.Miner.Set(f.ctx, id, types.Miner{MinerId: id, Stake: r189JudgeMinStake}))
		require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, id, 0))
	}
	return f, welcomeMiner(t, f, 1, 0), welcomeMiner(t, f, 2, r189MinStake)
}

// g125LotteryGas runs the lottery of n jobs of this primary, at fee 0 and undrawn at the ordinary rate, on a
// fresh gas meter, and returns the gas: every read and every write the lottery makes.
func g125LotteryGas(t *testing.T, f *fixture, primary, prefix string, n int) uint64 {
	t.Helper()
	ordinary := g125Ordinary(0)
	for i, made := 0, 0; made < n; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		if keeper.AuditDrawForTest(g125Seed, id) < ordinary {
			continue
		}
		g125Job(t, f, id, primary, 0, 0)
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(welcomeHeight, id)))
		made++
	}
	ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.NoError(t, f.keeper.RunOptimisticAuditForTest(ctx, welcomeHeight, g125Seed))
	return ctx.GasMeter().GasConsumed()
}

// M1, cost. A hundred jobs of a welcomed miner, opened in one block, due in one block: the lottery walks the
// miners for the first and reads its memo for the 99 others. Against the same jobs served by a staked miner,
// which the gate never sends to the jury, the extra cost of a hundred is that of one walk and a hundred small
// reads, under three times the extra cost of one job; one walk per job would be about a hundred times it.
func TestG125TheLotteryWalksTheMinersOncePerPool(t *testing.T) {
	f1, w1, s1 := g125CostWorld(t)
	one := g125LotteryGas(t, f1, w1.MinerId, "w1", 1) - g125LotteryGas(t, f1, s1.MinerId, "s1", 1)
	f, w, s := g125CostWorld(t)
	hundred := g125LotteryGas(t, f, w.MinerId, "w", 100) - g125LotteryGas(t, f, s.MinerId, "s", 100)
	t.Logf("extra gas of a welcomed primary: one job %d, a hundred jobs %d (%.1f x)", one, hundred, float64(hundred)/float64(one))
	require.Less(t, hundred, 3*one)
}

// I2. A re-adjudication jury convicts a primary whose record is gone (msg_server_adjudicate.go::AdjudicateDispute,
// the branch that forfeits its held pay): its welcome goes too, so registering the same id again does not bring
// it back.
func TestG125AReadjudicatedVanishedPrimaryLosesTheWelcome(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	gone, err := lateMinerErr(t, f, srv, 9, 0)
	require.NoError(t, err)
	disputer := ssAddr20(t, f, "g125-readjudication")
	job := types.Job{
		JobId: "adj", MinerId: gone, Fee: r189NewcomerMaxFee, State: "open+paid+optimistic+disputed",
		Disputer: disputer, Client: g125Client(t, f),
	}
	require.NoError(t, f.keeper.Job.Set(f.ctx, "adj", job))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "adj", 40))
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "adj", gone))
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "adj__"+gone, types.Commit{ResultCommit: testEmbeddingHash}))
	jurors := g125Jurors(t, f, 100, 4) // the participation floor
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, keeper.RedoAnchorKeyForTest("adj"), strings.Join(jurors, ",")))
	redoVotes(f, t, "adj", types.RedoVerdictInvalid, jurors...) // the fresh jury votes the answer invalid (G154)
	require.NoError(t, f.keeper.Miner.Remove(f.ctx, gone))
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disputer, JobId: "adj"})
	require.NoError(t, err)
	after, err := f.keeper.Job.Get(f.ctx, "adj")
	require.NoError(t, err)
	require.Contains(t, after.State, "+resolved+adjudicated", "premise: convicted by the fresh jury")

	back, err := lateMinerErr(t, f, srv, 9, 0)
	require.NoError(t, err)
	require.Equal(t, gone, back, "premise: the same id")
	g125RequireWithdrawn(t, f, p, gone, "convicted after its record went, registered again")
}

// F2. A conviction whose miner id or job id holds the string delimiter of the store key is refused at
// validation, as InitGenesis would refuse it after.
func TestG125AGenesisConvictionWithTheKeyDelimiterIsRefused(t *testing.T) {
	nul := string(rune(0))
	for _, c := range []struct {
		name         string
		miner, jobID string
	}{
		{"in the miner id", "a" + nul + "b", "j"},
		{"in the job id", "m", "j" + nul},
	} {
		t.Run(c.name, func(t *testing.T) {
			gs := types.DefaultGenesis()
			gs.WelcomeRevoked = []types.WelcomeRevokedEntry{{MinerId: c.miner, JobId: c.jobID}}
			require.ErrorContains(t, keeper.ValidateButForTheMode(gs), "welcome_revoked")
		})
	}
	gs := types.DefaultGenesis()
	gs.WelcomeRevoked = []types.WelcomeRevokedEntry{{MinerId: "m", JobId: ""}}
	keeper.RequireValidButForTheMode(t, gs, "a conviction without a job")
}

// The convictions of ids that are prefixes of one another, and of a miner no longer registered, travel through a
// genesis as they are: the key of a pair encodes its first part with its delimiter (consensus review of G125).
func TestG125RevocationsOfPrefixIdsTravel(t *testing.T) {
	f := initFixture(t)
	for _, r := range [][2]string{{"ghost", ""}, {"ghost", "j1"}, {"ghostx", "j1"}} {
		require.NoError(t, f.keeper.WelcomeRevoked.Set(f.ctx, collections.Join(r[0], r[1])))
	}
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	g := initFixture(t)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Equal(t, gs.WelcomeRevoked, again.WelcomeRevoked)
	require.Len(t, again.WelcomeRevoked, 3)
}
