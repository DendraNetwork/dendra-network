package keeper_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

// G18, after the second review. A deleted id takes no beacon and a reveal still booked for it lands nothing,
// so the chain's own export stays importable; a dispute bond the bank refused to return keeps its job.

// g18Params edits the module parameters in place.
func g18Params(t *testing.T, f *fixture, ctx context.Context, edit func(p *types.Params)) {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	edit(&p)
	require.NoError(t, f.keeper.Params.Set(ctx, p))
}

// g18Vrf posts a VRF beacon key and returns what submits a valid beacon for an id, in a given block.
func g18Vrf(t *testing.T, f *fixture, ctx context.Context, srv types.MsgServer, client string) func(c sdk.Context, id string) error {
	t.Helper()
	pk, sk, err := vrf.GenerateKey(nil)
	require.NoError(t, err)
	g18Params(t, f, ctx, func(p *types.Params) { p.VrfBeaconPubkey = hex.EncodeToString(pk) })
	return func(c sdk.Context, id string) error {
		pi, err := vrf.Prove(sk, []byte(id))
		require.NoError(t, err)
		_, err = srv.SubmitVrfBeacon(c, &types.MsgSubmitVrfBeacon{Creator: client, JobId: id, VrfProof: hex.EncodeToString(pi)})
		return err
	}
}

// g18RoundTrip exports the state at height h and imports it into a new chain at the same height. It returns
// the error of the import; when the import succeeds, the new chain must export the same state.
func g18RoundTrip(t *testing.T, f *fixture, h int64) error {
	t.Helper()
	gs, err := f.keeper.ExportGenesis(g18At(f.ctx, h))
	require.NoError(t, err)
	g := initFixture(t)
	if err := keeper.InitGenesisButForTheMode(t, g.keeper, g18At(g.ctx, h), *gs); err != nil {
		return err
	}
	again, err := g.keeper.ExportGenesis(g18At(g.ctx, h))
	require.NoError(t, err)
	require.Equal(t, gs, again, "the imported chain exports the same state")
	return nil
}

// g18JobKey is the store key of job `id`, for a read fault on that job alone.
func g18JobKey(id string) []byte {
	return append(append([]byte{}, types.JobKey.Bytes()...), id...)
}

// g18Has returns what reads a presence and fails the bench on a read error: g18Has(t)(m.Has(ctx, key)).
func g18Has(t *testing.T) func(bool, error) bool {
	return func(ok bool, err error) bool {
		t.Helper()
		require.NoError(t, err)
		return ok
	}
}

