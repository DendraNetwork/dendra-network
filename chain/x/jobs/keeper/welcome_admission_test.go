package keeper_test

import (
	"reflect"
	"testing"

	"cosmossdk.io/core/header"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G125: an identity enters the welcome of the open phase only through the registration cap.
//
// The privileges of the welcome (the cap's jobs beyond what its own stake covers, the entry weight, the presence
// floor) go to a miner below min_stake during the phase that took a place in the cap, held a valid card when it
// entered, or entered while the cap was off (registration_cap.go::admitRegistration writes the record). Any
// other way under min_stake leaves the miner its own stake and nothing more, as a conviction does
// (stake.go::welcomeOf), while every restriction stays: the newcomer's cap, the held share of its pay, the high
// audit rates. Three such ways were open before (G125, the reviewer's benches rel5 A1 to A4): a
// slash that is not a cheat, a raise of min_stake, a phase reopened or extended. Each bench below is red on the
// tree before the record and green after it.

// tsUnbond withdraws amount from the miner of the account seed.
func tsUnbond(t *testing.T, f *fixture, srv types.MsgServer, seed byte, amount uint64) error {
	t.Helper()
	addr, raw := g125SeedAccount(t, f, seed)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: addr, MinerId: id, Amount: amount})
	return err
}

// tsStake is the own stake of a stored miner.
func tsStake(t *testing.T, f *fixture, id string) uint64 {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return m.Stake
}

// tsRequireRestricted says the rules a miner without a place is drawn under stay those of the welcome: the
// privileges go, the restrictions stay (restrictedMiner, heldPayShare).
func tsRequireRestricted(t *testing.T, f *fixture, p types.Params, id, msg string) {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, id, m, p), msg+": still drawn under the welcome's rules")
	now := sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix()
	require.Equal(t, uint64(500_000), f.keeper.HeldPayShareForTest(p, m, 1_000_000, now), msg+": half its pay still held")
}

// tsAdmissions reads the admissions a genesis carries. Read by reflection so that this file builds on the tree
// before the record, where the case is then red by assertion.
func tsAdmissions(t *testing.T, gs *types.GenesisState) []string {
	t.Helper()
	v := reflect.ValueOf(gs).Elem().FieldByName("WelcomeAdmitted")
	require.True(t, v.IsValid(), "the genesis has no WelcomeAdmitted field: an admission does not travel")
	out := make([]string, 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		out = append(out, v.Index(i).String())
	}
	return out
}

// tsSetAdmissions writes the admissions a genesis carries, by reflection for the same reason.
func tsSetAdmissions(t *testing.T, gs *types.GenesisState, ids []string) {
	t.Helper()
	v := reflect.ValueOf(gs).Elem().FieldByName("WelcomeAdmitted")
	require.True(t, v.IsValid(), "the genesis has no WelcomeAdmitted field")
	s := reflect.MakeSlice(v.Type(), 0, len(ids))
	for _, id := range ids {
		s = reflect.Append(s, reflect.ValueOf(id))
	}
	v.Set(s)
}

// A1. A slash that is not a cheating conviction (the authority's) takes a registration staked at min_stake, out of
// the cap, under min_stake; the rest is withdrawn with the window full, which no gate stops since the stake is
// already under min_stake. No place was ever taken: no welcome.
func TestTSAGovernanceSlashGivesNoWelcomeWithoutAPlace(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow))
	_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: f.authority, MinerId: id})
	require.NoError(t, err)
	s := tsStake(t, f, id)
	require.Less(t, s, p.MinStake, "premise: under min_stake")
	require.NoError(t, tsUnbond(t, f, srv, 200, s), "premise: the rest leaves, window full")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: no place taken")
	g125RequireWithdrawn(t, f, p, id, "under min_stake by a slash, without a place")
	tsRequireRestricted(t, f, p, id, "under min_stake by a slash, without a place")
}

// A2. The availability slash, which an absent miner brings on itself once it is armed, does the same.
func TestTSAnAvailabilitySlashGivesNoWelcomeWithoutAPlace(t *testing.T) {
	f := initFixture(t)
	at(f, 1, 1_000_000)
	p := keeper.RedundantTestParams()
	p.AvailEpochBlocks = 4
	p.AvailDeadlineBlocks = 2
	p.AvailSlashBps = 2000
	p.AvailSlashMax = 0
	p.AvailFailWindow = 2
	p.AvailFailK = 2
	p.AvailPayoutBps = 0
	p.AvailRequireDemand = false
	end := int64(1_000_000 + 10_000_000)
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, RampStartTime: end, RampEndTime: end, EndTime: end}
	p.Stake.ZeroStakeDrawWeightUdndr = p.MinStake
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, WindowSeconds: 86_400_000, CapPerWindow: 1}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	srv := keeper.NewMsgServerImpl(f.keeper)
	_, err := lateMinerErr(t, f, srv, 1, 0)
	require.NoError(t, err)
	id, err := lateMinerErr(t, f, srv, 200, p.MinStake)
	require.NoError(t, err)
	for _, h := range []int64{4, 8, 12} {
		ctxH := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h).WithHeaderInfo(header.Info{Height: h, AppHash: []byte("ah")})
		require.NoError(t, f.keeper.EndBlock(ctxH))
	}
	s := tsStake(t, f, id)
	require.Less(t, s, p.MinStake, "premise: slashed under min_stake")
	require.NoError(t, tsUnbond(t, f, srv, 200, s), "premise: the rest leaves, window full")
	require.Equal(t, uint64(1), g125WindowCount(t, f), "premise: no place taken")
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Zero(t, f.keeper.DrawWeightForTest(f.ctx, id, m, p), "no entry weight without a place")
}

