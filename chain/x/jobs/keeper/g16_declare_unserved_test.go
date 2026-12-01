package keeper_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G16: a job nobody served returns its escrow before the expiry, on a permissionless declaration.
//
// MsgDeclareUnserved books a job whose committee has been able to answer for `job_early_expiry_blocks`
// blocks and none of whose members has committed; the EndBlocker of the same block judges it again, after
// every transaction of the block, and returns the whole fee to the job's client. The refund, the marker and
// the event are those of the expiry pass (job_expiry.go::expireUnservedJob), through the one function both
// exits share (job_expiry.go::refundUnservedJob). The benches drive the shipped message, the shipped commits
// and the shipped EndBlocker; each "it refunds" case has its "it does not" twin, and each refusal checks that
// nothing moved.

// g16Early is the job_early_expiry_blocks of the benches: above the reveal delays they use, below the
// compiled expiry. The jobs open at height 10 (open_job_models_test.go::armedRegistry) without a reveal
// delay, so their committee can answer from height 10 and the declaration is admitted from g16Open+g16Early.
const (
	g16Early = 1000
	g16Open  = 10
)

// The refusal reasons, as the handler words them.
const (
	g16Dormant  = "job_early_expiry_blocks = 0"
	g16Absent   = "does not exist"
	g16NoFee    = "no escrow"
	g16NotOpen  = "not open"
	g16TooYoung = "too young"
	g16NoAge    = "no answer anchor"
	g16AgeRead  = "answer anchor unreadable"
	g16NoDraw   = "work committee not derivable"
	g16Unread   = "commit store unreadable"
	g16Served   = "served by a member of its work committee"
	g16NoParams = "module parameters unreadable"
	g16Pending  = "already declared unserved"
)

// g16Arm posts job_early_expiry_blocks. The premise is the bound Params.Validate applies, read from the
// expiry the keeper applies, so no case runs on a value the chain would refuse.
func g16Arm(t *testing.T, f *fixture, ctx sdk.Context, early uint64) {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.JobEarlyExpiryBlocks = early
	require.Greater(t, early, p.CommitteeRevealDelay, "premise: above the reveal delay")
	require.Less(t, early, uint64(keeper.EffectiveJobExpiryForTest(p)), "premise: below the expiry")
	require.NoError(t, f.keeper.Params.Set(ctx, p))
}

// g16Refunds returns the `job_expired_refunded` events of a context, as attribute maps.
func g16Refunds(c sdk.Context) []map[string]string {
	var out []map[string]string
	for _, e := range c.EventManager().Events() {
		if e.Type != "job_expired_refunded" {
			continue
		}
		attrs := map[string]string{}
		for _, a := range e.Attributes {
			attrs[a.Key] = a.Value
		}
		out = append(out, attrs)
	}
	return out
}

// g16Snap is what a refusal must leave untouched: the job's state, the client, the sender, the module and
// the job's expiry appointment.
type g16Snap struct {
	state                  string
	client, sender, module int64
	pending                []int64
}

func g16Take(t *testing.T, f *fixture, ctx sdk.Context, jobId string, client, sender sdk.AccAddress) g16Snap {
	t.Helper()
	s := g16Snap{
		client: f.bank.balOf(client).AmountOf("udndr").Int64(),
		sender: f.bank.balOf(sender).AmountOf("udndr").Int64(),
		module: f.bank.mod[types.ModuleName].AmountOf("udndr").Int64(),
	}
	if job, err := f.keeper.Job.Get(ctx, jobId); err == nil {
		s.state = job.State
	}
	s.pending = g8Pending(t, f, ctx, jobId)
	return s
}

// g16Stranger is a third party with an explicit balance of 0: the message is sent by somebody who is
// neither the client nor a miner, and a refund paid to the sender would show on it.
func g16Stranger(t *testing.T, f *fixture) (string, sdk.AccAddress) {
	t.Helper()
	addr := fkAccount(t, f, "g16-stranger", 0)
	return addr, g8Acc(t, f, addr)
}

