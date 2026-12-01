package keeper_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

// G16, after the review: the declaration's answer window, its judgement at the end of the block, and the
// atomic refund of the end-of-block passes.
//
// - The age is counted from the first block in which a member of the work committee can commit, not from
//   the opening: a reveal that lands late, or is deferred, used to leave the committee no block at all.
// - The declaration is judged by the EndBlocker of the block it is sent in, after every transaction of that
//   block: an answer ordered after the declaration in the same block is service, and is paid.
// - A refund the end of the block makes (the expiry pass, the declaration's judgement) moves nothing unless
//   the marker that ends the escrow is written with it.

// g16DeclareInBlock sends the shipped declaration in block h and, once it is accepted, runs the shipped
// EndBlocker of that block on the same event manager. It returns that context and what the block refunded
// to the client on the declaration (the "early" refunds of its events).
func g16DeclareInBlock(t *testing.T, f *fixture, srv types.MsgServer, ctx sdk.Context, h int64, sender, jobId string) (sdk.Context, uint64, error) {
	t.Helper()
	c := ctx.WithBlockHeight(h).WithEventManager(sdk.NewEventManager())
	resp, err := srv.DeclareUnserved(c, &types.MsgDeclareUnserved{Creator: sender, JobId: jobId})
	if err != nil {
		return c, 0, err
	}
	require.Equal(t, h, resp.JudgedAtHeight, "the declaration is judged by the end of its own block")
	require.NoError(t, f.keeper.EndBlock(c))
	return c, g16EarlyRefunded(t, c, jobId), nil
}

// g16EarlyRefunded sums the "early" refunds of job `jobId` among the events of a context.
func g16EarlyRefunded(t *testing.T, c sdk.Context, jobId string) uint64 {
	t.Helper()
	total := uint64(0)
	for _, e := range g16Refunds(c) {
		if e["job_id"] != jobId || e["source"] != "early" {
			continue
		}
		v, err := strconv.ParseUint(e["refunded"], 10, 64)
		require.NoError(t, err)
		total += v
	}
	return total
}

// g16RevealDue is the height of the pending reveal of job `jobId`, -1 when none is booked.
func g16RevealDue(t *testing.T, f *fixture, ctx sdk.Context, jobId string) int64 {
	t.Helper()
	due := int64(-1)
	require.NoError(t, f.keeper.PendingReveal.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		if key.K2() == jobId {
			due = key.K1()
			return true, nil
		}
		return false, nil
	}))
	return due
}

