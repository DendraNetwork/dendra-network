package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Each site of x/jobs that credits a miner pays keeper.PayeeOf: the payout address the
// Creator declared, never the operator once one is declared. One case per site, each with a miner whose
// Creator, operator and payout address are three different accounts, the operator and the payout address
// starting at zero on the mock bank (whose accounts are rich by default).

type payeeTrio struct{ cold, hot, payee string }

func payeeAccounts(t *testing.T, f *fixture, seed string) payeeTrio {
	t.Helper()
	mk := func(role string) string {
		b := make([]byte, 20)
		copy(b, seed+"-"+role)
		a, err := f.addressCodec.BytesToString(b)
		require.NoError(t, err)
		return a
	}
	p := payeeTrio{cold: mk("cold"), hot: mk("hot"), payee: mk("payee")}
	for _, a := range []string{p.hot, p.payee} {
		bz, err := f.addressCodec.StringToBytes(a)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins())
	}
	return p
}

func payeeBalance(t *testing.T, f *fixture, addr string) int64 {
	t.Helper()
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	return f.bank.balOf(sdk.AccAddress(bz)).AmountOf("udndr").Int64()
}

// registerWithPayee registers a miner the way owner mode does, signed by the cold key, with a payout address.
func registerWithPayee(t *testing.T, f *fixture, srv types.MsgServer, p payeeTrio, stake uint64) string {
	t.Helper()
	coldBz, err := f.addressCodec.StringToBytes(p.cold)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(coldBz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000))))
	id := deriveIDFor(t, f, p.cold)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: p.cold, MinerId: id, Operator: p.hot, Stake: stake,
		PayoutAddress: p.payee})
	require.NoError(t, err)
	return id
}

func TestPayeeOfIsThePayoutAddressElseTheOperator(t *testing.T) {
	require.Equal(t, "pay", keeper.PayeeOf(types.Miner{Operator: "op", PayoutAddress: "pay"}))
	require.Equal(t, "op", keeper.PayeeOf(types.Miner{Operator: "op"}))
}

// Site msg_server_payout.go::Payout.
func TestPayeeSitePayout(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10000)))
	trios := map[string]payeeTrio{}
	for _, id := range []string{"ma", "mb", "mc"} {
		p := payeeAccounts(t, f, "po-"+id)
		trios[id] = p
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Creator: p.cold, Operator: p.hot, PayoutAddress: p.payee, Stake: 1000}))
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "j1__"+id, types.Commit{ResultCommit: "CANON"}))
	}
	require.NoError(t, gvSetJob(f, f.ctx, "j1", types.Job{JobId: "j1", Fee: 10000, Client: ssAddr20(t, f, "po-client")}))
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "po-trigger"), JobId: "j1"})
	require.NoError(t, err)
	for id, p := range trios {
		require.Equal(t, int64(3166), payeeBalance(t, f, p.payee), "miner %s: its share goes to the payout address", id)
		require.Zero(t, payeeBalance(t, f, p.hot), "miner %s: nothing to the operator", id)
	}
}

// Site msg_server_settle_pay.go::SettlePay.
func TestPayeeSiteSettlePay(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	client := ssAddr20(t, f, "sp-client")
	cbz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(cbz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10000))))
	require.NoError(t, gvSetJob(f, f.ctx, "j1", types.Job{JobId: "j1", State: "open", Client: client}))
	trios := map[string]payeeTrio{}
	for _, id := range []string{"a", "b", "c"} {
		p := payeeAccounts(t, f, "sp-"+id)
		trios[id] = p
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Creator: p.cold, Operator: p.hot, PayoutAddress: p.payee, Stake: 1000}))
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "j1__"+id, types.Commit{ResultCommit: "CANON"}))
	}
	_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: "j1", Amount: 3000})
	require.NoError(t, err)
	for id, p := range trios {
		require.Equal(t, int64(1000), payeeBalance(t, f, p.payee), "miner %s", id)
		require.Zero(t, payeeBalance(t, f, p.hot), "miner %s", id)
	}
}