// (1) Dormant at 0: refused at every height, the expiry's appointment included, and nothing moves.
func TestG16_DormantAtZeroRefusesAndMovesNothing(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16z")
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	due := g8Due(t, f, ctx, "g16z")
	before := g16Take(t, f, ctx, "g16z", clientAcc, senderAcc)
	for _, h := range []int64{g16Open + g16Early, due - 1, due} {
		c, _, err := g16DeclareInBlock(t, f, srv, ctx, h, sender, "g16z")
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, g16Dormant)
		require.Empty(t, g16Refunds(c))
		require.Equal(t, before, g16Take(t, f, ctx, "g16z", clientAcc, senderAcc), "a refused declaration moves nothing")
	}
}

// (2) Before the threshold: refused, nothing moves. At the threshold the message moves nothing and books the
// judgement of its block; the end of the block returns the whole fee to the client, empties the module of it,
// marks the job and names the event "early"; the sender is untouched.
func TestG16_RefusedBeforeTheThresholdRefundsExactlyAtIt(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16t")
	g16Arm(t, f, ctx, g16Early)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	before := g16Take(t, f, ctx, "g16t", clientAcc, senderAcc)
	require.Equal(t, "open", before.state)
	require.Equal(t, int64(500), before.module, "premise: the module holds the fee")

	for _, h := range []int64{g16Open, g16Open + 1, g16Open + g16Early - 1} {
		c, _, err := g16DeclareInBlock(t, f, srv, ctx, h, sender, "g16t")
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, g16TooYoung, "height %d", h)
		require.Empty(t, g16Refunds(c))
		require.Equal(t, before, g16Take(t, f, ctx, "g16t", clientAcc, senderAcc), "nothing moves at height %d", h)
	}

	c := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())
	resp, err := srv.DeclareUnserved(c, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16t"})
	require.NoError(t, err)
	require.Equal(t, int64(g16Open+g16Early), resp.JudgedAtHeight, "judged by the end of its own block")
	require.Empty(t, g16Refunds(c))
	require.Equal(t, before, g16Take(t, f, ctx, "g16t", clientAcc, senderAcc), "the message itself moves nothing")
	booked, err := f.keeper.PendingDeclaration.Has(ctx, "g16t")
	require.NoError(t, err)
	require.True(t, booked, "the declaration waits for the end of the block")
	require.NoError(t, f.keeper.EndBlock(c))
	booked, err = f.keeper.PendingDeclaration.Has(ctx, "g16t")
	require.NoError(t, err)
	require.False(t, booked, "the judgement consumes the booking")
	require.Equal(t, uint64(500), g16EarlyRefunded(t, c, "g16t"))
	after := g16Take(t, f, ctx, "g16t", clientAcc, senderAcc)
	require.Equal(t, before.client+500, after.client, "the client gets the whole fee back")
	require.Equal(t, before.module-500, after.module, "the module no longer holds it")
	require.Equal(t, before.sender, after.sender, "the sender is paid nothing")
	require.Equal(t, "open+expired+refunded", after.state, "the marker every payment path refuses on")
	require.Equal(t, before.pending, after.pending, "the message books and removes no appointment")
	events := g16Refunds(c)
	require.Len(t, events, 1)
	require.Equal(t, map[string]string{"job_id": "g16t", "client": client, "refunded": "500", "source": "early"}, events[0])
}