// (R1) A reveal that lands late, or is deferred, leaves the committee its whole answer window. No answer is
// taken in the block whose EndBlocker reveals the committee (its transactions run first), so the first block
// in which a member can commit is the next one, and the declaration is refused until `job_early_expiry_blocks`
// blocks after it. Before the fix the age ran from the opening: with the reveal at the opening + 1500 and a
// window of 10, the declaration was admitted in the first block a member could answer in.
func TestG16_ALateRevealLeavesTheCommitteeItsWholeAnswerWindow(t *testing.T) {
	const window = 10
	for name, deferred := range map[string]bool{"reveal processed late": false, "reveal deferred twice for want of a decentralized seed": true} {
		t.Run(name, func(t *testing.T) {
			f, ctx, srv, client, ops := g8Fixture(t)
			g8Armed(t, f, ctx, false)
			p, err := f.keeper.Params.Get(ctx)
			require.NoError(t, err)
			p.CommitteeRevealDelay = 5
			p.CommitteeSeedSource = 0
			if deferred {
				p.CommitteeSeedSource = 1
			}
			require.NoError(t, f.keeper.Params.Set(ctx, p))
			_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16w", Fee: 500})
			require.NoError(t, err)
			g16Arm(t, f, ctx, window)
			sender, _ := g16Stranger(t, f)

			reveal := int64(g16Open + 1500)
			if deferred {
				for i := 0; i < 2; i++ {
					due := g16RevealDue(t, f, ctx, "g16w")
					require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(due)))
					b, bErr := f.keeper.Beacon.Get(ctx, "g16w")
					require.NoError(t, bErr)
					require.Empty(t, b.Seed, "premise: no decentralized seed, the reveal is deferred")
				}
				reveal = g16RevealDue(t, f, ctx, "g16w")
				require.Greater(t, reveal, int64(g16Open+5), "premise: the reveal was pushed back")
				p, err = f.keeper.Params.Get(ctx)
				require.NoError(t, err)
				p.CommitteeSeedSource = 0 // the fallback seed lets the next attempt land
				require.NoError(t, f.keeper.Params.Set(ctx, p))
			}
			for mid, op := range ops {
				_, cErr := srv.CreateCommit(ctx.WithBlockHeight(reveal), g8Vec(op, "g16w__"+mid, "", "", ""))
				require.Error(t, cErr, "premise: no answer is taken in the reveal block")
			}
			_, _, err = g16DeclareInBlock(t, f, srv, ctx, reveal, sender, "g16w")
			require.Error(t, err, "premise: no declaration before the committee is known")
			require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(reveal)), "the reveal lands")
			b, err := f.keeper.Beacon.Get(ctx, "g16w")
			require.NoError(t, err)
			require.NotEmpty(t, b.Seed, "premise: the committee is known")

			answerFrom := reveal + 1
			members := g8Committee(t, f, ctx, "g16w", ops)
			cc, _ := ctx.WithBlockHeight(answerFrom).CacheContext()
			_, err = srv.CreateCommit(cc, g8Vec(ops[members[0]], "g16w__"+members[0], "", "", ""))
			require.NoError(t, err, "premise: a member can answer from the block after the reveal")

			for h := answerFrom; h < answerFrom+window; h++ {
				c, refunded, dErr := g16DeclareInBlock(t, f, srv, ctx, h, sender, "g16w")
				require.ErrorContains(t, dErr, g16TooYoung, "height %d: the committee has had %d of its %d blocks", h, h-answerFrom, window)
				require.Zero(t, refunded)
				require.Empty(t, g16Refunds(c))
			}
			_, refunded, err := g16DeclareInBlock(t, f, srv, ctx, answerFrom+window, sender, "g16w")
			require.NoError(t, err, "admitted once the committee has had its whole window")
			require.Equal(t, uint64(500), refunded)
		})
	}
}

// (R2) An answer ordered after the declaration in the same block is service. The declaration is judged at
// the end of its block, after every transaction in it, as the expiry pass always was. Before the fix the
// message refunded at once: a proposer that put the declaration first (validators take transactions at a
// zero gas price) took the fee away from the primary that answered in the same block.
func TestG16_AnAnswerAfterTheDeclarationInTheSameBlockIsService(t *testing.T) {
	t.Run("optimistic: the primary answers and settles", func(t *testing.T) {
		for _, answers := range []bool{true, false} {
			f, ctx, srv, client, ops := g8Fixture(t)
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16f", Fee: 500, ModelId: omText})
			require.NoError(t, err)
			g8Optimistic(t, f, ctx)
			g16Arm(t, f, ctx, g16Early)
			sender, _ := g16Stranger(t, f)
			clientAcc := g8Acc(t, f, client)
			clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
			prim := g8Committee(t, f, ctx, "g16f", ops)[0]
			blk := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())

			_, err = srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16f"})
			require.NoError(t, err, "nobody has answered when the declaration is sent")
			if answers {
				_, err = srv.CreateCommit(blk, g8Vec(ops[prim], "g16f__"+prim, omText, testModelSha(omText), testConfigHash(omText)))
				require.NoError(t, err)
				_, err = srv.SettleSemantic(blk, &types.MsgSettleSemantic{Creator: ops[prim], JobId: "g16f"})
				require.NoError(t, err, "the primary that answered in the block settles in it")
			}
			require.NoError(t, f.keeper.EndBlock(blk))
			job, err := f.keeper.Job.Get(ctx, "g16f")
			require.NoError(t, err)
			if !answers {
				require.Equal(t, uint64(500), g16EarlyRefunded(t, blk, "g16f"), "twin: unanswered, the block refunds the fee")
				require.Equal(t, clientBefore+500, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
				continue
			}
			require.Empty(t, g16Refunds(blk), "no refund of a job served in the declaration's block")
			require.Contains(t, job.State, "+paid+optimistic")
			held, err := f.keeper.HeldFee.Get(ctx, "g16f")
			require.NoError(t, err)
			require.Positive(t, held, "the primary's pay is held for it, not returned to the client")
			require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "the client is not refunded")
		}
	})
	t.Run("redundant: a member answers", func(t *testing.T) {
		f, ctx, srv, client, _, members, commit := s6Job(t, false, "g16q")
		g16Arm(t, f, ctx, g16Early)
		sender, senderAcc := g16Stranger(t, f)
		clientAcc := g8Acc(t, f, client)
		before := g16Take(t, f, ctx, "g16q", clientAcc, senderAcc)
		blk := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())
		_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16q"})
		require.NoError(t, err)
		_, err = srv.CreateCommit(blk, commit(members[1], "1,2,3"))
		require.NoError(t, err)
		require.NoError(t, f.keeper.EndBlock(blk))
		require.Empty(t, g16Refunds(blk))
		require.Equal(t, before, g16Take(t, f, ctx, "g16q", clientAcc, senderAcc), "the served job keeps its escrow and its appointment")
		_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early+1, sender, "g16q")
		require.ErrorContains(t, err, g16Served, "a later declaration meets the answer")
	})
}

