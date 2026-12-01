package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16, wave 3: the judges' pay, x/jobs side. The emission side is
// x/emission/keeper/s5_judge_pay_test.go.

// s5Settle opens and settles one optimistic job of `fee` with the given judge share, fully held.
func s5Settle(t *testing.T, f *fixture, jobId string, fee, shareBps uint64) types.Job {
	t.Helper()
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("s5payClient_________________"))
	require.NoError(t, err)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.AuditSampleBps = 10000 // certain audit: the Nash guard then accepts any fee
	p.HoldBps = 10000
	p.JudgeShareBps = shareBps
	if shareBps > 0 {
		p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
	}
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	id := deriveIDFor(t, f, creator)
	if has, _ := f.keeper.Miner.Has(f.ctx, id); !has {
		_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: creator, Stake: 1000})
		require.NoError(t, err)
	}
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: creator, JobId: jobId, Fee: fee})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: jobId + "__" + id, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: creator, JobId: jobId})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(f.ctx, jobId)
	require.NoError(t, err)
	return job
}

// Rule: the judges' share comes out of the miner's part and is retained with the job. Twin: at 0 the
// settlement is the epoch 15 one.
func TestS5_TheJudgesShareIsTakenFromTheMinersPartAndRetained(t *testing.T) {
	f := initFixture(t)
	s5Settle(t, f, "jPay", 100000, 800)
	share, err := f.keeper.HeldJudgeShare.Get(f.ctx, "jPay")
	require.NoError(t, err)
	require.Equal(t, uint64(8000), share, "8 % of the whole fee")
	held, err := f.keeper.HeldFee.Get(f.ctx, "jPay")
	require.NoError(t, err)
	require.Equal(t, uint64(72000), held, "100000 - 5 % burn - 15 % cut - 8 % judges")
	require.Equal(t, uint64(100000), f.keeper.RetainedTotalForTest(f.ctx, "jPay"), "the whole fee is retained: miner, burn, cut and judges")

	g := initFixture(t)
	s5Settle(t, g, "jPay0", 100000, 0)
	_, err = g.keeper.HeldJudgeShare.Get(g.ctx, "jPay0")
	require.Error(t, err, "no share at 0")
	held, err = g.keeper.HeldFee.Get(g.ctx, "jPay0")
	require.NoError(t, err)
	require.Equal(t, uint64(80000), held)
}

// Rule: finality sends the share to the emission module and has it counted there; a refund gives it
// back to the client; a counter that refuses keeps the share retained for a retry.
func TestS5_TheJudgesShareIsPaidAtFinalityAndRefundedOnARefund(t *testing.T) {
	t.Run("finality", func(t *testing.T) {
		f := initFixture(t)
		job := s5Settle(t, f, "jFin", 100000, 800)
		f.keeper.ReleaseHeldForTest(f.ctx, &job)
		require.Equal(t, uint64(8000), f.emission.judgeFees, "counted in JudgeFees")
		require.Equal(t, "8000udndr", f.bank.mod["emission"].String(), "and the coins are in the emission module account")
		_, err := f.keeper.HeldJudgeShare.Get(f.ctx, "jFin")
		require.Error(t, err, "paid: the key is gone")
	})
	t.Run("refund", func(t *testing.T) {
		f := initFixture(t)
		job := s5Settle(t, f, "jRef", 100000, 800)
		clientAcc, err := f.addressCodec.StringToBytes(job.Client)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(clientAcc), sdk.NewCoins())
		refunded := f.keeper.RefundRetainedToClientForTest(f.ctx, &job, keeper.RedundantTestParams(), nil)
		require.Equal(t, uint64(100000), refunded, "the client gets back the whole fee, the judges' share included")
		require.Zero(t, f.emission.judgeFees, "nothing reaches the judges")
		_, err = f.keeper.HeldJudgeShare.Get(f.ctx, "jRef")
		require.Error(t, err)
	})
	t.Run("counter refuses", func(t *testing.T) {
		f := initFixture(t)
		job := s5Settle(t, f, "jRetry", 100000, 800)
		f.emission.failJudge = true
		f.keeper.ReleaseHeldForTest(f.ctx, &job)
		share, err := f.keeper.HeldJudgeShare.Get(f.ctx, "jRetry")
		require.NoError(t, err)
		require.Equal(t, uint64(8000), share, "kept retained")
		queued, err := f.keeper.PendingHeldRelease.Has(f.ctx, "jRetry")
		require.NoError(t, err)
		require.True(t, queued, "and queued for the retry")
		f.emission.failJudge = false
		f.keeper.ReleaseHeldForTest(f.ctx, &job)
		require.Equal(t, uint64(8000), f.emission.judgeFees, "the retry pays it once")
	})
}

