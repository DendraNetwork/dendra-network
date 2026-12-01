package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G154: the plain embedding leaves the chain. A primary commit carries the hash of its embedding
// (types.EmbeddingHash), never the vector; the re-commit of a re-executed vector is retired; a redo jury in the open
// votes by `<job>__redo__verdict__<juror>`, "0" or "1", tallied like the audit jury and the sealed redo jury
// (antievasion.go::juryTally). The chain computes no cosine any more. chat-gratuit-s1 rides along: a job its payer
// declares sponsored earns its miner no demand right.

// testEmbeddingHash is a primary result_commit of the right form: the embedding hash of a fixture vector.
var testEmbeddingHash = embeddingHashOf("12,-3,7")

// embeddingHashOf is the result_commit a fixture's primary commit carries for the embedding text it used to post: the
// embedding hash of that text under fixed parts, so equal texts give equal results and distinct texts distinct ones,
// as before G154. The chain checks the form, never the opening.
func embeddingHashOf(embedding string) string {
	return types.EmbeddingHash("fixture-job", "fixture-miner", "", "fixture-salt", embedding)
}

// fixtureResultFor is the result_commit of a fixture's commit under key, for the helpers that build commits of every
// genre: embeddingHashOf(result) on a primary key, result unchanged on any other.
func fixtureResultFor(key, result string) string {
	if p, ok := types.ParseCommitKey(key); ok && p.Kind == types.CommitKeyPrimary {
		return embeddingHashOf(result)
	}
	return result
}

// g154Operator registers one miner whose operator signs its commits, and opens job under jobId.
func g154Operator(t *testing.T, f *fixture, jobId string) (types.MsgServer, string, string) {
	t.Helper()
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	id := deriveIDFor(t, f, op)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, MinerId: id, Operator: op, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, jobId, types.Job{JobId: jobId}))
	return srv, op, id
}

// A primary commit carries the embedding hash, exactly 64 lowercase hex digits; the vector it carried until G154 is
// refused, and a refusal writes nothing.
func TestG154PrimaryCommitCarriesTheEmbeddingHashNotTheVector(t *testing.T) {
	f := initFixture(t)
	srv, op, id := g154Operator(t, f, "jE1")
	key := "jE1__" + id
	valid := types.EmbeddingHash("jE1", id, "", "salt", "12,-3,7")
	require.True(t, types.IsAnswerHash(valid), "premise: the embedding hash has the form of a SHA-256 in lowercase hex")
	for label, r := range map[string]string{
		"a vector":       "12,-3,7",
		"one component":  "12",
		"absent":         "",
		"63 digits":      valid[:63],
		"upper case":     strings.ToUpper(valid),
		"trailing space": valid[:63] + " ",
	} {
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: key, ResultCommit: r, AnswerHash: testAnswerHash})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, label)
		require.ErrorContains(t, err, "result_commit", label)
		has, herr := f.keeper.Commit.Has(f.ctx, key)
		require.NoError(t, herr)
		require.False(t, has, "%s: a refused commit was written", label)
	}
	_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: key, ResultCommit: valid, AnswerHash: testAnswerHash})
	require.NoError(t, err)
	got, err := f.keeper.Commit.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, valid, got.ResultCommit)
}

// The re-commit of a re-executed vector (`<job>__redo__<juror>`) is retired: nothing reads it, and its vector would
// be public. Whatever it carries, it is refused.
func TestG154RedoReCommitIsRefused(t *testing.T) {
	f := initFixture(t)
	srv, op, id := g154Operator(t, f, "jE2")
	for _, r := range []string{"12,-3,7", "0", "1", testEmbeddingHash} {
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: "jE2__redo__" + id, ResultCommit: r})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, r)
		require.ErrorContains(t, err, "redo jury votes", r)
	}
	has, err := f.keeper.Commit.Has(f.ctx, "jE2__redo__"+id)
	require.NoError(t, err)
	require.False(t, has)
}

// A redo juror's verdict in the open (`<job>__redo__verdict__<juror>`) is "0" (invalid) or "1" (valid), nothing else:
// a vector there would read as a valid vote.
func TestG154RedoVerdictIsZeroOrOne(t *testing.T) {
	f := initFixture(t)
	srv, op, id := g154Operator(t, f, "jE3")
	for i, r := range []string{"", "2", "12,-3,7", " 1", "01", "0 "} {
		job := fmt.Sprintf("jE3r%d", i)
		require.NoError(t, f.keeper.Job.Set(f.ctx, job, types.Job{JobId: job}))
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: job + "__redo__verdict__" + id, ResultCommit: r})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "%q", r)
		require.ErrorContains(t, err, "result_commit", "%q", r)
	}
	for i, r := range []string{"0", "1"} {
		job := fmt.Sprintf("jE3a%d", i)
		require.NoError(t, f.keeper.Job.Set(f.ctx, job, types.Job{JobId: job}))
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: job + "__redo__verdict__" + id, ResultCommit: r})
		require.NoError(t, err, r)
	}
}