// (3) A commit of a member is service: refused, whatever settlement could pay on it. In optimistic mode the
// commit of seat 2 is one no settlement pays, which the expiry pass refunds (g8_expiry_test.go); the early
// declaration leaves that judgement to the expiry, which still refunds it at its appointment.
func TestG16_AMemberCommitRefuses(t *testing.T) {
	t.Run("redundant, one member of three", func(t *testing.T) {
		f, ctx, srv, client, _, members, commit := s6Job(t, false, "g16m")
		g16Arm(t, f, ctx, g16Early)
		sender, senderAcc := g16Stranger(t, f)
		clientAcc := g8Acc(t, f, client)
		_, err := srv.CreateCommit(ctx.WithBlockHeight(11), commit(members[2], "1,2,3"))
		require.NoError(t, err)
		before := g16Take(t, f, ctx, "g16m", clientAcc, senderAcc)
		_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16m")
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, g16Served)
		require.Equal(t, before, g16Take(t, f, ctx, "g16m", clientAcc, senderAcc))
	})
	t.Run("optimistic, seat 2", func(t *testing.T) {
		f, ctx, srv, client, ops := g8Fixture(t)
		clientAcc := g8Acc(t, f, client)
		_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16o", Fee: 500, ModelId: omText})
		require.NoError(t, err)
		clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500
		g8Optimistic(t, f, ctx)
		g16Arm(t, f, ctx, g16Early)
		sender, senderAcc := g16Stranger(t, f)
		members := g8Committee(t, f, ctx, "g16o", ops)
		_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[members[1]], "g16o__"+members[1], omText, testModelSha(omText), testConfigHash(omText)))
		require.NoError(t, err)
		before := g16Take(t, f, ctx, "g16o", clientAcc, senderAcc)
		_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16o")
		require.ErrorContains(t, err, g16Served)
		require.Equal(t, before, g16Take(t, f, ctx, "g16o", clientAcc, senderAcc))
		g8Expire(t, f, ctx, g8Due(t, f, ctx, "g16o"))
		job, err := f.keeper.Job.Get(ctx, "g16o")
		require.NoError(t, err)
		require.Equal(t, "open+expired+refunded", job.State, "the expiry still decides the case at its appointment")
		require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
	})
}

// (4) A commit from a registered miner the draw never assigned is not service, the rule of the expiry pass
// (job_expiry_test.go::TestExpiryACommitOUTSIDETheCommitteeDoesNotCountAsServed): the declaration refunds.
func TestG16_ACommitFromOutsideTheCommitteeIsNotService(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	qs := keeper.NewQueryServerImpl(f.keeper)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(g16Open)
	client, err := f.addressCodec.BytesToString([]byte("clientAddr__________________"))
	require.NoError(t, err)
	ops := map[string]string{}
	for i := 0; i < 4; i++ {
		op, oErr := f.addressCodec.BytesToString([]byte(fmt.Sprintf("minerOperator%02d_____________", i)))
		require.NoError(t, oErr)
		id := deriveIDFor(t, f, op)
		_, cErr := srv.CreateMiner(ctx.WithBlockHeight(1), &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, MinerId: id, Operator: op, Stake: 1000})
		require.NoError(t, cErr)
		ops[id] = op
	}
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16i", Fee: 30})
	require.NoError(t, err)
	g16Arm(t, f, ctx, g16Early)
	resp, err := qs.AssignedCommittee(ctx, &types.QueryAssignedCommitteeRequest{JobId: "g16i"})
	require.NoError(t, err)
	inside := map[string]bool{}
	for _, m := range resp.Members {
		inside[m] = true
	}
	intruder := ""
	for id := range ops {
		if !inside[id] {
			intruder = id
		}
	}
	require.NotEmpty(t, intruder, "with 4 miners and a committee of 3, one is outside the draw")
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), &types.MsgCreateCommit{Creator: ops[intruder], JobId: "g16i__" + intruder, ResultCommit: fixtureResultFor("g16i__"+intruder, "9,9,9"), AnswerHash: fixtureAnswerHash("g16i__" + intruder)})
	require.NoError(t, err, "the commit is anchored by the shipped message")

	sender, _ := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	_, refunded, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16i")
	require.NoError(t, err, "a commit from outside the committee must not shield the escrow")
	require.Equal(t, uint64(30), refunded)
	require.Equal(t, clientBefore+30, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
}

// (5) A second declaration is refused, in the block of the first (one is already waiting for its judgement)
// and after it (the job is no longer open), and the fee goes back once.
func TestG16_ASecondDeclarationIsRefusedAndRefundsOnce(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16d")
	g16Arm(t, f, ctx, g16Early)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	before := g16Take(t, f, ctx, "g16d", clientAcc, senderAcc)
	blk := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())
	_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16d"})
	require.NoError(t, err)
	for _, who := range []string{sender, client} {
		_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: who, JobId: "g16d"})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, g16Pending, "a declaration already waits in this block")
	}
	require.NoError(t, f.keeper.EndBlock(blk))
	require.Len(t, g16Refunds(blk), 1, "one judgement, one refund")
	once := g16Take(t, f, ctx, "g16d", clientAcc, senderAcc)
	for _, h := range []int64{g16Open + g16Early, g16Open + g16Early + 1} {
		for _, who := range []string{sender, client} {
			c, _, err := g16DeclareInBlock(t, f, srv, ctx, h, who, "g16d")
			require.ErrorContains(t, err, g16NotOpen)
			require.Empty(t, g16Refunds(c))
		}
	}
	require.Equal(t, once, g16Take(t, f, ctx, "g16d", clientAcc, senderAcc))
	require.Equal(t, before.client+500, once.client, "one fee back, not two")
	require.Equal(t, before.module-500, once.module)
}