// Rule: a judgement revealed in time is one unit, an abstention none, and nothing is counted while
// the pay is off.
func TestS5_ARevealedJudgementIsAPaidSeatAndAnAbstentionIsNot(t *testing.T) {
	for _, mode := range []types.JudgePayMode{types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE, types.JudgePayMode_JUDGE_PAY_MODE_OFF} {
		t.Run(mode.String(), func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops := s5Sealed(t, f, "jU3", 4)
			p, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			p.JudgePayMode = mode
			p.JudgeShareBps = 800
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			votes := []types.VerdictVote{vVal, vInv, vAbs, vAbsAns}
			for i, id := range ids {
				require.NoError(t, s5Seal(f, srv, 2, "jU3", id, ops[i], votes[i], s5Salt(i)))
			}
			for i, id := range ids {
				require.NoError(t, s5Reveal(f, srv, 12, "jU3", id, ops[i], votes[i], s5Salt(i)))
			}
			for i, id := range ids {
				n, err := f.keeper.JudgeSeatUnits.Get(f.ctx, id)
				if mode == types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE && i < 2 {
					require.NoError(t, err)
					require.Equal(t, uint64(1), n, "a judgement is one unit")
				} else {
					require.Error(t, err, "no unit for %s (vote %s, mode %s)", id, votes[i], mode)
				}
			}
		})
	}
}