// (13) SubmitVrfBeacon sets a seed only for a stored job. An id the deletion pass removed is refused: a reveal
// still booked for it would land an answer anchor for a job that no longer exists, which the chain's own
// export carries and its import refuses (genesis.go). An id never opened is refused as well: OpenJob writes
// the beacon of the job it opens over any it finds (msg_server_open_job.go::OpenJob), so such a beacon is read
// by nobody and deleted by nothing. A refusal writes nothing, and a store the check cannot read refuses. The
// twin: a stored job whose reveal is pending takes the beacon, its seed and its answer anchor.
func TestG18_ABeaconOnADeletedIdIsRefused(t *testing.T) {
	f, ctx, srv, client, _ := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeRevealDelay = 5 })
	beacon := g18Vrf(t, f, ctx, srv, client)
	h0 := ctx.BlockHeight()
	_, err := srv.OpenJob(g18At(ctx, h0), &types.MsgOpenJob{Creator: client, JobId: "g18on", Fee: 500})
	require.NoError(t, err)
	require.NoError(t, f.keeper.JobTombstone.Set(ctx, "g18gone"))

	before, err := f.keeper.ExportGenesis(g18At(ctx, h0+1))
	require.NoError(t, err)
	for id, want := range map[string]struct {
		err error
		msg string
	}{
		"g18gone":  {sdkerrors.ErrInvalidRequest, `job "g18gone" was deleted after it finished`},
		"g18never": {sdkerrors.ErrKeyNotFound, `job "g18never" not found`},
	} {
		err := beacon(g18At(ctx, h0+1), id)
		require.ErrorIs(t, err, want.err, id)
		require.ErrorContains(t, err, want.msg, id)
		require.False(t, g18Has(t)(f.keeper.Beacon.Has(ctx, id)), "%s: no beacon written", id)
	}
	after, err := f.keeper.ExportGenesis(g18At(ctx, h0+1))
	require.NoError(t, err)
	require.Equal(t, before, after, "the refusals wrote nothing")

	require.NoError(t, beacon(g18At(ctx, h0+1), "g18on"), "the twin: a stored job takes the beacon")
	b, err := f.keeper.Beacon.Get(ctx, "g18on")
	require.NoError(t, err)
	require.NotEmpty(t, b.Seed, "its seed lands")
	anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g18on")
	require.NoError(t, err)
	require.Equal(t, uint64(h0), anchor, "with the anchor of the block before")

	for name, tc := range map[string]struct {
		id     string
		prefix func(k keeper.Keeper) []byte
		want   string
	}{
		"job store":            {"g18on", func(keeper.Keeper) []byte { return types.JobKey.Bytes() }, "job store unreadable"},
		"deleted-job registry": {"g18never", func(k keeper.Keeper) []byte { return g18SetPrefix(k.JobTombstone) }, "deleted-job registry unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx, srv, client, fault := g18FaultRegistry(t)
			g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeRevealDelay = 5 })
			beacon := g18Vrf(t, f, ctx, srv, client)
			h0 := ctx.BlockHeight()
			_, err := srv.OpenJob(g18At(ctx, h0), &types.MsgOpenJob{Creator: client, JobId: "g18on", Fee: 500})
			require.NoError(t, err)
			fault.prefixes = [][]byte{tc.prefix(f.keeper)}
			err = beacon(g18At(ctx, h0+1), tc.id)
			fault.prefixes = nil
			require.ErrorIs(t, err, sdkerrors.ErrLogic)
			require.ErrorContains(t, err, tc.want)
			b, err := f.keeper.Beacon.Get(ctx, "g18on")
			require.NoError(t, err)
			require.Empty(t, b.Seed, "no seed landed")
			require.False(t, g18Has(t)(f.keeper.Beacon.Has(ctx, "g18never")), "no beacon written")
			err = beacon(g18At(ctx, h0+1), tc.id)
			if tc.id == "g18on" {
				require.NoError(t, err, "the twin, readable")
			} else {
				require.ErrorIs(t, err, sdkerrors.ErrKeyNotFound, "the twin, readable: refused for its missing job")
			}
		})
	}
}

