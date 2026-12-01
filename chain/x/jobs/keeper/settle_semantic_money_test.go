package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The money core of the default settlement path: payout, burn, outlier slash, slash record and client
// refund.
//
// `DefaultParams()` never sets `VerificationMode`, so its Go zero value 0 selects the redundant (k=3)
// settlement: a default deployment settles there, through two permissionless handlers (their only entry
// check is the shape of the caller's address). `msg_server_finalize_job.go::FinalizeJob` convicts and
// records the outlier; `msg_server_payout.go::Payout` pays the majority, burns and refunds the surplus.
// The semantic settlement that did both in one message (SettleSemantic in mode 0) is retired since G154
// and refused (TestG154RedundantSemanticSettlementIsRetired); the cases below, written for it, pin the
// same money on the two handlers that remain.
//
// A network in mode 1 settles elsewhere. This is still the path any operator gets from the defaults,
// and it moves real escrow.
//
// A test that only asserted `require.NoError` would prove nothing here. The mock bank answers
// `richCoins()` (10^12) for any address it has never seen (`keeper_test.go`, `balOf`), so an unfunded
// account looks rich and a missing transfer looks successful. Every case below pins the module escrow,
// each operator balance, `burned`, `Pools.Treasury` and `Stake` separately.

// ssAddr20 builds a valid bech32 address from a short label, like the neighbouring settlement tests.
func ssAddr20(t *testing.T, f *fixture, s string) string {
	t.Helper()
	b := make([]byte, 20)
	copy(b, s)
	out, err := f.addressCodec.BytesToString(b)
	require.NoError(t, err)
	return out
}

func ssBal(t *testing.T, f *fixture, addr string) uint64 {
	t.Helper()
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	return f.bank.bal[sdk.AccAddress(bz).String()].AmountOf("udndr").Uint64()
}

// ssSetup fabricates a full committee of three miners whose commits carry the embedding hash of the
// given vectors (fixtureResultFor, the form a primary commit takes since G154), a funded module escrow,
// and zeroed operator balances; without zeroing them the mock's rich default would drown the delta
// this test exists to measure.
func ssSetup(t *testing.T, f *fixture, jobID string, commits map[string]string, fee uint64) (string, map[string]string) {
	t.Helper()
	ops := map[string]string{}
	for id, c := range commits {
		op := ssAddr20(t, f, "operator-"+id)
		ops[id] = op
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{
			MinerId: id, Creator: ssAddr20(t, f, "creator-"+id), Operator: op, Stake: 1000,
		}))
		key := jobID + "__" + id
		require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key, ResultCommit: fixtureResultFor(key, c)}))
		bz, err := f.addressCodec.StringToBytes(op)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins())
	}
	client := ssAddr20(t, f, "client-"+jobID)
	cbz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(cbz), sdk.NewCoins())
	require.NoError(t, gvSetJob(f, f.ctx, jobID, types.Job{JobId: jobID, Fee: fee, Client: client}))
	// The escrow the handler pays from. Without it the transfers fail on funds, not on logic.
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(fee)))
	return client, ops
}

// (a) Unanimous committee: everyone is paid, the burn is real, and the rounding surplus goes back to
// the client instead of staying in the module.
func TestPayoutPaysBurnsAndRefundsTheSurplus(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	client, ops := ssSetup(t, f, "jUnan",
		map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "1,2,3"}, 10000)

	_, err := srv.Payout(f.ctx, &types.MsgPayout{
		Creator: ssAddr20(t, f, "anyone"), JobId: "jUnan",
	})
	require.NoError(t, err)

	// fee 10000, fee_burn_bps 500: burn 500, distributable 9500, 3 winners at 3166 each, surplus 2.
	// Every number is derived from the parameters above, not chosen: change fee_burn_bps and the
	// arithmetic follows, which makes this a rule rather than a fixture.
	for id, op := range ops {
		require.Equal(t, uint64(3166), ssBal(t, f, op), "miner %s must be paid its share of the escrow", id)
	}
	require.Equal(t, uint64(500), f.bank.burned.AmountOf("udndr").Uint64(), "the soft burn is real, not accounted")
	require.Equal(t, uint64(2), ssBal(t, f, client), "the rounding surplus goes back to the client")
	require.True(t, f.bank.mod[types.ModuleName].IsZero(), "the escrow is emptied: nothing stays in the module")

	job, err := f.keeper.Job.Get(f.ctx, "jUnan")
	require.NoError(t, err)
	require.Contains(t, job.State, "+paid", "the replay mark Payout writes")
	require.Empty(t, job.SlashRecords, "a unanimous committee slashes nobody")
	for id := range ops {
		m, mErr := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, mErr)
		require.Equal(t, uint64(1000), m.Stake, "a payout slashes nobody (%s)", id)
	}
}

