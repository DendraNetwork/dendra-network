package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Two follow-ups of the review of the freeze (revue-gel, money lens, C1 and C2) on the entry into the welcome (G125).

// C1, the money reviewer's bench: an admission mark imported for an id without a miner, then a registration
// without stake under a valid card, which takes no place, then the card revoked. A registration under a card must
// leave the id without a mark, as every registration writes or removes its own (registration_cap.go::admitRegistration),
// or the stale mark keeps the welcome after the card. Twin: the same without the imported mark.
func TestArgentStaleMarkSurvivesACardRegistration(t *testing.T) {
	for _, stale := range []bool{true, false} {
		t.Run(map[bool]string{true: "stale", false: "twin"}[stale], func(t *testing.T) {
			f := initFixture(t)
			p, att := g125RegistrationParams(t, f)
			_, raw := g125SeedAccount(t, f, 200)
			id, err := types.DeriveMinerID(raw)
			require.NoError(t, err)
			gs, err := f.keeper.ExportGenesis(f.ctx)
			require.NoError(t, err)
			if stale {
				tsSetAdmissions(t, gs, []string{id})
			}
			keeper.RequireValidButForTheMode(t, gs)

			g := initFixture(t)
			require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
			welcomeAt(g, 9*welcomeDay)
			srv := keeper.NewMsgServerImpl(g.keeper)
			g125Farm(t, g, srv, 1, int(r189RegistrationCapPerWindow))
			g125Card(t, g, srv, att, 200, 1)
			got, err := lateMinerErr(t, g, srv, 200, 0)
			require.NoError(t, err, "premise: the card exempts a full window")
			require.Equal(t, id, got)
			addr, _ := g125SeedAccount(t, g, 200)
			_, err = srv.RevokeCards(g.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{addr}})
			require.NoError(t, err)
			require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, g), "premise: no place taken")
			ok, err := g.keeper.WelcomeAdmitted.Has(g.ctx, id)
			require.NoError(t, err)
			require.False(t, ok, "a registration under a card leaves no mark")
			g125RequireWithdrawn(t, g, p, id, "its card gone, without a place")
		})
	}
}

// C2: a newcomer's rules come with its registration, not with the welcome (stake.go::welcomeOf), so a newcomer at
// min_stake keeps the newcomer's entry weight with the registration cap on and no admission mark, which its staked
// registration does not write. The border where the rule shows: the open phase off, which lets Params.Validate put
// the entry weight above min_stake.
func TestTSANewcomerReadsNoAdmission(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	p.OpenPhase = &types.OpenPhaseParams{}
	p.Stake.ZeroStakeDrawWeightUdndr = 2 * p.MinStake
	keeper.RequireValidButForTheMode(t, p, "premise: the cap on, the phase off, the entry weight above min_stake")
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.True(t, p.RegistrationCapOrZero().Enabled, "premise: the cap is on")
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, p.MinStake)
	require.NoError(t, err)
	ok, err := f.keeper.WelcomeAdmitted.Has(f.ctx, id)
	require.NoError(t, err)
	require.False(t, ok, "premise: a staked registration leaves no mark")
	w, _, r := g125Welcome(t, f, p, id)
	require.True(t, r, "premise: drawn under the newcomer rules")
	require.Equal(t, min(2*p.MinStake, p.Stake.DrawCapUdndr), w, "a newcomer at min_stake weighs the entry weight, mark or not")
}

// A card does not take the place of the cap that is off: an identity registered under a card while the cap is
// off is marked as any registration then is, and keeps the welcome when the cap is armed and its card revoked.
func TestTSACardUnderACapOffLeavesTheMark(t *testing.T) {
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	off := p
	off.RegistrationCap = &types.RegistrationCapParams{}
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))
	g125Card(t, f, srv, att, 200, 1)
	id, err := lateMinerErr(t, f, srv, 200, 0)
	require.NoError(t, err)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	addr, _ := g125SeedAccount(t, f, 200)
	_, err = srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{addr}})
	require.NoError(t, err)
	g125RequireWelcomed(t, f, p, id, "entered while the cap was off, its card revoked since")
}

// C1 when the card expires instead of being revoked (the money reviewer of this fix, TestArgentS6StaleMarkCardExpires):
// a stale mark cleared by the registration under the card, the welcome while the card is valid, none after.
func TestTSAStaleMarkDoesNotOutliveAnExpiredCard(t *testing.T) {
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	_, raw := g125SeedAccount(t, f, 200)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	tsSetAdmissions(t, gs, []string{id})

	g := initFixture(t)
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
	welcomeAt(g, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(g.keeper)
	g125Card(t, g, srv, att, 200, 1)
	_, err = lateMinerErr(t, g, srv, 200, 0)
	require.NoError(t, err)
	g125RequireWelcomed(t, g, p, id, "while its card is valid")
	welcomeAt(g, 9*welcomeDay+7200)
	g125RequireWithdrawn(t, g, p, id, "its card expired, without a place")
}