// (R3) The declaration and the expiry appointment in the same block refund once: one event, the fee once,
// no appointment left.
func TestG16_TheDeclarationAndTheExpiryInTheSameBlockRefundOnce(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16c")
	due := g8Due(t, f, ctx, "g16c")
	g16Arm(t, f, ctx, uint64(due-g16Open-1))
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	before := g16Take(t, f, ctx, "g16c", clientAcc, senderAcc)
	blk := ctx.WithBlockHeight(due).WithEventManager(sdk.NewEventManager())
	_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16c"})
	require.NoError(t, err)
	require.NoError(t, f.keeper.EndBlock(blk))
	require.Len(t, g16Refunds(blk), 1, "one refund in the block, whichever exit makes it")
	after := g16Take(t, f, ctx, "g16c", clientAcc, senderAcc)
	require.Equal(t, before.client+500, after.client)
	require.Equal(t, before.module-500, after.module)
	require.Equal(t, before.sender, after.sender)
	require.Empty(t, after.pending, "the appointment is spent")
	require.Equal(t, "open+expired+refunded", after.state)
}

// (R4) A bank refusal in the expiry pass renews the appointment: the escrow stays held and owed, the pass
// comes back jobExpiryRetryBlocks later and refunds once. Nothing proved the renewal before (mutation
// "expiry: bank refusal not rescheduled" survived).
func TestG16_ABankRefusalInTheExpiryPassRenewsTheAppointment(t *testing.T) {
	f, ctx, _, client, _, _, _ := s6Job(t, false, "g16k")
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	due := g8Due(t, f, ctx, "g16k")
	held := f.bank.mod[types.ModuleName]
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(499)))
	c := ctx.WithBlockHeight(due).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(c))
	require.Empty(t, g16Refunds(c))
	job, err := f.keeper.Job.Get(ctx, "g16k")
	require.NoError(t, err)
	require.Equal(t, "open", job.State, "the escrow is still held")
	require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
	require.Equal(t, []int64{due + 1000}, g8Pending(t, f, ctx, "g16k"), "the appointment is renewed, not dropped")

	f.bank.mod[types.ModuleName] = held
	refunds := 0
	for _, h := range []int64{due + 1000, due + 2000, due + 3000} {
		c := ctx.WithBlockHeight(h).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlock(c))
		refunds += len(g16Refunds(c))
	}
	require.Equal(t, 1, refunds, "refunded once the bank pays, and only once")
	require.Equal(t, clientBefore+500, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
	require.Empty(t, g8Pending(t, f, ctx, "g16k"))
}

// g16Fault makes every write under the Job collection's prefix fail while it is on.
type g16Fault struct{ on bool }

type g16FaultyService struct {
	corestore.KVStoreService
	fault *g16Fault
}

func (s g16FaultyService) OpenKVStore(ctx context.Context) corestore.KVStore {
	return g16FaultyStore{KVStore: s.KVStoreService.OpenKVStore(ctx), fault: s.fault}
}

type g16FaultyStore struct {
	corestore.KVStore
	fault *g16Fault
}

func (s g16FaultyStore) Set(key, value []byte) error {
	if s.fault.on && bytes.HasPrefix(key, types.JobKey.Bytes()) {
		return errors.New("injected failure of a job write")
	}
	return s.KVStore.Set(key, value)
}

// g16LedgerBank pays a module-to-account send into the block's store and nowhere else, as x/bank does: a
// send made in a cached context that is dropped is not paid. The in-memory mock ignores the context, so it
// cannot tell a refund the block kept from one its cache dropped.
type g16LedgerBank struct {
	*mockBankKeeper
	svc corestore.KVStoreService
}