// The redundant site of msg_server_settle_semantic.go::SettleSemantic (verification_mode 0) is retired since G154:
// it pays nobody and its refusal is TestG154RedundantSemanticSettlementIsRetired's. A redundant committee is paid
// through Payout, whose site is above.

// Site msg_server_settle_semantic.go::SettleSemantic, optimistic mode: the primary's immediate part.
func TestPayeeSiteSettleSemanticOptimistic(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pr := keeper.RedundantTestParams()
	pr.VerificationMode = 1
	pr.AuditSampleBps = 1000
	pr.HoldBps = 0 // everything is paid at settlement, so the immediate part is the whole miner share
	require.NoError(t, f.keeper.Params.Set(f.ctx, pr))
	p := payeeAccounts(t, f, "so")
	id := registerWithPayee(t, f, srv, p, 1000)
	client := ssAddr20(t, f, "so-client")
	_, err := srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "jobO", Fee: 30})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: p.hot, JobId: "jobO__" + id, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: "jobO"})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(f.ctx, "jobO")
	require.NoError(t, err)
	require.Equal(t, id, job.MinerId)
	require.Positive(t, payeeBalance(t, f, p.payee), "the primary's pay goes to its payout address")
	require.Zero(t, payeeBalance(t, f, p.hot), "nothing to the operator that signed the commit")
}

// The same site with no payout address declared: the operator is paid, as before the field existed.
func TestPayeeSiteSettleSemanticOptimisticFallsBackToTheOperator(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pr := keeper.RedundantTestParams()
	pr.VerificationMode = 1
	pr.AuditSampleBps = 1000
	pr.HoldBps = 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, pr))
	p := payeeAccounts(t, f, "sf")
	coldBz, err := f.addressCodec.StringToBytes(p.cold)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(coldBz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000))))
	id := deriveIDFor(t, f, p.cold)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: p.cold, MinerId: id, Operator: p.hot, Stake: 1000})
	require.NoError(t, err)
	client := ssAddr20(t, f, "sf-client")
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "jobF", Fee: 30})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: p.hot, JobId: "jobF__" + id, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: "jobF"})
	require.NoError(t, err)
	require.Positive(t, payeeBalance(t, f, p.hot), "no payout address: the operator is paid")
}

// InitGenesis holds the payout address to what the messages accept, with this chain's codec.
func TestInitGenesisRefusesAPayoutTheMessagesRefuse(t *testing.T) {
	cases := map[string]func(f *fixture, p payeeTrio) string{
		"a module account": func(f *fixture, p payeeTrio) string {
			a, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress("emission"))
			require.NoError(t, err)
			return a
		},
		"another prefix": func(f *fixture, p payeeTrio) string {
			bz, err := f.addressCodec.StringToBytes(p.payee)
			require.NoError(t, err)
			a, err := bech32.ConvertAndEncode("elsewhere", bz)
			require.NoError(t, err)
			return a
		},
	}
	for name, payout := range cases {
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			p := payeeAccounts(t, f, "ig")
			gen := types.DefaultGenesis()
			gen.MinerMap = []types.Miner{{MinerId: deriveIDFor(t, f, p.cold), Creator: p.cold, Operator: p.hot,
				PayoutAddress: payout(f, p), Stake: 1000, EncPubkey: testEncPubkey}}
			require.ErrorContains(t, f.keeper.InitGenesis(f.ctx, *gen), "payout_address")
		})
	}
}