// A3. Governance raises min_stake during the phase: a miner registered at the old min_stake, out of the cap, is
// under the new one, and withdraws to 0 without any gate. No welcome.
func TestTSARaiseOfMinStakeGivesNoWelcomeWithoutAPlace(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow))
	p.MinStake = 2 * r189MinStake
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.NoError(t, tsUnbond(t, f, srv, 200, r189MinStake), "premise: under the new min_stake, no gate")
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: no place taken")
	g125RequireWithdrawn(t, f, p, id, "under a raised min_stake, without a place")
	tsRequireRestricted(t, f, p, id, "under a raised min_stake, without a place")
}

// A4. The phase is extended after its end: a registration at min_stake out of the phase, withdrawn to 0 out of
// the phase, is under min_stake once the phase is on again. No welcome.
func TestTSAnExtendedPhaseGivesNoWelcomeWithoutAPlace(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, r189WelcomeSeconds+10)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	require.NoError(t, tsUnbond(t, f, srv, 200, r189MinStake), "premise: out of the phase, no gate")
	p.OpenPhase.EndTime += 30 * 86_400
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.Zero(t, g125WindowCount(t, f), "premise: no place taken")
	g125RequireWithdrawn(t, f, p, id, "welcomed again by an extended phase, without a place")
}

// The honest twins: a place, a card, or a withdrawal that takes a place each give the welcome, and an identity
// welcomed while the cap was off keeps it when the cap is armed.
func TestTSAPlaceACardOrACapOffGiveTheWelcome(t *testing.T) {
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)

	placed, err := lateMinerErr(t, f, srv, 10, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), g125WindowCount(t, f))
	g125RequireWelcomed(t, f, p, placed, "registered with a place")

	g125Card(t, f, srv, att, 40, 1)
	carded, err := lateMinerErr(t, f, srv, 40, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), g125WindowCount(t, f), "premise: the card takes no place")
	g125RequireWelcomed(t, f, p, carded, "registered with a card")

	staked, err := lateMinerErr(t, f, srv, 70, r189MinStake)
	require.NoError(t, err)
	require.NoError(t, tsUnbond(t, f, srv, 70, r189MinStake))
	require.Equal(t, uint64(2), g125WindowCount(t, f), "premise: the withdrawal took a place")
	g125RequireWelcomed(t, f, p, staked, "withdrawn under min_stake with a place")

	off := p
	off.RegistrationCap = &types.RegistrationCapParams{}
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))
	early, err := lateMinerErr(t, f, srv, 100, 0)
	require.NoError(t, err)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	g125RequireWelcomed(t, f, p, early, "registered while the cap was off, the cap armed since")
}

// The admission follows the identity: a welcomed miner that stakes up and withdraws under min_stake again takes no
// second place (rel5 C2), an exit takes the admission away, and a registration again goes through the cap again.
func TestTSTheAdmissionFollowsTheIdentity(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), g125WindowCount(t, f))
	addr, _ := g125SeedAccount(t, f, 200)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: addr, MinerId: id, Amount: r189MinStake})
	require.NoError(t, err)
	require.NoError(t, tsUnbond(t, f, srv, 200, r189MinStake))
	require.Equal(t, uint64(1), g125WindowCount(t, f), "the identity already holds its place")
	g125RequireWelcomed(t, f, p, id, "restaked and withdrawn")

	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: addr, MinerId: id})
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NotContains(t, tsAdmissions(t, gs), id, "an exit takes the admission away")

	again, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	require.Equal(t, id, again, "premise: the same id")
	require.NoError(t, tsUnbond(t, f, srv, 200, r189MinStake))
	require.Equal(t, uint64(2), g125WindowCount(t, f), "registered again: a new place")
	g125RequireWelcomed(t, f, p, id, "registered again, withdrawn with a place")
}