func g16LedgerKey(to sdk.AccAddress) []byte { return []byte("test_g16_ledger/" + to.String()) }

func (b *g16LedgerBank) SendCoinsFromModuleToAccount(ctx context.Context, _ string, to sdk.AccAddress, amt sdk.Coins) error {
	total := sdkmath.NewIntFromUint64(b.paid(ctx, to)).Add(amt.AmountOf("udndr"))
	return b.svc.OpenKVStore(ctx).Set(g16LedgerKey(to), []byte(total.String()))
}

// paid is what the block's store says the account was paid, 0 when nothing was written.
func (b *g16LedgerBank) paid(ctx context.Context, to sdk.AccAddress) uint64 {
	bz, err := b.svc.OpenKVStore(ctx).Get(g16LedgerKey(to))
	if err != nil || bz == nil {
		return 0
	}
	v, ok := sdkmath.NewIntFromString(string(bz))
	if !ok {
		return 0
	}
	return v.Uint64()
}

// g16FaultFixture is g8Fixture over a store whose job writes can be made to fail and a bank that pays into
// the block's store, the registry off, with job `id` open (fee 500, no model).
func g16FaultFixture(t *testing.T, id string) (*fixture, sdk.Context, types.MsgServer, *g16Fault, *g16LedgerBank, sdk.AccAddress) {
	t.Helper()
	fault := &g16Fault{}
	var ledger *g16LedgerBank
	f := initFixtureWithStore(t,
		func(svc corestore.KVStoreService) corestore.KVStoreService {
			return g16FaultyService{KVStoreService: svc, fault: fault}
		},
		func(m *mockBankKeeper, svc corestore.KVStoreService) types.BankKeeper {
			ledger = &g16LedgerBank{mockBankKeeper: m, svc: svc}
			return ledger
		})
	seedJurorPool(t, f, 5)
	for i, name := range []string{"g8-operator-a", "g8-operator-b", "g8-operator-c"} {
		m := registeredMiner(t, byte(0x51+0x10*i), 1_000_000)
		m.Operator = ssAddr20(t, f, name)
		require.NoError(t, gvSetMiner(f, f.ctx, m.MinerId, m))
	}
	ctx, srv, client := armedRegistry(t, f)
	g8Armed(t, f, ctx, false)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: id, Fee: 500})
	require.NoError(t, err)
	return f, ctx, srv, fault, ledger, g8Acc(t, f, client)
}

// (R5) A refund at the end of the block whose marker cannot be written moves nothing. The transfer and the
// marker are one write: without the marker the escrow would still look held, and the next exit would refund
// it again from other clients' escrows. The expiry pass then renews its appointment; the declaration's
// judgement refunds nothing, and the job can be declared again. Mutation "shared refund: persist error
// dropped" survived before this bench.
func TestG16_AFailedJobWriteAtTheEndOfTheBlockMovesNothing(t *testing.T) {
	t.Run("expiry pass", func(t *testing.T) {
		f, ctx, _, fault, ledger, clientAcc := g16FaultFixture(t, "g16x")
		due := g8Due(t, f, ctx, "g16x")
		fault.on = true
		c := ctx.WithBlockHeight(due).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlock(c), "a failed refund never halts the block")
		fault.on = false
		require.Zero(t, ledger.paid(ctx, clientAcc), "no refund reaches the block without its marker")
		require.Empty(t, g16Refunds(c))
		job, err := f.keeper.Job.Get(ctx, "g16x")
		require.NoError(t, err)
		require.Equal(t, "open", job.State)
		require.Equal(t, []int64{due + 1000}, g8Pending(t, f, ctx, "g16x"), "the escrow is still owed: the appointment is renewed")

		c = ctx.WithBlockHeight(due + 1000).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlock(c))
		require.Equal(t, uint64(500), ledger.paid(ctx, clientAcc), "the retry refunds once the job can be written")
		require.Len(t, g16Refunds(c), 1)
		job, err = f.keeper.Job.Get(ctx, "g16x")
		require.NoError(t, err)
		require.Equal(t, "open+expired+refunded", job.State)
	})
	t.Run("judgement of the declaration", func(t *testing.T) {
		f, ctx, srv, fault, ledger, clientAcc := g16FaultFixture(t, "g16y")
		g16Arm(t, f, ctx, g16Early)
		sender, _ := g16Stranger(t, f)
		blk := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())
		_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16y"})
		require.NoError(t, err)
		fault.on = true
		require.NoError(t, f.keeper.EndBlock(blk), "a failed refund never halts the block")
		fault.on = false
		require.Zero(t, ledger.paid(ctx, clientAcc), "no refund reaches the block without its marker")
		require.Empty(t, g16Refunds(blk))
		job, err := f.keeper.Job.Get(ctx, "g16y")
		require.NoError(t, err)
		require.Equal(t, "open", job.State)

		_, refunded, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early+1, sender, "g16y")
		require.NoError(t, err, "the job can be declared again")
		require.Equal(t, uint64(500), refunded)
		require.Equal(t, uint64(500), ledger.paid(ctx, clientAcc))
	})
}