// (6) The expiry's appointment, booked at the opening, finds the job refunded: it is spent, refunds nothing,
// emits nothing and books nothing again.
func TestG16_TheLateAppointmentIsConsumedWithoutARefund(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16l")
	g16Arm(t, f, ctx, g16Early)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	due := g8Due(t, f, ctx, "g16l")
	require.Greater(t, due, int64(g16Open+g16Early), "premise: the declaration comes before the expiry")
	_, _, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16l")
	require.NoError(t, err)
	declared := g16Take(t, f, ctx, "g16l", clientAcc, senderAcc)
	require.Equal(t, []int64{due}, declared.pending, "premise: the appointment is still booked")

	for i := int64(0); i <= s6Late; i++ {
		c := ctx.WithBlockHeight(due + i*1000).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlock(c))
		require.Empty(t, g16Refunds(c), "no second refund at height %d", due+i*1000)
	}
	after := g16Take(t, f, ctx, "g16l", clientAcc, senderAcc)
	require.Empty(t, after.pending, "the appointment is spent and never booked again")
	declared.pending = nil
	require.Equal(t, declared, after, "the expiry moves nothing on a job the declaration refunded")
}

// (7) After the declaration no path pays on the job (job_expiry_test.go::TestExpiryNoPathPaysAfterARefund),
// and (8) a late commit of every member, accepted, pays nothing either.
func TestG16_NothingPaysAfterTheDeclarationNotEvenALateCommit(t *testing.T) {
	f, ctx, srv, client, ops, members, commit := s6Job(t, false, "g16p")
	g16Arm(t, f, ctx, g16Early)
	sender, _ := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, _, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16p")
	require.NoError(t, err)

	late := ctx.WithBlockHeight(g16Open + g16Early + 1)
	s6NothingPaysOn(t, srv, late, client, "g16p", s6Returned)
	for _, mid := range members {
		_, err := srv.CreateCommit(late, commit(mid, "1,2,3"))
		require.NoError(t, err, "premise: a late answer is still taken")
	}
	s6NothingPaysOn(t, srv, late, client, "g16p", s6Returned)
	s6Visits(t, f, ctx, g8Due(t, f, ctx, "g16p"))
	g8Refunded(t, f, late, "g16p", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// (9) The refusals that read the job, its age and its committee, each with nothing moved.
func TestG16_Refusals(t *testing.T) {
	cases := map[string]struct {
		fee   uint64
		job   string // the job declared, "g16r" unless named
		setup func(t *testing.T, f *fixture, ctx sdk.Context)
		code  error
		want  string
	}{
		"job absent": {fee: 500, job: "ghost", code: sdkerrors.ErrKeyNotFound, want: g16Absent},
		"fee 0":      {fee: 0, code: sdkerrors.ErrInvalidRequest, want: g16NoFee},
		"answer anchor unknown": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16NoAge, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.JobAnswerAnchor.Remove(ctx, "g16r"))
		}},
		"answer anchor unreadable": {fee: 500, code: sdkerrors.ErrLogic, want: g16AgeRead, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.WriteRawAnswerAnchorForTest(ctx, "g16r", []byte{0xff}))
		}},
		// One block short of the window: the committee could answer from g16Open+1 on, so it had 999 blocks.
		"answer anchor one block later": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16TooYoung, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, "g16r", uint64(g16Open)))
		}},
		// An anchor at or above the current height (no path writes one above) must not wrap the age around.
		"answer anchor at the current height": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16TooYoung, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, "g16r", uint64(g16Open+g16Early)))
		}},
		"answer anchor above the current height": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16TooYoung, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, "g16r", uint64(g16Open+g16Early+1)))
		}},
		"answer anchor at the top of uint64": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16TooYoung, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, "g16r", ^uint64(0)))
		}},
		// No path empties a landed seed; the state is built by hand to reach the refusal of an underivable draw.
		"committee not derivable": {fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16NoDraw, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.WorkCommittee.Remove(ctx, "g16r"))
			require.NoError(t, f.keeper.Beacon.Set(ctx, "g16r", types.Beacon{JobId: "g16r"}))
		}},
		"commit store unreadable": {fee: 500, code: sdkerrors.ErrLogic, want: g16Unread, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.WriteRawCommitForTest(ctx, "g16r__zz", []byte{0xff, 0xff, 0xff}))
		}},
		"params unreadable": {fee: 500, code: sdkerrors.ErrLogic, want: g16NoParams, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			gvWithoutParams(t, f)
		}},
	}
	for _, state := range []string{"open+settled", "open+paid", "open+finalized", "open+verified", "open+expired+refunded", "open+paid+optimistic+disputed"} {
		state := state
		cases["state "+state] = struct {
			fee   uint64
			job   string
			setup func(t *testing.T, f *fixture, ctx sdk.Context)
			code  error
			want  string
		}{fee: 500, code: sdkerrors.ErrInvalidRequest, want: g16NotOpen, setup: func(t *testing.T, f *fixture, ctx sdk.Context) {
			job, err := f.keeper.Job.Get(ctx, "g16r")
			require.NoError(t, err)
			job.State = state
			require.NoError(t, f.keeper.Job.Set(ctx, "g16r", job))
		}}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, ctx, srv, client, _ := g8Fixture(t)
			g8Armed(t, f, ctx, false)
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16r", Fee: tc.fee})
			require.NoError(t, err)
			g16Arm(t, f, ctx, g16Early)
			sender, senderAcc := g16Stranger(t, f)
			clientAcc := g8Acc(t, f, client)
			if tc.setup != nil {
				tc.setup(t, f, ctx)
			}
			id := "g16r"
			if tc.job != "" {
				id = tc.job
			}
			before := g16Take(t, f, ctx, "g16r", clientAcc, senderAcc)
			c, _, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, id)
			require.ErrorIs(t, err, tc.code)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, g16Refunds(c))
			require.Equal(t, before, g16Take(t, f, ctx, "g16r", clientAcc, senderAcc))
		})
	}
	t.Run("invalid sender", func(t *testing.T) {
		f, ctx, srv, _, _, _, _ := s6Job(t, false, "g16s")
		g16Arm(t, f, ctx, g16Early)
		_, _, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, "not-an-address", "g16s")
		require.ErrorIs(t, err, sdkerrors.ErrInvalidAddress)
	})
}

