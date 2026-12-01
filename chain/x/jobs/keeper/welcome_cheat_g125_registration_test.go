package keeper_test

import (
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The registration cap of G125 (R209, first gesture): a registration staked at min_stake or more is not counted,
// as one with a valid card is not; the cap counts the identities the open phase welcomes without a stake. And a
// withdrawal that takes a stake under min_stake during the phase takes a place in the same window, or a
// registration staked out of the cap would buy the welcome without one (registration_cap.go::admitRegistration).

// g125RegistrationParams arms the registration cap and the card of the mainnet table on g125Params, with an
// attestor of the bench's, and returns it with the attestor.
func g125RegistrationParams(t *testing.T, f *fixture) (types.Params, string) {
	t.Helper()
	p := g125Params(t, f)
	att := ssAddr20(t, f, "g125-card-attestor")
	p.RegistrationCap = &types.RegistrationCapParams{
		Enabled: r189RegistrationCapEnabled, CapPerWindow: r189RegistrationCapPerWindow, WindowSeconds: r189RegistrationWindowSeconds,
	}
	p.CardProof = &types.CardProofParams{
		Attestor: att, MaxValiditySeconds: r189CardMaxValiditySeconds,
		RequiredForDraw: r189CardRequiredForDraw, RequiredForPresence: r189CardRequiredForPresence, RequiredForJury: r189CardRequiredForJury,
	}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p, att
}

// g125Farm registers n miners without stake and without a card, from seed0 on.
func g125Farm(t *testing.T, f *fixture, srv types.MsgServer, seed0 byte, n int) {
	t.Helper()
	// R273: each at the registration stake of the moment (stake.go::registrationStake), 0 before the ramp, the
	// cheapest a farm can register at and still below min_stake, so counted in the cap.
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	stake := keeper.RegistrationStakeForTest(p, sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix())
	require.Less(t, stake, p.MinStake, "premise: a farm registration is counted in the cap")
	for i := 0; i < n; i++ {
		_, err := lateMinerErr(t, f, srv, seed0+byte(i), stake)
		require.NoError(t, err, "farm registration %d", i)
	}
}

// g125WindowCount is the count of the registration window (0 when none was opened).
func g125WindowCount(t *testing.T, f *fixture) uint64 {
	t.Helper()
	has, err := f.keeper.RegistrationWindow.Has(f.ctx)
	require.NoError(t, err)
	if !has {
		return 0
	}
	w, err := f.keeper.RegistrationWindow.Get(f.ctx)
	require.NoError(t, err)
	return w.Count
}

// g125Card attests a valid card for the account of a seed.
func g125Card(t *testing.T, f *fixture, srv types.MsgServer, att string, seed byte, epoch uint64) {
	t.Helper()
	addr, _ := g125SeedAccount(t, f, seed)
	now := sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix()
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(addr, epoch, now+3600)})
	require.NoError(t, err)
}

// On the mainnet table (50 per window of 86 400 s, no card required, R237): a farm of 50 registrations
// without stake and without a card fills the window; then a miner staked at min_stake is admitted, out of the
// cap; a miner without a card nor a stake is refused; one with a valid card is admitted. The window stays
// anchored on its first registration, not on a multiple of its length: one second before its end it is still
// full. The next window, the farm can fill it first again. R273 (e): a registration at the required stake of the
// moment is free of fees (free_work.go::freeWorkMiner reads stake.go::registrationStake), so before the ramp the
// farm pays nothing for its 50 registrations a window; from the ramp on, a registration without stake pays its fee.
func TestG125RegistrationCapIsFilledByAFarmFirst(t *testing.T) {
	f := initFixture(t)
	_, att := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	t0 := sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix()
	require.NotZero(t, t0%int64(r189RegistrationWindowSeconds), "premise: the first registration is not on a multiple of the window")

	// The price of one registration of the farm: its fee is not waived, and the gas its handler uses.
	addr, raw := g125SeedAccount(t, f, 1)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(raw), richCoins())
	free := func(stake uint64) bool {
		msg := &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: addr, MinerId: id, Stake: stake}
		ok, fErr := f.keeper.FreeWork(sdk.UnwrapSDKContext(f.ctx).WithIsCheckTx(true), []sdk.Msg{msg}, [][]byte{raw}, true, 200_000)
		require.NoError(t, fErr)
		return ok
	}
	require.True(t, free(0), "R273 (e): before the ramp the required stake is 0, and a registration at it is free")
	require.True(t, free(r189MinStake), "a registration at min_stake is exempt")
	welcomeAt(f, r189RampStartSeconds+welcomeDay)
	require.False(t, free(0), "from the ramp on, a registration without stake pays its fee")
	require.True(t, free(r189MinStake), "a registration at min_stake is still exempt")
	welcomeAt(f, 9*welcomeDay)
	gasCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = srv.CreateMiner(gasCtx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: addr, MinerId: id, Stake: 0})
	require.NoError(t, err)
	t.Logf("gas of the CreateMiner handler, stake 0: %d (the ante adds the signature and the bytes of the transaction)", gasCtx.GasMeter().GasConsumed())

	g125Farm(t, f, srv, 2, int(r189RegistrationCapPerWindow)-1)
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: the farm filled the window")
	_, err = lateMinerErr(t, f, srv, 110, r189MinStake)
	require.NoError(t, err, "a miner staked at min_stake is not counted")
	_, err = lateMinerErr(t, f, srv, 100, 0)
	require.ErrorContains(t, err, "registration cap reached", "a miner without a card nor a stake")
	g125Card(t, f, srv, att, 120, 1)
	_, err = lateMinerErr(t, f, srv, 120, 0)
	require.NoError(t, err, "a valid card is not counted")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "neither took a place")

	welcomeAt(f, t0-welcomeGenesis+int64(r189RegistrationWindowSeconds)-1)
	_, err = lateMinerErr(t, f, srv, 101, 0)
	require.ErrorContains(t, err, "registration cap reached", "one second before the end of the window it opened")
	welcomeAt(f, t0-welcomeGenesis+int64(r189RegistrationWindowSeconds))
	g125Farm(t, f, srv, 130, int(r189RegistrationCapPerWindow))
	_, err = lateMinerErr(t, f, srv, 200, 0)
	require.ErrorContains(t, err, "registration cap reached", "the next window, filled by the farm first")
}