// (R6) The shared refund names its refusal: a job whose escrow is no longer held, and a job with no fee.
// The callers decide on the reason (job_expiry.go::expireUnservedJob), so "an error" is not enough
// (mutation "shared refund: fee check removed" survived on that).
func TestG16_TheSharedRefundNamesItsRefusal(t *testing.T) {
	f, ctx, _, client, _, _, _ := s6Job(t, false, "g16n")
	for _, tc := range []struct {
		job  types.Job
		want error
	}{
		{types.Job{JobId: "g16n", Client: client, Fee: 500, State: "open+expired+refunded"}, keeper.ErrRefundNotHeldForTest},
		{types.Job{JobId: "g16n", Client: client, Fee: 500, State: "open+paid"}, keeper.ErrRefundNotHeldForTest},
		{types.Job{JobId: "g16n", Client: client, Fee: 0, State: "open"}, keeper.ErrRefundNoFeeForTest},
	} {
		job := tc.job
		_, err := f.keeper.RefundUnservedJobForTest(ctx, "g16n", &job, "early")
		require.ErrorIs(t, err, tc.want, "state %q fee %d", tc.job.State, tc.job.Fee)
	}
}

// (R7) The answer anchor is the block before the first one in which the chain accepts a member's commit, on
// each path that lands the committee seed: OpenJob without a reveal delay (the block before the opening),
// and SubmitVrfBeacon on a pending reveal (the block before its own), which the later reveal of the end
// blocker does not move. The reveal of the end blocker itself (its own block) is proved by R1 and
// TestG16_ADeferredRevealNotYetLandedRefuses.
func TestG16_TheAnswerAnchorPrecedesTheFirstBlockACommitIsAccepted(t *testing.T) {
	t.Run("no reveal delay: the block before the opening", func(t *testing.T) {
		f, ctx, srv, _, _, members, commit := s6Job(t, false, "g16a")
		anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g16a")
		require.NoError(t, err)
		require.Equal(t, uint64(g16Open-1), anchor)
		cc, _ := ctx.WithBlockHeight(g16Open).CacheContext()
		_, err = srv.CreateCommit(cc, commit(members[0], "1,2,3"))
		require.NoError(t, err, "premise: a member can commit in the opening block")
	})
	t.Run("VRF beacon on a pending reveal: the block before its own", func(t *testing.T) {
		f, ctx, srv, client, ops := g8Fixture(t)
		g8Armed(t, f, ctx, false)
		pk, sk, err := vrf.GenerateKey(nil)
		require.NoError(t, err)
		p, err := f.keeper.Params.Get(ctx)
		require.NoError(t, err)
		p.CommitteeRevealDelay = 5
		p.VrfBeaconPubkey = hex.EncodeToString(pk)
		require.NoError(t, f.keeper.Params.Set(ctx, p))
		_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g16b2", Fee: 500})
		require.NoError(t, err)
		_, err = f.keeper.JobAnswerAnchor.Get(ctx, "g16b2")
		require.ErrorIs(t, err, collections.ErrNotFound, "premise: no answer anchor before the seed lands")

		pi, err := vrf.Prove(sk, []byte("g16b2"))
		require.NoError(t, err)
		blk := ctx.WithBlockHeight(g16Open + 2)
		_, err = srv.SubmitVrfBeacon(blk, &types.MsgSubmitVrfBeacon{Creator: client, JobId: "g16b2", VrfProof: hex.EncodeToString(pi)})
		require.NoError(t, err)
		anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g16b2")
		require.NoError(t, err)
		require.Equal(t, uint64(g16Open+1), anchor)
		members := g8Committee(t, f, blk, "g16b2", ops)
		cc, _ := blk.CacheContext()
		_, err = srv.CreateCommit(cc, g8Vec(ops[members[0]], "g16b2__"+members[0], "", "", ""))
		require.NoError(t, err, "premise: a member can commit after the beacon in its block")

		require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(g16Open+5)), "the reveal appointment comes")
		anchor, err = f.keeper.JobAnswerAnchor.Get(ctx, "g16b2")
		require.NoError(t, err)
		require.Equal(t, uint64(g16Open+1), anchor, "a later landing path never moves the anchor")

		// A beacon where no reveal is pending (a stored job with no beacon at all) records no anchor: no
		// landing starts the count. An id with no job takes no beacon (G18,
		// g18_review_test.go::TestG18_ABeaconOnADeletedIdIsRefused), so no entry can name no job.
		require.NoError(t, f.keeper.Job.Set(blk, "g16none", types.Job{JobId: "g16none", State: "open", Fee: 500}))
		pi, err = vrf.Prove(sk, []byte("g16none"))
		require.NoError(t, err)
		_, err = srv.SubmitVrfBeacon(blk, &types.MsgSubmitVrfBeacon{Creator: client, JobId: "g16none", VrfProof: hex.EncodeToString(pi)})
		require.NoError(t, err, "premise: the beacon accepts a stored job with no beacon")
		_, err = f.keeper.JobAnswerAnchor.Get(ctx, "g16none")
		require.ErrorIs(t, err, collections.ErrNotFound)
		pi, err = vrf.Prove(sk, []byte("g16nojob"))
		require.NoError(t, err)
		_, err = srv.SubmitVrfBeacon(blk, &types.MsgSubmitVrfBeacon{Creator: client, JobId: "g16nojob", VrfProof: hex.EncodeToString(pi)})
		require.ErrorIs(t, err, sdkerrors.ErrKeyNotFound, "an id with no job takes no beacon")
		has, err := f.keeper.Beacon.Has(ctx, "g16nojob")
		require.NoError(t, err)
		require.False(t, has)
	})
}