// (10) With a deferred reveal the committee has no answer anchor until the reveal lands: the declaration is
// refused until then. The reveal at R records R as the anchor, R+1 being the first block a member can commit
// in, and the declaration is admitted `job_early_expiry_blocks` blocks after R+1.
func TestG16_ADeferredRevealNotYetLandedRefuses(t *testing.T) {
	f, ctx, srv, client, _ := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.CommitteeRevealDelay = 5
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16v", Fee: 500})
	require.NoError(t, err)
	g16Arm(t, f, ctx, 10)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	before := g16Take(t, f, ctx, "g16v", clientAcc, senderAcc)
	_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+10, sender, "g16v")
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, g16NoAge)
	require.Equal(t, before, g16Take(t, f, ctx, "g16v", clientAcc, senderAcc))

	require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(g16Open+5)), "the reveal lands")
	anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g16v")
	require.NoError(t, err)
	require.Equal(t, uint64(g16Open+5), anchor, "the reveal block admits no commit")
	_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+5+10, sender, "g16v")
	require.ErrorContains(t, err, g16TooYoung, "one block short of the window")
	_, refunded, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+5+1+10, sender, "g16v")
	require.NoError(t, err)
	require.Equal(t, uint64(500), refunded)
}

// (11) A transfer the bank refuses at the end of the block refunds nothing and writes nothing: the job stays
// open with its appointment, the booking is spent, and the declaration can be sent again once the bank pays.
func TestG16_ARefusedTransferAtTheEndOfTheBlockRefundsNothing(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16b")
	g16Arm(t, f, ctx, g16Early)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	held := f.bank.mod[types.ModuleName]
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(499)))
	before := g16Take(t, f, ctx, "g16b", clientAcc, senderAcc)
	c, refunded, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16b")
	require.NoError(t, err, "the message is accepted; the bank refuses at the end of the block")
	require.Zero(t, refunded)
	require.Empty(t, g16Refunds(c))
	require.Equal(t, before, g16Take(t, f, ctx, "g16b", clientAcc, senderAcc), "nothing written, nothing moved")
	booked, err := f.keeper.PendingDeclaration.Has(ctx, "g16b")
	require.NoError(t, err)
	require.False(t, booked, "a refused judgement is not retried on its own")

	f.bank.mod[types.ModuleName] = held
	_, refunded, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early+1, sender, "g16b")
	require.NoError(t, err, "the declaration is sent again once the bank pays")
	require.Equal(t, uint64(500), refunded)
}