// (b) One outlier: the divergent miner is slashed at slash_leak_bps by FinalizeJob, the amount funds
// the treasury, and the slash is recorded so a successful dispute can give it back; Payout then pays
// the majority alone.
func TestFinalizeJobSlashesTheOutlierAndRecordsItThenPayoutPaysTheMajority(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	_, ops := ssSetup(t, f, "jOut",
		map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "-1,-2,-3"}, 10000)
	// The committee is anchored as OpenJob anchors it (msg_server_open_job.go::OpenJob): the draw takes no miner
	// below its required stake (committee.go::drawEligibleAt, R273), so an anchorless job would draw again after
	// the slash and lose the outlier.
	f.keeper.AnchorWorkCommitteeForTest(f.ctx, "jOut")
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	expected := uint64(1000) * p.SlashLeakBps / 10000 // derived from the parameter the handler reads

	_, err = srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{
		Creator: ssAddr20(t, f, "anyone"), JobId: "jOut",
	})
	require.NoError(t, err)
	_, err = srv.Payout(f.ctx, &types.MsgPayout{
		Creator: ssAddr20(t, f, "anyone"), JobId: "jOut",
	})
	require.NoError(t, err)

	require.Equal(t, uint64(4750), ssBal(t, f, ops["ma"]), "2 winners share 9500")
	require.Equal(t, uint64(4750), ssBal(t, f, ops["mb"]))
	require.Zero(t, ssBal(t, f, ops["mc"]), "an outlier is not paid")

	mc, err := f.keeper.Miner.Get(f.ctx, "mc")
	require.NoError(t, err)
	require.Equal(t, uint64(1000)-expected, mc.Stake, "the outlier is slashed at slash_leak_bps")

	pools, err := f.keeper.Pools.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, expected, pools.Treasury, "the slashed amount funds the treasury")

	job, err := f.keeper.Job.Get(f.ctx, "jOut")
	require.NoError(t, err)
	require.Len(t, job.SlashRecords, 1, "the slash must be recorded, or a successful dispute cannot restore it")
	require.Equal(t, "mc", job.SlashRecords[0].MinerId)
	require.Equal(t, expected, job.SlashRecords[0].Amount)
}

// (c) Replay: the second finalization must not slash again, and the second payout must not pay again.
// The error code alone would not prove it, since a handler that refused after slashing or paying would
// return the same error; the stake, the treasury and the balances prove each guard fires first. The
// finalization is guarded by `jobK3Adjudicated` ("+finalized"), the payout by `jobIsPaid` ("+paid").
func TestFinalizeJobAndPayoutRefuseAReplayWithoutSlashingOrPayingTwice(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	_, ops := ssSetup(t, f, "jRep",
		map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "-1,-2,-3"}, 10000)
	// The committee is anchored as OpenJob anchors it (msg_server_open_job.go::OpenJob): the draw takes no miner
	// below its required stake (committee.go::drawEligibleAt, R273), so an anchorless job would draw again after
	// the slash and lose the outlier.
	f.keeper.AnchorWorkCommitteeForTest(f.ctx, "jRep")
	finalize := &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "anyone"), JobId: "jRep"}
	payout := &types.MsgPayout{Creator: ssAddr20(t, f, "anyone"), JobId: "jRep"}

	_, err := srv.FinalizeJob(f.ctx, finalize)
	require.NoError(t, err)
	after, err := f.keeper.Miner.Get(f.ctx, "mc")
	require.NoError(t, err)
	require.Less(t, after.Stake, uint64(1000), "premise: the first finalization slashed the outlier")
	pools1, err := f.keeper.Pools.Get(f.ctx)
	require.NoError(t, err)

	_, err = srv.FinalizeJob(f.ctx, finalize)
	require.ErrorContains(t, err, "anti-replay", "a finalized job must not be finalized twice")

	replayed, err := f.keeper.Miner.Get(f.ctx, "mc")
	require.NoError(t, err)
	require.Equal(t, after.Stake, replayed.Stake, "the replay must not slash the outlier a second time")
	pools2, err := f.keeper.Pools.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, pools1.Treasury, pools2.Treasury, "and it must not credit the treasury twice")

	_, err = srv.Payout(f.ctx, payout)
	require.NoError(t, err)
	paid := ssBal(t, f, ops["ma"])
	require.Positive(t, paid, "premise: the first payout paid the majority")

	// Fund the module again first, or the payout replay passes for the wrong reason: after the first
	// payout the escrow is empty, so a second pass would fail on funds and never reach the guard.
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(10000)))
	_, err = srv.Payout(f.ctx, payout)
	require.ErrorContains(t, err, "already paid", "a paid job must not be paid twice")
	require.Equal(t, paid, ssBal(t, f, ops["ma"]), "the replay pays nothing")
}

// (d) No strict majority: three distinct answers. Nobody is paid and nobody is slashed, and
// `per := distributable / nWin` is never reached with nWin == 0, which is why this case matters.
func TestPayoutRefusesWithoutAStrictMajority(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	_, ops := ssSetup(t, f, "jNoMaj",
		map[string]string{"ma": "1,0,0", "mb": "0,1,0", "mc": "0,0,1"}, 10000)

	_, err := srv.Payout(f.ctx, &types.MsgPayout{
		Creator: ssAddr20(t, f, "anyone"), JobId: "jNoMaj",
	})
	require.ErrorContains(t, err, "no strict majority", "three distinct answers are not a majority")

	for id, op := range ops {
		require.Zero(t, ssBal(t, f, op), "nobody is paid when no majority forms (%s)", id)
		m, mErr := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, mErr)
		require.Equal(t, uint64(1000), m.Stake, "and nobody is slashed either (%s)", id)
	}
	require.True(t, f.bank.burned.IsZero(), "no burn on a refused settlement")
	job, err := f.keeper.Job.Get(f.ctx, "jNoMaj")
	require.NoError(t, err)
	require.NotContains(t, job.State, "+paid", "the job stays unsettled and its escrow untouched")
}