// (R8) The answer anchor and the declarations waiting for their judgement ride the genesis. The anchor
// travels as an age, re-anchored at the import height: exact at an import at the export height (the case
// app/sim_test.go::TestAppImportExport compares byte for byte), including the reveal of the export block
// itself, whose age is 0. A hand-made anchor above the export height travels as 0. An import refuses an
// entry that names no job, and an anchor for a job whose committee seed has not landed: it would start the
// count before any commit is accepted.
func TestG16_TheAnswerAnchorAndTheBookingsSurviveTheGenesisRoundTrip(t *testing.T) {
	f := initFixture(t)
	ctx := sdk.UnwrapSDKContext(f.ctx)
	p := keeper.RedundantTestParams()
	p.JobEarlyExpiryBlocks = 1234
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	client, err := f.addressCodec.BytesToString([]byte("clientAddr__________________"))
	require.NoError(t, err)
	for id, anchor := range map[string]uint64{"g16gA": 40, "g16gB": 100, "g16gC": 101} {
		require.NoError(t, f.keeper.Job.Set(ctx, id, types.Job{JobId: id, Client: client, Fee: 500, State: "open"}))
		require.NoError(t, f.keeper.Beacon.Set(ctx, id, types.Beacon{JobId: id, Seed: "landed"}))
		require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, id, anchor))
	}
	require.NoError(t, f.keeper.PendingDeclaration.Set(ctx, "g16gA"))

	exported, err := f.keeper.ExportGenesis(ctx.WithBlockHeight(100))
	require.NoError(t, err)
	require.ElementsMatch(t, []types.Uint64Entry{{Key: "g16gA", Value: 60}, {Key: "g16gB", Value: 0}, {Key: "g16gC", Value: 0}},
		exported.JobAnswerAnchorElapsed, "exported as an age (100-40), the export block's own reveal and a hand-made anchor above it as 0")
	require.Equal(t, []string{"g16gA"}, exported.PendingDeclaration)
	cdc := moduletestutil.MakeTestEncodingConfig(module.AppModule{}).Codec
	bz, err := cdc.MarshalJSON(exported)
	require.NoError(t, err)
	var imported types.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(bz, &imported))
	keeper.RequireValidButForTheMode(t, imported)

	for importH, wants := range map[int64]map[string]uint64{
		100:  {"g16gA": 40, "g16gB": 100, "g16gC": 100},
		5000: {"g16gA": 4940, "g16gB": 5000, "g16gC": 5000},
	} {
		g := initFixture(t)
		gctx := sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(importH)
		require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, gctx, imported))
		for id, want := range wants {
			anchor, err := g.keeper.JobAnswerAnchor.Get(gctx, id)
			require.NoError(t, err)
			require.Equal(t, want, anchor, "%s imported at height %d", id, importH)
		}
		booked, err := g.keeper.PendingDeclaration.Has(gctx, "g16gA")
		require.NoError(t, err)
		require.True(t, booked)
	}

	for name, tc := range map[string]struct {
		edit func(gs *types.GenesisState)
		want string
	}{
		"an answer anchor naming no job": {func(gs *types.GenesisState) {
			gs.JobAnswerAnchorElapsed = append(gs.JobAnswerAnchorElapsed, types.Uint64Entry{Key: "ghost", Value: 1})
		}, "names no job"},
		"an answer anchor before the seed": {func(gs *types.GenesisState) {
			for i := range gs.BeaconMap {
				if gs.BeaconMap[i].JobId == "g16gB" {
					gs.BeaconMap[i].Seed = ""
				}
			}
		}, "not revealed"},
		"a booking naming no job": {func(gs *types.GenesisState) {
			gs.PendingDeclaration = append(gs.PendingDeclaration, "ghost")
		}, "names no job"},
	} {
		t.Run(name, func(t *testing.T) {
			var gs types.GenesisState
			require.NoError(t, cdc.UnmarshalJSON(bz, &gs))
			tc.edit(&gs)
			h := initFixture(t)
			require.ErrorContains(t, h.keeper.InitGenesis(sdk.UnwrapSDKContext(h.ctx).WithBlockHeight(5000), gs), tc.want)
		})
	}
}