// A registration staked out of the cap then withdrawn under min_stake during the open phase takes a place: with
// the window full the withdrawal is refused before anything moves; with the window open it is admitted and
// counted; a valid card exempts it; a withdrawal that stays at min_stake is not counted; out of the phase nothing
// is counted.
func TestG125RegistrationCapCountsAWithdrawalUnderMinStake(t *testing.T) {
	f := initFixture(t)
	_, att := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	unbond := func(seed byte, amount uint64) error {
		addr, raw := g125SeedAccount(t, f, seed)
		id, err := types.DeriveMinerID(raw)
		require.NoError(t, err)
		_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: addr, MinerId: id, Amount: amount})
		return err
	}
	stakeOf := func(seed byte) (uint64, int) {
		_, raw := g125SeedAccount(t, f, seed)
		id, err := types.DeriveMinerID(raw)
		require.NoError(t, err)
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		es, err := f.keeper.MinerUnbondingForTest(f.ctx, id)
		require.NoError(t, err)
		return m.Stake, len(es)
	}
	for _, seed := range []byte{200, 210, 220} {
		_, err := lateMinerErr(t, f, srv, seed, r189MinStake)
		require.NoError(t, err)
	}
	_, err := lateMinerErr(t, f, srv, 230, r189MinStake+10*dndr)
	require.NoError(t, err)
	require.Zero(t, g125WindowCount(t, f), "premise: staked registrations take no place")

	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow))
	err = unbond(200, 1)
	require.ErrorContains(t, err, "registration cap reached", "the window is full")
	require.ErrorContains(t, err, "next window")
	stake, queued := stakeOf(200)
	require.Equal(t, r189MinStake, stake, "nothing moved")
	require.Zero(t, queued, "nothing queued")
	require.NoError(t, unbond(230, 10*dndr), "a withdrawal that stays at min_stake is not counted")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f))
	g125Card(t, f, srv, att, 210, 1)
	require.NoError(t, unbond(210, 1), "a valid card exempts it")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "without a place")

	welcomeAt(f, 9*welcomeDay+int64(r189RegistrationWindowSeconds))
	require.NoError(t, unbond(200, 1), "the next window")
	require.Equal(t, uint64(1), g125WindowCount(t, f), "it took a place")
	stake, queued = stakeOf(200)
	require.Equal(t, r189MinStake-1, stake)
	require.Equal(t, 1, queued)

	// Out of the phase: the window full again just before the end, then the phase ends inside the window.
	welcomeAt(f, r189WelcomeSeconds-100)
	g125Farm(t, f, srv, 60, int(r189RegistrationCapPerWindow))
	welcomeAt(f, r189WelcomeSeconds+10)
	require.NoError(t, unbond(220, 1), "out of the phase nothing is counted")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f))
}

// A withdrawal from a stake already under min_stake takes no place: the registration under min_stake took one,
// or a card exempted it, and the welcome it keeps is the one it had. With the window full it is not refused.
func TestG125RegistrationCapIgnoresAWithdrawalFromUnderMinStake(t *testing.T) {
	f := initFixture(t)
	g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, 5*dndr)
	require.NoError(t, err)
	require.Equal(t, uint64(1), g125WindowCount(t, f), "premise: a registration under min_stake takes a place")
	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow)-1)
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: the window is full")
	addr, _ := g125SeedAccount(t, f, 200)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: addr, MinerId: id, Amount: dndr})
	require.NoError(t, err, "a withdrawal from under min_stake")
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, 4*dndr, m.Stake)
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "without a place")
}

// A min_stake of 0, which Params.Validate accepts with the open phase off, exempts nobody from the cap: every
// stake reaches it, and the exemption would switch the cap off without anyone having chosen that
// (registration_cap.go::stakedOutOfCap).
func TestG125RegistrationCapCountsEveryStakeAtAMinStakeOfZero(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.MinStake = 0
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, CapPerWindow: 1, WindowSeconds: 3600}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	srv := keeper.NewMsgServerImpl(f.keeper)
	_, err = lateMinerErr(t, f, srv, 1, 0)
	require.NoError(t, err)
	_, err = lateMinerErr(t, f, srv, 30, 0)
	require.ErrorContains(t, err, "registration cap reached", "a stake of 0 at a min_stake of 0 is counted")
	require.Equal(t, uint64(1), g125WindowCount(t, f))
}