// (14) A reveal still booked for a job that no longer exists is consumed, not deferred: no seed lands and no
// answer anchor or work committee is written for the id, so the chain imports its own export. The leftover is
// the one a binary that accepted a beacon on a deleted id leaves behind: the id tombstoned, a beacon written
// again, the reveal still booked. Under both seed sources, the leftover beacon landed or empty. The twin, a
// job opened with its reveal due in the same block, is revealed (seed source 0) or deferred (seed source 1,
// the fixture having no decentralized seed). A job the pass cannot read keeps its appointment for the next
// block, and nothing is landed for it in the block that could not read it.
func TestG18_ARevealDueOnADeletedJobIsConsumed(t *testing.T) {
	for _, source := range []uint64{0, 1} {
		for _, seed := range []string{"", "landed"} {
			t.Run(fmt.Sprintf("seed source %d, leftover beacon %q", source, seed), func(t *testing.T) {
				f, ctx, srv, client, _ := g8Fixture(t)
				g8Armed(t, f, ctx, false)
				g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeRevealDelay, p.CommitteeSeedSource = 5, source })
				h0 := ctx.BlockHeight()
				_, err := srv.OpenJob(g18At(ctx, h0), &types.MsgOpenJob{Creator: client, JobId: "g18on", Fee: 500})
				require.NoError(t, err)
				due := g16RevealDue(t, f, ctx, "g18on")
				require.Equal(t, h0+5, due, "premise: the twin's reveal is booked")
				require.NoError(t, f.keeper.JobTombstone.Set(ctx, "g18gone"))
				require.NoError(t, f.keeper.Beacon.Set(ctx, "g18gone", types.Beacon{JobId: "g18gone", Seed: seed}))
				require.NoError(t, f.keeper.PendingReveal.Set(ctx, collections.Join(due, "g18gone")))

				require.NoError(t, f.keeper.EndBlock(g18At(ctx, due)))
				require.Equal(t, int64(-1), g16RevealDue(t, f, ctx, "g18gone"), "consumed, not deferred")
				require.False(t, g18Has(t)(f.keeper.JobAnswerAnchor.Has(ctx, "g18gone")), "no answer anchor for the deleted id")
				require.False(t, g18Has(t)(f.keeper.WorkCommittee.Has(ctx, "g18gone")), "no work committee for the deleted id")
				require.False(t, g18Stored(t, f, ctx, "g18gone"), "not brought back")
				b, err := f.keeper.Beacon.Get(ctx, "g18gone")
				require.NoError(t, err)
				require.Equal(t, seed, b.Seed, "no seed landed on the deleted id")

				b, err = f.keeper.Beacon.Get(ctx, "g18on")
				require.NoError(t, err)
				if source == 1 {
					require.Equal(t, due+keeper.AuditDeferStrideForTest, g16RevealDue(t, f, ctx, "g18on"), "the twin is deferred")
					require.Empty(t, b.Seed)
					require.False(t, g18Has(t)(f.keeper.JobAnswerAnchor.Has(ctx, "g18on")))
				} else {
					require.Equal(t, int64(-1), g16RevealDue(t, f, ctx, "g18on"), "the twin is revealed")
					require.NotEmpty(t, b.Seed)
					anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g18on")
					require.NoError(t, err)
					require.Equal(t, uint64(due), anchor)
					require.True(t, g18Has(t)(f.keeper.WorkCommittee.Has(ctx, "g18on")), "its work committee is anchored")
				}
				require.NoError(t, g18RoundTrip(t, f, due), "the chain imports its own export")
			})
		}
	}

	for _, source := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("seed source %d, a job the pass cannot read", source), func(t *testing.T) {
			f, ctx, srv, client, fault := g18FaultRegistry(t)
			g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeRevealDelay, p.CommitteeSeedSource = 5, source })
			h0 := ctx.BlockHeight()
			_, err := srv.OpenJob(g18At(ctx, h0), &types.MsgOpenJob{Creator: client, JobId: "g18f", Fee: 500})
			require.NoError(t, err)
			due := g16RevealDue(t, f, ctx, "g18f")
			require.Equal(t, h0+5, due)
			fault.prefixes, fault.once = [][]byte{g18JobKey("g18f")}, true
			require.NoError(t, f.keeper.EndBlock(g18At(ctx, due)))
			require.Nil(t, fault.prefixes, "premise: the pass read the job")
			require.Equal(t, due, g16RevealDue(t, f, ctx, "g18f"), "kept where it is, neither consumed nor deferred")
			b, err := f.keeper.Beacon.Get(ctx, "g18f")
			require.NoError(t, err)
			require.Empty(t, b.Seed, "nothing landed on a job the pass did not read")
			require.False(t, g18Has(t)(f.keeper.JobAnswerAnchor.Has(ctx, "g18f")))

			require.NoError(t, f.keeper.EndBlock(g18At(ctx, due+1)), "the next block reads it")
			b, err = f.keeper.Beacon.Get(ctx, "g18f")
			require.NoError(t, err)
			if source == 1 {
				require.Equal(t, due+1+keeper.AuditDeferStrideForTest, g16RevealDue(t, f, ctx, "g18f"), "deferred")
				require.Empty(t, b.Seed)
				return
			}
			require.Equal(t, int64(-1), g16RevealDue(t, f, ctx, "g18f"), "revealed")
			require.NotEmpty(t, b.Seed)
			anchor, err := f.keeper.JobAnswerAnchor.Get(ctx, "g18f")
			require.NoError(t, err)
			require.Equal(t, uint64(due+1), anchor, "anchored at the block that revealed it")
		})
	}
}