// (12) The expiry pass names its source too, and the event keeps its three attributes.
func TestG16_TheExpiryPassNamesItsSource(t *testing.T) {
	f, ctx, _, client, _, _, _ := s6Job(t, false, "g16e")
	c := ctx.WithBlockHeight(g8Due(t, f, ctx, "g16e")).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(c))
	events := g16Refunds(c)
	require.Len(t, events, 1)
	require.Equal(t, map[string]string{"job_id": "g16e", "client": client, "refunded": "500", "source": "expiry"}, events[0])
}

// (13) The shared refund refuses a job with no fee or whose escrow is no longer held, whoever calls it, and
// moves nothing: a third caller cannot pay twice.
func TestG16_TheSharedRefundRefusesWhatIsNotHeld(t *testing.T) {
	f, ctx, _, client, _, _, _ := s6Job(t, false, "g16h")
	clientAcc := g8Acc(t, f, client)
	for _, job := range []types.Job{
		{JobId: "g16h", Client: client, Fee: 500, State: "open+expired+refunded"},
		{JobId: "g16h", Client: client, Fee: 500, State: "open+paid"},
		{JobId: "g16h", Client: client, Fee: 0, State: "open"},
	} {
		job := job
		clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
		moduleBefore := f.bank.mod[types.ModuleName].AmountOf("udndr").Int64()
		c := ctx.WithEventManager(sdk.NewEventManager())
		refunded, err := f.keeper.RefundUnservedJobForTest(c, "g16h", &job, "early")
		require.Error(t, err, "state %q fee %d", job.State, job.Fee)
		require.Zero(t, refunded)
		require.Empty(t, g16Refunds(c))
		require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
		require.Equal(t, moduleBefore, f.bank.mod[types.ModuleName].AmountOf("udndr").Int64())
		stored, gErr := f.keeper.Job.Get(ctx, "g16h")
		require.NoError(t, gErr)
		require.Equal(t, "open", stored.State, "the stored job is untouched")
	}
}