// The optimistic settlement takes the embedding hash as the primary's proof of work, as it took a readable vector.
func TestG154OptimisticSettlementTakesTheEmbeddingHash(t *testing.T) {
	f, srv, client, op, id := g154Optimistic(t, false)
	_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: "jCD__" + id, ResultCommit: testEmbeddingHash, AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: "jCD"})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(f.ctx, "jCD")
	require.NoError(t, err)
	require.Contains(t, job.State, "+paid+optimistic")
}

// g154Optimistic is an optimistic chain with one miner and a client that opened jCD for 80 (as in
// TestADR025OptimisticCutAndDemand: the right is treasury+team = 6), sponsored or not.
func g154Optimistic(t *testing.T, sponsored bool) (*fixture, types.MsgServer, string, string, string) {
	t.Helper()
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	client, err := f.addressCodec.BytesToString([]byte("clientAAAA__________________"))
	require.NoError(t, err)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	id := deriveIDFor(t, f, op)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, Operator: op, MinerId: id, Stake: 1000})
	require.NoError(t, err)
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "jCD", Fee: 80, Sponsored: sponsored})
	require.NoError(t, err)
	return f, srv, client, op, id
}

// chat-gratuit-s1: a job its payer declares sponsored (the gateway's free tier pays for someone else's question) earns
// its miner no demand right, so no subsidy at finality. The same job unsponsored keeps the right.
func TestG154SponsoredJobEarnsNoDemand(t *testing.T) {
	for _, sponsored := range []bool{false, true} {
		f, srv, client, op, id := g154Optimistic(t, sponsored)
		job, err := f.keeper.Job.Get(f.ctx, "jCD")
		require.NoError(t, err)
		require.Equal(t, sponsored, job.Sponsored, "the job keeps what its payer declared")
		_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: "jCD__" + id, ResultCommit: testEmbeddingHash, AnswerHash: testAnswerHash})
		require.NoError(t, err)
		_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: "jCD"})
		require.NoError(t, err)
		has, err := f.keeper.HeldDemand.Has(f.ctx, "jCD")
		require.NoError(t, err)
		require.Equal(t, !sponsored, has, "sponsored=%v", sponsored)
		// The cut itself is unchanged: only the right to demand goes.
		team, err := f.keeper.HeldTeamShare.Get(f.ctx, "jCD")
		require.NoError(t, err)
		require.Equal(t, uint64(2), team, "sponsored=%v", sponsored)
	}
}

// g154OpenRedoCase is s5RedoCase with the redo jury in the open: sealed verdicts unarmed, no sealed clock.
func g154OpenRedoCase(t *testing.T, state string) (*fixture, types.MsgServer, []string, []string, string) {
	t.Helper()
	return g154OpenRedoJob(t, state, false)
}

func g154OpenRedoJob(t *testing.T, state string, sponsored bool) (*fixture, types.MsgServer, []string, []string, string) {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	aeFundModule(f)
	a59Miner(t, f, "pR", 1_000_000)
	ids := make([]string, 5)
	ops := make([]string, 5)
	for i := range ids {
		ids[i] = fmt.Sprintf("x%d", i)
		ops[i] = a59Miner(t, f, ids[i], 1000)
	}
	a59Declare(t, f, 1, ids...)
	redoAnchor(f, t, "jR5", ids...)
	disp, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("disputer_s5_redo____")))
	require.NoError(t, err)
	client, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("client_s5_redo______")))
	require.NoError(t, err)
	require.NoError(t, gvSetJob(f, f.ctx, "jR5", types.Job{
		JobId: "jR5", State: state, MinerId: "pR", Client: client, Fee: 100000,
		Disputer: disp, DisputeHeight: 1, DisputeBond: 500, Sponsored: sponsored,
	}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jR5", 70000))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jR5", 1))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jR5__humandispute", disp))
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "jR5", "pR"))
	return f, srv, ids, ops, disp
}

func g154RedoVote(t *testing.T, f *fixture, srv types.MsgServer, h int64, id, op, vote string) {
	t.Helper()
	_, err := srv.CreateCommit(s5At(f, h), &types.MsgCreateCommit{Creator: op, JobId: "jR5__redo__verdict__" + id, ResultCommit: vote})
	require.NoError(t, err)
}