// The admissions travel through a genesis, and a genesis that repeats one or names no miner is refused.
func TestTSAdmissionsTravelThroughAGenesis(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	placed, err := lateMinerErr(t, f, srv, 10, 0)
	require.NoError(t, err)
	unplaced, err := lateMinerErr(t, f, srv, 40, r189MinStake)
	require.NoError(t, err)
	_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: f.authority, MinerId: unplaced})
	require.NoError(t, err)
	require.NoError(t, tsUnbond(t, f, srv, 40, tsStake(t, f, unplaced)))

	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	adm := tsAdmissions(t, gs)
	require.Equal(t, []string{placed}, adm)

	g := initFixture(t)
	welcomeAt(g, 9*welcomeDay)
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
	g125RequireWelcomed(t, g, p, placed, "imported with its place")
	g125RequireWithdrawn(t, g, p, unplaced, "imported without a place")
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Equal(t, adm, tsAdmissions(t, again))

	dup := *gs
	tsSetAdmissions(t, &dup, []string{placed, placed})
	require.ErrorContains(t, keeper.ValidateButForTheMode(dup), "welcome_admitted: duplicated")
	empty := *gs
	tsSetAdmissions(t, &empty, []string{""})
	require.ErrorContains(t, keeper.ValidateButForTheMode(empty), "welcome_admitted: an entry without a miner")
	zero := *gs
	tsSetAdmissions(t, &zero, []string{placed + string(rune(0))})
	require.ErrorContains(t, keeper.ValidateButForTheMode(zero), "welcome_admitted: the miner")
}

// A registration staked at min_stake removes any admission its id carried, so a mark imported for an id without a
// miner, or left by any path, never admits a later registration that took no place.
func TestTSAStakedRegistrationDropsAStaleAdmission(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	_, raw := g125SeedAccount(t, f, 200)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	tsSetAdmissions(t, gs, []string{id})
	keeper.RequireValidButForTheMode(t, gs, "an admission without a miner is valid")

	g := initFixture(t)
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
	welcomeAt(g, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(g.keeper)
	got, err := lateMinerErr(t, g, srv, 200, r189MinStake)
	require.NoError(t, err)
	require.Equal(t, id, got)
	_, err = srv.SlashMiner(g.ctx, &types.MsgSlashMiner{Creator: g.authority, MinerId: id})
	require.NoError(t, err)
	require.NoError(t, tsUnbond(t, g, srv, 200, tsStake(t, g, id)))
	require.Zero(t, g125WindowCount(t, g), "premise: no place taken")
	g125RequireWithdrawn(t, g, p, id, "registered staked over a stale admission")
}

// GPU presence: a miner below min_stake without a place counts for its own stake, not for the floor; one with a
// place, or whose creator holds a valid card, counts for the floor.
func TestTSAMinerWithoutAPlaceCountsForItsOwnStake(t *testing.T) {
	floor := 20 * dndr
	for _, c := range []struct {
		name string
		want uint64
	}{{"without a place", 10 * dndr}, {"with a place", floor}, {"with a card", floor}} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			p, att := g125RegistrationParams(t, f)
			p.OpenPhase.PresenceFloorStakeUdndr = floor
			p.CardProof.RequiredForPresence = false
			keeper.RequireValidButForTheMode(t, p)
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			at(f, 1, welcomeGenesis+9*welcomeDay)
			srv := keeper.NewMsgServerImpl(f.keeper)
			var id string
			switch c.name {
			case "with a place":
				var err error
				id, err = lateMinerErr(t, f, srv, 1, 10*dndr)
				require.NoError(t, err)
			case "with a card":
				id = welcomeMiner(t, f, 1, 10*dndr).MinerId
				g125Card(t, f, srv, att, 1, 1)
			default:
				id = welcomeMiner(t, f, 1, 10*dndr).MinerId
			}
			require.Equal(t, c.want, g125PresenceIn(t, f, id, 1, 100, 10*dndr))
		})
	}
}

// A card admits while it is valid and leaves no mark: an identity that entered by its card, under a full window,
// loses the welcome's privileges when the card leaves it. Otherwise one card, attested to an address, revoked and
// attested to the next, would admit any number of identities without a place (economy review of this change, C1).
func TestTSACardAdmitsOnlyWhileItIsValid(t *testing.T) {
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow))
	var ids []string
	for _, seed := range []byte{200, 210, 220} {
		g125Card(t, f, srv, att, seed, 1)
		id, err := lateMinerErr(t, f, srv, seed, 0)
		require.NoError(t, err, "premise: the card exempts a full window")
		g125RequireWelcomed(t, f, p, id, "while its card is valid")
		addr, _ := g125SeedAccount(t, f, seed)
		_, err = srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{addr}})
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: no place taken")
	for _, id := range ids {
		g125RequireWithdrawn(t, f, p, id, "its card gone, without a place")
		tsRequireRestricted(t, f, p, id, "its card gone, without a place")
	}
}