// Rule: the epoch reads the units and forgets them; presence pays units, weighted units times the
// weight in the last list, a judge absent from it nothing, no list nothing; a departed judge earns
// nothing.
func TestS5_TakeJudgeSeatsSharesByModeAndForgets(t *testing.T) {
	setup := func(t *testing.T, mode types.JudgePayMode) *fixture {
		f := initFixture(t)
		for _, id := range []string{"jA", "jB", "jC"} {
			a59Miner(t, f, id, 1000)
		}
		p := keeper.RedundantTestParams()
		p.JudgePayMode = mode
		p.JudgeShareBps = 800
		p.JudgeWeightsSigner = ssAddr20(t, f, "s5-signer")
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
		require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "jA", 2))
		require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "jB", 3))
		require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "gone", 5))
		return f
	}
	payee := func(t *testing.T, f *fixture, id string) string {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		return keeper.PayeeOf(m)
	}
	t.Run("presence", func(t *testing.T) {
		f := setup(t, types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE)
		got, err := f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Len(t, got, 2, "the departed judge earns nothing")
		require.Equal(t, payee(t, f, "jA"), got[0].Payee.String())
		require.Equal(t, uint64(2), got[0].Shares)
		require.Equal(t, uint64(3), got[1].Shares)
		again, err := f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Empty(t, again, "the units are forgotten once read")
	})
	t.Run("weighted", func(t *testing.T) {
		f := setup(t, types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED)
		got, err := f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Empty(t, got, "no list, no pay")
		require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "jA", 2))
		require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "jB", 3))
		require.NoError(t, f.keeper.JudgeWeights.Set(f.ctx, collections.Join(uint64(1), "jA"), 5000))
		require.NoError(t, f.keeper.JudgeWeights.Set(f.ctx, collections.Join(uint64(2), "jB"), 10000))
		require.NoError(t, f.keeper.JudgeWeightsPeriod.Set(f.ctx, 2))
		got, err = f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Len(t, got, 1, "only the last list is read: jA is not in it")
		require.Equal(t, payee(t, f, "jB"), got[0].Payee.String())
		require.Equal(t, uint64(30000), got[0].Shares, "3 units x 10000")
	})
	t.Run("off", func(t *testing.T) {
		f := setup(t, types.JudgePayMode_JUDGE_PAY_MODE_OFF)
		got, err := f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

// Rule: only the signer posts, a list is written once per period and periods go up, entries are
// unique and bounded; a trap root is written once, in lowercase hex.
func TestS5_WeightListsAndTrapRootsAreTheSignersOnceEach(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	signer := ssAddr20(t, f, "s5-signer")
	stranger := ssAddr20(t, f, "s5-stranger")
	// G155: a period is at most the height plus one emission epoch; periods 1 to 3 fit at height 1.
	f.emission.epochBlocks = 100
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(1)
	p := keeper.RedundantTestParams()
	_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 1})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "with no signer named, nobody posts")
	p.JudgeWeightsSigner = signer
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	w := func(id string, bps uint64) types.JudgeWeight { return types.JudgeWeight{MinerId: id, WeightBps: bps} }

	for name, tc := range map[string]struct {
		msg *types.MsgPostJudgeWeights
		err error
	}{
		"stranger":       {&types.MsgPostJudgeWeights{Signer: stranger, Period: 1}, sdkerrors.ErrUnauthorized},
		"period zero":    {&types.MsgPostJudgeWeights{Signer: signer, Period: 0}, sdkerrors.ErrInvalidRequest},
		"weight too big": {&types.MsgPostJudgeWeights{Signer: signer, Period: 1, Entries: []types.JudgeWeight{w("a", 10001)}}, sdkerrors.ErrInvalidRequest},
		"duplicate":      {&types.MsgPostJudgeWeights{Signer: signer, Period: 1, Entries: []types.JudgeWeight{w("a", 1), w("a", 2)}}, sdkerrors.ErrInvalidRequest},
		"empty id":       {&types.MsgPostJudgeWeights{Signer: signer, Period: 1, Entries: []types.JudgeWeight{w("", 1)}}, sdkerrors.ErrInvalidRequest},
	} {
		_, err := srv.PostJudgeWeights(f.ctx, tc.msg)
		require.ErrorIs(t, err, tc.err, name)
	}
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 3, Entries: []types.JudgeWeight{w("a", 7000), w("b", 0)}})
	require.NoError(t, err)
	got, err := f.keeper.JudgeWeights.Get(f.ctx, collections.Join(uint64(3), "a"))
	require.NoError(t, err)
	require.Equal(t, uint64(7000), got)
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 3, Entries: []types.JudgeWeight{w("a", 1)}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "a list is written once")
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 2})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "periods only go up")
	got, err = f.keeper.JudgeWeights.Get(f.ctx, collections.Join(uint64(3), "a"))
	require.NoError(t, err)
	require.Equal(t, uint64(7000), got, "never replaced")

	root := strings.Repeat("ab", 32)
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: stranger, Period: 1, Root: root})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 1, Root: strings.ToUpper(root)})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 1, Root: root})
	require.NoError(t, err)
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 1, Root: strings.Repeat("cd", 32)})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "a root is published once")
}

// Rule: a pay that is on needs a share, weighted needs a signer, the share keeps the miner's part
// above zero, and the signer is an address.
func TestS5_JudgePayParamsAreConsistent(t *testing.T) {
	ok := keeper.RedundantTestParams()
	ok.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED
	ok.JudgeShareBps = 800
	ok.JudgeWeightsSigner = "cosmos1vy6njtt0wqkhqdfe944ywqqqqqqqqqqqe6p9ng"
	keeper.RequireValidButForTheMode(t, ok)
	for name, m := range map[string]func(*types.Params){
		"on without a share": func(p *types.Params) { p.JudgeShareBps = 0 },
		"weighted unsigned":  func(p *types.Params) { p.JudgeWeightsSigner = "" },
		"signer not bech32":  func(p *types.Params) { p.JudgeWeightsSigner = "not-an-address" },
		"miner part gone":    func(p *types.Params) { p.JudgeShareBps = 10000 - p.FeeBurnBps - p.ProtocolFeeBps },
		"unknown mode":       func(p *types.Params) { p.JudgePayMode = types.JudgePayMode(7) },
	} {
		p := ok
		m(&p)
		require.Error(t, keeper.ValidateButForTheMode(p), name)
	}
	presence := ok
	presence.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
	presence.JudgeWeightsSigner = ""
	keeper.RequireValidButForTheMode(t, presence, "presence needs no signer")
}