// (14) Conservation on a mixed scenario: three jobs opened, one refunded by the declaration, one paid by
// the shipped settlement, one refunded by the expiry. The escrows equal what went back to the client plus
// what was paid, burned and kept as the module's own debts; the client gets back exactly the two refunded
// fees; no coin is created; the module covers its liabilities before and after.
func TestG16_ConservationOnAMixedScenario(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	clientAcc := g8Acc(t, f, client)
	f.bank.setBalance(clientAcc, sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1_000_000))))
	for _, op := range ops {
		f.bank.setBalance(g8Acc(t, f, op), sdk.NewCoins())
	}
	sender, _ := g16Stranger(t, f)
	// The bonds of the fixture's miners were written to the store without coins; the module is given them so
	// that its liabilities are covered from the start (accounting_invariant_test.go::jobsSurplus).
	var bonds int64
	require.NoError(t, f.keeper.Miner.Walk(ctx, nil, func(_ string, m types.Miner) (bool, error) {
		bonds += int64(m.Stake)
		return false, nil
	}))
	f.bank.mod[types.ModuleName] = f.bank.mod[types.ModuleName].Add(sdk.NewCoin("udndr", sdkmath.NewInt(bonds)))
	total := func() int64 {
		n := f.bank.burned.AmountOf("udndr").Int64()
		for _, c := range f.bank.bal {
			n += c.AmountOf("udndr").Int64()
		}
		for _, c := range f.bank.mod {
			n += c.AmountOf("udndr").Int64()
		}
		return n
	}
	surplus := func() sdkmath.Int {
		s, err := jobsSurplus(ctx, f.keeper, f.bank.mod[types.ModuleName].AmountOf("udndr"))
		require.NoError(t, err, "the jobs module covers its liabilities")
		return s
	}
	start, surplusStart := total(), surplus()
	moduleStart := f.bank.mod[types.ModuleName].AmountOf("udndr").Int64()
	burnedStart := f.bank.burned.AmountOf("udndr").Int64()

	fees := map[string]int64{"g16cA": 500, "g16cB": 700, "g16cC": 900}
	for id, fee := range fees {
		_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: id, Fee: uint64(fee)})
		require.NoError(t, err)
	}
	g16Arm(t, f, ctx, g16Early)
	clientOpened := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	require.Equal(t, int64(1_000_000-2100), clientOpened)

	// B is served by its whole committee and settled by the shipped settlement, the optimistic one (the
	// redundant one settles nothing since G154), its miner part paid at once (hold_bps 0) so that the
	// settlement pays somebody before any audit.
	for _, mid := range g8Committee(t, f, ctx, "g16cB", ops) {
		_, err := srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[mid], "g16cB__"+mid, "", "", ""))
		require.NoError(t, err)
	}
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.VerificationMode, p.HoldBps = 1, 0
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(12), &types.MsgSettleSemantic{Creator: client, JobId: "g16cB"})
	require.NoError(t, err)
	jobB, err := f.keeper.Job.Get(ctx, "g16cB")
	require.NoError(t, err)
	require.Contains(t, jobB.State, "+paid+optimistic", "premise: B is settled by the optimistic settlement")
	// The settlement may hand the client back the remainder of its split; that is B's, not a refund.
	clientSettled := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	remainder := clientSettled - clientOpened
	require.GreaterOrEqual(t, remainder, int64(0))
	// A is declared unserved; B is refused (paid); C is left to its expiry.
	_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16cA")
	require.NoError(t, err)
	_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g16cB")
	require.ErrorContains(t, err, g16NotOpen)
	s6Visits(t, f, ctx, g8Due(t, f, ctx, "g16cC"))
	for id, want := range map[string]string{"g16cA": "open+expired+refunded", "g16cC": "open+expired+refunded"} {
		job, err := f.keeper.Job.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, job.State, id)
	}
	jobB, err = f.keeper.Job.Get(ctx, "g16cB")
	require.NoError(t, err)
	require.Contains(t, jobB.State, "paid")
	for id := range fees {
		require.Empty(t, g8Pending(t, f, ctx, id), "%s keeps no appointment", id)
	}

	refunded := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() - clientSettled
	require.Equal(t, fees["g16cA"]+fees["g16cC"], refunded, "the client gets back exactly the two unserved fees")
	burned := f.bank.burned.AmountOf("udndr").Int64() - burnedStart
	kept := f.bank.mod[types.ModuleName].AmountOf("udndr").Int64() - moduleStart
	paid := int64(0)
	for _, op := range ops {
		paid += f.bank.balOf(g8Acc(t, f, op)).AmountOf("udndr").Int64()
	}
	for name, c := range f.bank.mod {
		if name != types.ModuleName {
			paid += c.AmountOf("udndr").Int64()
		}
	}
	t.Logf("escrowed %d = refunded %d + settlement remainder to the client %d + paid %d + burned %d + kept by the module %d",
		fees["g16cA"]+fees["g16cB"]+fees["g16cC"], refunded, remainder, paid, burned, kept)
	require.Positive(t, paid, "premise: the settlement paid somebody")
	require.Equal(t, fees["g16cA"]+fees["g16cB"]+fees["g16cC"], refunded+remainder+paid+burned+kept)
	require.Equal(t, start, total(), "no coin created or lost")
	require.True(t, surplusStart.Equal(surplus()), "what the module keeps is exactly its new liabilities")
}