// Site antievasion.go::releaseHeld: the retention released at resolution.
func TestPayeeSiteReleaseHeld(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, keeper.RedundantTestParams()))
	aeFundModule(f)
	p := payeeAccounts(t, f, "rh")
	require.NoError(t, gvSetMiner(f, f.ctx, "mH", types.Miner{MinerId: "mH", Stake: aeStake, Creator: p.cold, Operator: p.hot, PayoutAddress: p.payee}))
	job := types.Job{JobId: "jH", State: "open+paid+optimistic+resolved", MinerId: "mH", Fee: 100000}
	require.NoError(t, gvSetJob(f, f.ctx, "jH", job))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jH", uint64(50000)))
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	require.Equal(t, int64(50000), payeeBalance(t, f, p.payee), "the released retention goes to the payout address")
	require.Zero(t, payeeBalance(t, f, p.hot))
}

// Site msg_server_claim_subsidy.go::ClaimSubsidy: the operator signs the claim, the payout address is paid.
func TestPayeeSiteClaimSubsidy(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := payeeAccounts(t, f, "cs")
	require.NoError(t, gvSetMiner(f, f.ctx, "m0", types.Miner{MinerId: "m0", Creator: p.cold, Operator: p.hot, PayoutAddress: p.payee, Stake: 1000, Demand: 1000}))
	f.emission.pool = 1_000_000
	_, err := srv.ClaimSubsidy(f.ctx, &types.MsgClaimSubsidy{Creator: p.hot, MinerId: "m0"})
	require.NoError(t, err)
	m, err := f.keeper.Miner.Get(f.ctx, "m0")
	require.NoError(t, err)
	require.Positive(t, m.SubsidyClaimed)
	require.Equal(t, m.SubsidyClaimed, f.emission.paid[p.payee], "the subsidy goes to the payout address")
	require.Zero(t, f.emission.paid[p.hot], "nothing to the operator that signed the claim")
}

// Site availability.go::payAvailability: the availability share.
func TestPayeeSiteAvailability(t *testing.T) {
	f := initFixture(t)
	pr := keeper.RedundantTestParams()
	pr.AvailEpochBlocks = 4
	pr.AvailPayoutBps = 5000
	pr.AvailRequireDemand = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, pr))
	f.emission.avail = 1_000_000
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := payeeAccounts(t, f, "av")
	id := registerWithPayee(t, f, srv, p, 1000)

	ctx4 := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(4).WithHeaderInfo(header.Info{Height: 4, AppHash: []byte("apphash-epoch1")})
	require.NoError(t, f.keeper.EndBlock(ctx4))
	chal, err := f.keeper.AvailChallenge.Get(ctx4)
	require.NoError(t, err)
	ctx5 := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5).WithHeaderInfo(header.Info{Height: 5, AppHash: []byte("apphash-epoch1")})
	_, err = srv.ProveAvailability(ctx5, &types.MsgProveAvailability{Creator: p.hot, MinerId: id, Challenge: chal})
	require.NoError(t, err)
	has, err := f.keeper.Available.Has(ctx5, collections.Join(int64(1), id))
	require.NoError(t, err)
	require.True(t, has)
	ctx8 := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(8).WithHeaderInfo(header.Info{Height: 8, AppHash: []byte("apphash-epoch2")})
	require.NoError(t, f.keeper.EndBlock(ctx8))
	require.Equal(t, uint64(500_000), f.emission.availPaid[p.payee], "the availability share goes to the payout address")
	require.Zero(t, f.emission.availPaid[p.hot])
}

// A payout address is never a module account, at registration and at update.
func TestPayoutAddressRefusesAModuleAccount(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := payeeAccounts(t, f, "mod")
	for _, name := range types.ChainModuleAccounts {
		mod, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress(name))
		require.NoError(t, err)
		_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: p.cold, MinerId: deriveIDFor(t, f, p.cold),
			Operator: p.hot, Stake: 1000, PayoutAddress: mod})
		require.ErrorContains(t, err, "the account of module "+name)
	}
	id := registerWithPayee(t, f, srv, p, 1000)
	emission, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress("emission"))
	require.NoError(t, err)
	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: p.cold, MinerId: id, PayoutAddress: emission})
	require.ErrorContains(t, err, "the account of module emission")
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, p.payee, m.PayoutAddress)
}