// A redo jury in the open votes by its verdicts, and AdjudicateDispute decides on them at the bar of the audit jury:
// four invalid of five convict, four valid of five vindicate. A verdict is the seat's answer.
func TestG154OpenRedoJuryVotesByItsVerdicts(t *testing.T) {
	t.Run("four invalid convict", func(t *testing.T) {
		f, srv, ids, ops, disp := g154OpenRedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids {
			v := "0"
			if i == 4 {
				v = "1"
			}
			g154RedoVote(t, f, srv, 5, id, ops[i], v)
		}
		last, err := f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[0])
		require.NoError(t, err)
		require.Equal(t, uint64(5), last, "the open redo verdict is the seat's answer")
		_, err = srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		require.NoError(t, err)
		require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated")
		m, err := f.keeper.Miner.Get(f.ctx, "pR")
		require.NoError(t, err)
		require.Less(t, m.Stake, uint64(1_000_000), "the primary is slashed")
	})
	t.Run("four valid vindicate", func(t *testing.T) {
		f, srv, ids, ops, disp := g154OpenRedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids {
			v := "1"
			if i == 4 {
				v = "0"
			}
			g154RedoVote(t, f, srv, 5, id, ops[i], v)
		}
		_, err := srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		require.NoError(t, err)
		require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated")
		m, err := f.keeper.Miner.Get(f.ctx, "pR")
		require.NoError(t, err)
		require.Equal(t, uint64(1_000_000), m.Stake, "the primary is not slashed")
		has, err := f.keeper.HeldFee.Has(f.ctx, "jR5")
		require.NoError(t, err)
		require.False(t, has, "the retention is released")
	})
	t.Run("below the floor nothing concludes", func(t *testing.T) {
		f, srv, ids, ops, disp := g154OpenRedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids[:3] {
			g154RedoVote(t, f, srv, 5, id, ops[i], "0")
		}
		_, err := srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.NotContains(t, s5State(t, f, "jR5"), "resolved")
	})
	t.Run("a redundant settlement is not judged", func(t *testing.T) {
		f, srv, ids, ops, disp := g154OpenRedoCase(t, "open+paid+disputed")
		for i, id := range ids {
			g154RedoVote(t, f, srv, 5, id, ops[i], "0")
		}
		_, err := srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "optimistic primary only")
	})
}

// The dispute's deadline concludes a redo jury in the open as AdjudicateDispute would, instead of releasing the
// retention to a primary its jury convicted; below the bar it falls back to the silent-jury branch.
func TestG154TheDisputeDeadlineConcludesAnOpenRedoJury(t *testing.T) {
	t.Run("at the bar", func(t *testing.T) {
		f, srv, ids, ops, _ := g154OpenRedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids[:4] {
			g154RedoVote(t, f, srv, 5, id, ops[i], "0")
		}
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(17), "jR5")))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 17)))
		require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated", "concluded as AdjudicateDispute would")
		m, err := f.keeper.Miner.Get(f.ctx, "pR")
		require.NoError(t, err)
		require.Less(t, m.Stake, uint64(1_000_000), "the convicted primary is slashed, not released")
	})
	t.Run("below the bar", func(t *testing.T) {
		f, srv, ids, ops, _ := g154OpenRedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids[:2] {
			g154RedoVote(t, f, srv, 5, id, ops[i], "0")
		}
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(17), "jR5")))
		ctx := s5At(f, 17)
		require.NoError(t, f.keeper.EndBlock(ctx))
		state := s5State(t, f, "jR5")
		require.Contains(t, state, "+resolved")
		require.NotContains(t, state, "adjudicated", "the silent-jury branch, not a verdict")
		// The participation the deadline reports counts the open redo verdicts of the jurors who answered.
		responders := ""
		for _, ev := range sdk.UnwrapSDKContext(ctx).EventManager().Events() {
			if ev.Type != "redo_participation" {
				continue
			}
			for _, a := range ev.Attributes {
				if a.Key == "responders" {
					responders = a.Value
				}
			}
		}
		require.Equal(t, "2", responders, "the two open redo verdicts are counted")
	})
}

// A sponsored job never had a demand right, so refunding its client reverses none: the demand the miner earned on
// its other jobs stays. The same refund on an unsponsored job already final reverses its right (the twin proves the
// bench sees the reversal).
func TestG154RefundingASponsoredJobTakesNoDemand(t *testing.T) {
	for _, sponsored := range []bool{false, true} {
		f, srv, ids, ops, disp := g154OpenRedoJob(t, "open+paid+optimistic+disputed", sponsored)
		m, err := f.keeper.Miner.Get(f.ctx, "pR")
		require.NoError(t, err)
		m.Demand = 1_000_000
		require.NoError(t, f.keeper.Miner.Set(f.ctx, "pR", m))
		for i, id := range ids[:4] {
			g154RedoVote(t, f, srv, 5, id, ops[i], "0")
		}
		_, err = srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		require.NoError(t, err)
		m, err = f.keeper.Miner.Get(f.ctx, "pR")
		require.NoError(t, err)
		if sponsored {
			require.Equal(t, uint64(1_000_000), m.Demand, "a sponsored job reverses no demand")
		} else {
			require.Less(t, m.Demand, uint64(1_000_000), "premise: the unsponsored twin reverses its right")
		}
	}
}