// (15) The bound Params.Validate puts on job_early_expiry_blocks stops below the expiry the keeper applies
// (policy_params.go::effectiveJobExpiry), at 0 (the compiled default) and at posted values.
func TestG16_TheEarlyBoundStopsBelowTheKeepersExpiry(t *testing.T) {
	for _, expiry := range []uint64{0, 100, 500, 10_000_000} {
		p := keeper.RedundantTestParams()
		p.JobExpiryBlocks = expiry
		eff := uint64(keeper.EffectiveJobExpiryForTest(p))
		p.JobEarlyExpiryBlocks = eff - 1
		keeper.RequireValidButForTheMode(t, p, "job_expiry_blocks=%d: one block below the expiry is valid", expiry)
		p.JobEarlyExpiryBlocks = eff
		require.ErrorContains(t, keeper.ValidateButForTheMode(p), "job_early_expiry_blocks", "job_expiry_blocks=%d: the expiry itself is refused", expiry)
	}
}

// (16) The parameter rides the genesis: export, the JSON a genesis file carries, import into a fresh keeper.
func TestG16_TheParameterSurvivesTheGenesisRoundTrip(t *testing.T) {
	f := initFixture(t)
	p := keeper.RedundantTestParams()
	p.JobEarlyExpiryBlocks = 1234
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	exported, err := f.keeper.ExportGenesis(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(10))
	require.NoError(t, err)
	cdc := moduletestutil.MakeTestEncodingConfig(module.AppModule{}).Codec
	bz, err := cdc.MarshalJSON(exported)
	require.NoError(t, err)
	require.Contains(t, string(bz), `"job_early_expiry_blocks":"1234"`, "the genesis file names the field")
	var imported types.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(bz, &imported))
	keeper.RequireValidButForTheMode(t, imported)
	g := initFixture(t)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(5000), imported))
	got, err := g.keeper.Params.Get(g.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1234), got.JobEarlyExpiryBlocks)
}

// (17) Gas of the declaration, by the store's own gas meter (the mock bank charges none; the real bank adds
// its transfer). Measured on an unserved job; with non-member commits under the job's prefix, which the walk
// visits one by one (a third party can add at most one per registered miner, and the sender pays); and with
// commits under the prefixes of other jobs, which the walk must not visit at all.
func TestG16_DeclarationGas(t *testing.T) {
	measure := func(t *testing.T, own, others int) uint64 {
		f, ctx, srv, _, _, _, _ := s6Job(t, false, "g16g")
		g16Arm(t, f, ctx, g16Early)
		sender, _ := g16Stranger(t, f)
		for i := 0; i < own; i++ {
			key := fmt.Sprintf("g16g__zz%04d", i)
			require.NoError(t, f.keeper.Commit.Set(ctx, key, types.Commit{JobId: key, ResultCommit: "1,2,3"}))
		}
		for i := 0; i < others; i++ {
			for _, job := range []string{"g16f", "g16h"} { // sorted before and after the job's prefix
				key := fmt.Sprintf("%s__zz%04d", job, i)
				require.NoError(t, f.keeper.Commit.Set(ctx, key, types.Commit{JobId: key, ResultCommit: "1,2,3"}))
			}
		}
		c := ctx.WithBlockHeight(g16Open + g16Early).WithGasMeter(storetypes.NewInfiniteGasMeter())
		_, err := srv.DeclareUnserved(c, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16g"})
		require.NoError(t, err)
		return c.GasMeter().GasConsumed()
	}
	base, wide, beside := measure(t, 0, 0), measure(t, 100, 0), measure(t, 0, 100)
	t.Logf("declaration gas: %d with no foreign commit, %d with 100 under the job (%d per commit visited), %d with 200 under other jobs",
		base, wide, (wide-base)/100, beside)
	require.Less(t, base, uint64(100_000), "the declaration stays an ordinary transaction")
	require.Greater(t, wide, base, "the walk visits the foreign commits under the job")
	require.Less(t, wide-base, uint64(100*2_000), "a visited commit costs a key read, not more")
	require.Less(t, beside, base+1_000, "the commits of other jobs are outside the walk")
}