// Rule: the judges' pay travels through genesis; what no handler would accept is refused.
func TestS5_TheJudgesPayTravelsThroughGenesis(t *testing.T) {
	f := initFixture(t)
	s5Settle(t, f, "jGen", 100000, 800)
	require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, "jx", 4))
	require.NoError(t, f.keeper.JudgeWeights.Set(f.ctx, collections.Join(uint64(2), "jx"), 9000))
	require.NoError(t, f.keeper.JudgeWeightsPeriod.Set(f.ctx, 2))
	require.NoError(t, f.keeper.JudgeTrapRoots.Set(f.ctx, 2, strings.Repeat("ef", 32)))
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []types.HeldAmount{{JobId: "jGen", Amount: 8000}}, gs.HeldJudgeShare)
	require.Equal(t, []types.Uint64Entry{{Key: "jx", Value: 4}}, gs.JudgeSeatUnits)
	require.Equal(t, []types.JudgeWeightEntry{{Period: 2, MinerId: "jx", WeightBps: 9000}}, gs.JudgeWeights)
	require.Equal(t, uint64(2), gs.JudgeWeightsPeriod)
	require.Len(t, gs.JudgeTrapRoots, 1)

	g := initFixture(t)
	// The fixture imports at height 0, so the periods are held to block 1 plus one emission epoch
	// (genesis.go::checkImportedJudgePeriods); a chain has an epoch, the mock's default of 0 refuses any period.
	g.emission.epochBlocks = 100
	carried := types.DefaultGenesis()
	carried.HeldJudgeShare, carried.JudgeSeatUnits, carried.JudgeWeights = gs.HeldJudgeShare, gs.JudgeSeatUnits, gs.JudgeWeights
	carried.JudgeWeightsPeriod, carried.JudgeTrapRoots = gs.JudgeWeightsPeriod, gs.JudgeTrapRoots
	keeper.RequireValidButForTheMode(t, carried)
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *carried))
	share, err := g.keeper.HeldJudgeShare.Get(g.ctx, "jGen")
	require.NoError(t, err)
	require.Equal(t, uint64(8000), share)
	w, err := g.keeper.JudgeWeights.Get(g.ctx, collections.Join(uint64(2), "jx"))
	require.NoError(t, err)
	require.Equal(t, uint64(9000), w)
	period, err := g.keeper.JudgeWeightsPeriod.Get(g.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), period)

	for name, m := range map[string]func(*types.GenesisState){
		"weight after the last period": func(s *types.GenesisState) { s.JudgeWeightsPeriod = 1 },
		"weight above 10000":           func(s *types.GenesisState) { s.JudgeWeights[0].WeightBps = 10001 },
		"root not hex":                 func(s *types.GenesisState) { s.JudgeTrapRoots[0].Root = "xyz" },
		"units with no id":             func(s *types.GenesisState) { s.JudgeSeatUnits[0].Key = "" },
	} {
		c := *carried
		c.JudgeWeights = append([]types.JudgeWeightEntry(nil), carried.JudgeWeights...)
		c.JudgeTrapRoots = append([]types.TrapRootEntry(nil), carried.JudgeTrapRoots...)
		c.JudgeSeatUnits = append([]types.Uint64Entry(nil), carried.JudgeSeatUnits...)
		m(&c)
		require.Error(t, keeper.ValidateButForTheMode(c), name)
	}
}