// The redundant semantic settlement compared vectors by cosine: retired, in both its handlers.
func TestG154RedundantSemanticSettlementIsRetired(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Zero(t, p.VerificationMode, "premise: mode 0")
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jK3", types.Job{JobId: "jK3", State: "open", Fee: 1000}))
	_, err = srv.VerifySemantic(f.ctx, &types.MsgVerifySemantic{Creator: creator, JobId: "jK3"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "retired")
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: creator, JobId: "jK3"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "retired")
}

// A genesis cannot hold what the handler refuses: a vector in a primary commit, a re-commit, a redo verdict other than
// "0" or "1". The import names the commit and writes nothing.
func TestG154InitGenesisAppliesTheResultRule(t *testing.T) {
	refused := map[string]types.Commit{
		"primary vector":     {JobId: "jG__minerA", AnswerHash: testAnswerHash, ResultCommit: "12,-3,7"},
		"primary absent":     {JobId: "jG__minerA", AnswerHash: testAnswerHash},
		"re-commit":          {JobId: "jG__redo__minerC", ResultCommit: "12,-3,7"},
		"redo verdict two":   {JobId: "jG__redo__verdict__minerD", ResultCommit: "2"},
		"redo verdict empty": {JobId: "jG__redo__verdict__minerD"},
	}
	for label, c := range refused {
		t.Run(label, func(t *testing.T) {
			f := initFixture(t)
			err := f.keeper.InitGenesis(f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), CommitMap: []types.Commit{c}})
			require.ErrorContains(t, err, c.JobId)
			has, herr := f.keeper.Commit.Has(f.ctx, c.JobId)
			require.NoError(t, herr)
			require.False(t, has)
		})
	}
	f := initFixture(t)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, f.keeper, f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), CommitMap: []types.Commit{
		{JobId: "jG__minerA", AnswerHash: testAnswerHash, ResultCommit: testEmbeddingHash},
		{JobId: "jG__redo__verdict__minerD", ResultCommit: "1"},
		{JobId: "jG__verdict__minerB", ResultCommit: "0"},
	}}))
}

// The raw settlement (mode 0) pays a strict majority of equal commits, never a plurality. Since G154 each honest
// embedding hash names its miner and its salt, so three honest members commit three distinct results: a plurality
// rule would hand the whole escrow to the member whose hash sorts first, and the salt is the miner's to grind. Payout
// and SettlePay refuse, nothing moves; two equal commits out of three still pay the two.
func TestG154RawSettlementWantsAStrictMajority(t *testing.T) {
	distinct := map[string]string{"ma": "1,2,3", "mb": "4,5,6", "mc": "7,8,9"}

	t.Run("Payout refuses three distinct results", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		client, ops := ssSetup(t, f, "jPlur", distinct, 10000)
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "anyone"), JobId: "jPlur"})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "no strict majority")
		for id, op := range ops {
			require.Zero(t, ssBal(t, f, op), "member %s is paid nothing", id)
		}
		require.Zero(t, ssBal(t, f, client))
		require.Equal(t, "10000udndr", f.bank.mod[types.ModuleName].String(), "the escrow stays whole")
		job, gErr := f.keeper.Job.Get(f.ctx, "jPlur")
		require.NoError(t, gErr)
		require.NotContains(t, job.State, "paid")
	})

	t.Run("Payout pays a strict majority", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		_, ops := ssSetup(t, f, "jMaj", map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "7,8,9"}, 10000)
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "anyone"), JobId: "jMaj"})
		require.NoError(t, err)
		require.Equal(t, uint64(4750), ssBal(t, f, ops["ma"]))
		require.Equal(t, uint64(4750), ssBal(t, f, ops["mb"]))
		require.Zero(t, ssBal(t, f, ops["mc"]))
	})

	t.Run("SettlePay refuses three distinct results", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		client, ops := ssSetup(t, f, "jPlurSP", distinct, 0)
		cbz, err := f.addressCodec.StringToBytes(client)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(cbz), sdk.NewCoins(sdk.NewInt64Coin("udndr", 900)))
		_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: "jPlurSP", Amount: 900})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "no strict majority")
		for id, op := range ops {
			require.Zero(t, ssBal(t, f, op), "member %s is paid nothing", id)
		}
		require.Equal(t, uint64(900), ssBal(t, f, client), "the client keeps its money")
	})
}