// (15) The sequence the review found, on the shipped paths: a job whose reveal is deferred (seed source 1, no
// decentralized seed) takes its VRF beacon, is refunded by its expiry and deleted past its retention while its
// reveal is still booked. The deleted id is refused a new beacon; governance turns the seed source back to the
// block seed, and the booked reveal is consumed when it comes, writing nothing for the id. The chain imports its
// own export at every block from the deletion to past the reveal.
func TestG18_ADeletedJobLeavesAnExportTheChainImports(t *testing.T) {
	const R = 100
	f, ctx, srv, client, _ := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeRevealDelay, p.CommitteeSeedSource = 5, 1 })
	beacon := g18Vrf(t, f, ctx, srv, client)
	g18Arm(t, f, ctx, R)
	h0 := ctx.BlockHeight()
	_, err := srv.OpenJob(g18At(ctx, h0), &types.MsgOpenJob{Creator: client, JobId: "jx", Fee: 500})
	require.NoError(t, err)
	require.NoError(t, beacon(g18At(ctx, h0+1), "jx"), "the VRF beacon lands the seed of the pending reveal")
	exp := g8Due(t, f, ctx, "jx")
	require.Positive(t, exp, "premise: the expiry is booked")
	h := h0 + 2
	for ; h <= exp+R+1; h++ {
		require.NoError(t, f.keeper.EndBlock(g18At(ctx, h)))
	}
	require.True(t, g18Dead(t, f, ctx, "jx"), "premise: the refunded job was deleted past its retention")
	require.False(t, g18Stored(t, f, ctx, "jx"))
	due := g16RevealDue(t, f, ctx, "jx")
	require.GreaterOrEqual(t, due, h, "premise: its reveal is still booked")
	require.NoError(t, g18RoundTrip(t, f, h-1), "the export of the deletion block")

	err = beacon(g18At(ctx, h), "jx")
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "the deleted id takes no beacon")
	require.ErrorContains(t, err, `job "jx" was deleted after it finished`)
	require.False(t, g18Has(t)(f.keeper.Beacon.Has(ctx, "jx")), "no beacon for the deleted id")

	g18Params(t, f, ctx, func(p *types.Params) { p.CommitteeSeedSource = 0 })
	for end := due + 2; h <= end; h++ {
		require.NoError(t, f.keeper.EndBlock(g18At(ctx, h)))
		require.NoError(t, g18RoundTrip(t, f, h), "the export of block %d", h)
	}
	require.Equal(t, int64(-1), g16RevealDue(t, f, ctx, "jx"), "the booked reveal is consumed")
	for name, has := range map[string]func(context.Context, string) (bool, error){
		"answer anchor":  f.keeper.JobAnswerAnchor.Has,
		"work committee": f.keeper.WorkCommittee.Has,
		"beacon":         f.keeper.Beacon.Has,
	} {
		require.False(t, g18Has(t)(has(ctx, "jx")), "no %s for the deleted id", name)
	}
	require.False(t, g18Stored(t, f, ctx, "jx"))
}

// g18RefuseBank refuses every transfer to one account, as a blocked recipient would.
type g18RefuseBank struct {
	*mockBankKeeper
	to      string
	refused int
}

func (b *g18RefuseBank) SendCoinsFromModuleToAccount(ctx context.Context, mod string, to sdk.AccAddress, amt sdk.Coins) error {
	if b.to != "" && string(to) == b.to {
		b.refused++
		return fmt.Errorf("transfers to %s refused", to.String())
	}
	return b.mockBankKeeper.SendCoinsFromModuleToAccount(ctx, mod, to, amt)
}