// (R9) The judgement is bounded: one end blocker judges declarationMaxPerBlock bookings, the rest stays booked
// for the next block, and a booking whose job is gone is consumed without moving anything.
func TestG16_TheJudgementOfOneBlockIsBoundedAndDrains(t *testing.T) {
	f := initFixture(t)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(100)
	p := keeper.RedundantTestParams()
	p.JobEarlyExpiryBlocks = 10
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	booked := keeper.DeclarationMaxPerBlockForTest + 50
	for i := 0; i < booked; i++ {
		require.NoError(t, f.keeper.PendingDeclaration.Set(ctx, fmt.Sprintf("ghost%04d", i)))
	}
	count := func() int {
		n := 0
		require.NoError(t, f.keeper.PendingDeclaration.Walk(ctx, nil, func(string) (bool, error) {
			n++
			return false, nil
		}))
		return n
	}
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Equal(t, 50, count(), "one block judges %d bookings", keeper.DeclarationMaxPerBlockForTest)
	require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(101)))
	require.Zero(t, count(), "the next block takes the rest")
}

// (R10) The judgement reads the parameter again: a declaration accepted in a block whose parameter is set
// back to 0 before its end (a governance change) refunds nothing, and the job keeps its escrow.
func TestG16_ADisarmBeforeTheEndOfTheBlockRefundsNothing(t *testing.T) {
	f, ctx, srv, client, _, _, _ := s6Job(t, false, "g16u")
	g16Arm(t, f, ctx, g16Early)
	sender, senderAcc := g16Stranger(t, f)
	clientAcc := g8Acc(t, f, client)
	before := g16Take(t, f, ctx, "g16u", clientAcc, senderAcc)
	blk := ctx.WithBlockHeight(g16Open + g16Early).WithEventManager(sdk.NewEventManager())
	_, err := srv.DeclareUnserved(blk, &types.MsgDeclareUnserved{Creator: sender, JobId: "g16u"})
	require.NoError(t, err)
	p, err := f.keeper.Params.Get(blk)
	require.NoError(t, err)
	p.JobEarlyExpiryBlocks = 0
	require.NoError(t, f.keeper.Params.Set(blk, p))
	require.NoError(t, f.keeper.EndBlock(blk))
	require.Empty(t, g16Refunds(blk))
	require.Equal(t, before, g16Take(t, f, ctx, "g16u", clientAcc, senderAcc), "the escrow waits for the expiry")
}