// g18BondResolved plays a human dispute of job jR5, its bond of 500, resolved by a silent jury below the bar,
// which returns the bond (audit_sampling.go::resolveDisputedAudit), on a bank that refuses the transfer to the
// disputer or not. It then posts the retention at the least Params.Validate accepts for these parameters, and
// returns the fixture, the bank and the first height past the job's retention.
func g18BondResolved(t *testing.T, refuse bool) (*fixture, *g18RefuseBank, int64) {
	t.Helper()
	dispBz := sdk.AccAddress([]byte("disputer_s5_redo____"))
	var bank *g18RefuseBank
	f := initFixtureWithBank(t, func(m *mockBankKeeper, _ corestore.KVStoreService) types.BankKeeper {
		bank = &g18RefuseBank{mockBankKeeper: m}
		if refuse {
			bank.to = string(dispBz)
		}
		return bank
	})
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 10, 5, 1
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
	_, err := f.keeper.OpenSealedRoundForTest(f.ctx, keeper.RedoAnchorKeyForTest("jR5"), 1, p)
	require.NoError(t, err)
	disp, err := f.addressCodec.BytesToString(dispBz)
	require.NoError(t, err)
	client, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("client_s5_redo______")))
	require.NoError(t, err)
	require.NoError(t, gvSetJob(f, f.ctx, "jR5", types.Job{
		JobId: "jR5", State: "open+paid+optimistic+disputed", MinerId: "pR", Client: client, Fee: 100000,
		Disputer: disp, DisputeHeight: 1, DisputeBond: 500,
	}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jR5", 70000))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jR5", 1))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, keeper.HumanDisputeKeyForTest("jR5"), disp))
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "jR5", "pR"))
	for i, id := range ids[:2] {
		require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
		require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
	}
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(17), "jR5")))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 17)))

	// The coherent mode-1 set of types/params_mode1_crosschecks_test.go::mode1Coherent, beside the sealed
	// fields, and the retention at the largest window it must cover.
	cur, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	cur.AuditSampleBps, cur.DisputeWindow, cur.AuditResolveTimeout = 1000, 10, 120
	cur.DisputeBond, cur.CommitteeRevealDelay, cur.HoldBps = 1000, 1, 10000
	ret := uint64(keeper.EffectiveJobExpiryForTest(cur))
	for _, w := range []uint64{cur.DisputeWindow, cur.AuditResolveTimeout, cur.AppealWindow, cur.AuditUnwindBlocks} {
		ret = max(ret, w)
	}
	cur.JobRetentionBlocks = ret
	keeper.RequireValidButForTheMode(t, cur, "premise: a value the chain accepts")
	require.NoError(t, f.keeper.Params.Set(f.ctx, cur))
	finish, err := f.keeper.JobFinishHeight.Get(f.ctx, "jR5")
	require.NoError(t, err)
	return f, bank, finish + int64(ret) + 1
}

// (16) A dispute bond the bank refused to return stays recorded on the resolved job while the coins stay in the
// module (redo_committee.go::refundDisputeBond), and that record is the only trace of the debt: the job is kept
// for it, "dispute bond unpaid", whole, and dated again, so its retention starts again. The twin, whose bond was
// returned, is deleted at the same height. Neither pass moves a coin.
func TestG18_AnUnpaidDisputeBondKeepsTheJob(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		t.Run(fmt.Sprintf("bank refuses the refund: %v", refuse), func(t *testing.T) {
			f, bank, h := g18BondResolved(t, refuse)
			job, err := f.keeper.Job.Get(f.ctx, "jR5")
			require.NoError(t, err)
			require.Contains(t, job.State, "+resolved", "premise: the dispute is resolved")
			require.False(t, keeper.JobIsLiveForTest(job.State), "premise: the job is finished")
			held, err := f.keeper.JobObligationForTest(f.ctx, "jR5")
			require.NoError(t, err)
			coins := g18Coins(t, f, f.ctx)
			r, _ := g18Prune(t, f, h)
			require.NoError(t, r.Err)
			require.Equal(t, coins, g18Coins(t, f, f.ctx), "the pass moved no coin")
			if !refuse {
				require.Zero(t, bank.refused)
				require.Zero(t, job.DisputeBond, "premise: the bond was returned")
				require.Empty(t, held)
				require.Equal(t, 1, r.Deleted, "the twin, its bond returned, is deleted")
				require.False(t, g18Stored(t, f, f.ctx, "jR5"))
				require.True(t, g18Dead(t, f, f.ctx, "jR5"))
				return
			}
			require.Equal(t, 1, bank.refused, "premise: the bank refused the refund once")
			require.Equal(t, uint64(500), job.DisputeBond, "premise: the refused refund leaves the bond on the job")
			require.Equal(t, "dispute bond unpaid", held)
			require.Equal(t, keeper.PruneReportForTest{Kept: 1}, r)
			kept, err := f.keeper.Job.Get(f.ctx, "jR5")
			require.NoError(t, err)
			require.Equal(t, job, kept, "kept whole")
			date, err := f.keeper.JobFinishHeight.Get(f.ctx, "jR5")
			require.NoError(t, err)
			require.Equal(t, h, date, "dated again: its retention starts again")
			require.False(t, g18Dead(t, f, f.ctx, "jR5"))
		})
	}
}
