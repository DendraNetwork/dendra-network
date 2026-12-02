package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Two follow-ups of the entry into the welcome (G125).
//
//   - A miner that goes under min_stake during the open phase without an entry through the registration cap keeps
//     the welcome's restrictions and gets none of its privileges (stake.go::welcomeAdmitted). It is told so: every
//     fall of its stake that leaves it there emits a welcome_withheld event that names the remedy.
//   - Out of the phase, a newcomer that withdraws under min_stake no longer keeps the entry weight and the cap's
//     jobs beyond its own stake: it has the stricter of the newcomer's bounds and the ordinary ones on its stake.

// tsWithheldEvents is the welcome_withheld events emitted so far for the miner id, by attribute.
func tsWithheldEvents(f *fixture, id string) []map[string]string {
	var out []map[string]string
	for _, e := range sdk.UnwrapSDKContext(f.ctx).EventManager().Events() {
		if e.Type != "welcome_withheld" {
			continue
		}
		attrs := map[string]string{}
		for _, a := range e.Attributes {
			attrs[a.Key] = a.Value
		}
		if attrs["miner_id"] == id {
			out = append(out, attrs)
		}
	}
	return out
}

// A miner staked at min_stake, out of the cap, slashed under it by the authority, is told it has no entry, and
// again when it withdraws the rest; a miner that took its place is not, nor a convicted one, whose welcome the
// conviction withdrew.
func TestTSAMinerLeftWithoutAnEntryIsTold(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	placed, err := lateMinerErr(t, f, srv, 10, 0)
	require.NoError(t, err)
	addr, _ := g125SeedAccount(t, f, 10)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: addr, MinerId: placed, Amount: r189MinStake})
	require.NoError(t, err)
	convicted, err := lateMinerErr(t, f, srv, 40, r189MinStake)
	require.NoError(t, err)

	for _, m := range []string{id, placed} {
		_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: f.authority, MinerId: m})
		require.NoError(t, err)
	}
	require.Less(t, tsStake(t, f, id), p.MinStake, "premise: under min_stake")
	got := tsWithheldEvents(f, id)
	require.Len(t, got, 1, "slashed under min_stake without an entry: told")
	require.Equal(t, math.NewIntFromUint64(tsStake(t, f, id)).String(), got[0]["stake_udndr"])
	require.Equal(t, math.NewIntFromUint64(p.MinStake).String(), got[0]["min_stake_udndr"])
	require.Contains(t, got[0]["remedy"], "stake back to min_stake")
	require.Empty(t, tsWithheldEvents(f, placed), "it took its place: nothing to tell")

	require.NoError(t, tsUnbond(t, f, srv, 200, tsStake(t, f, id)))
	require.Len(t, tsWithheldEvents(f, id), 2, "withdrawn further, still without an entry: told again")

	m, err := f.keeper.Miner.Get(f.ctx, convicted)
	require.NoError(t, err)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, r189SlashLeakBps))
	require.Less(t, tsStake(t, f, convicted), p.MinStake, "premise: under min_stake")
	require.Empty(t, tsWithheldEvents(f, convicted), "a conviction withdrew its welcome, which no place gives back")
}

// Out of the phase, a newcomer registered at min_stake that withdraws its stake keeps the newcomer's cap and its
// audit rate, and no longer the entry weight or the cap's jobs beyond what its own stake covers. Twin: the newcomer
// that keeps min_stake keeps both.
func TestTSANewcomerOutOfThePhaseKeepsNoEntryWeightWithoutItsStake(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, r189WelcomeSeconds+10)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, r189MinStake)
	require.NoError(t, err)
	kept, err := lateMinerErr(t, f, srv, 210, r189MinStake)
	require.NoError(t, err)
	for _, m := range []string{id, kept} {
		w, c, r := g125Welcome(t, f, p, m)
		require.Equal(t, r189ZeroStakeDrawWeight, w, "premise: a newcomer weighs the entry weight")
		require.True(t, c, "premise: a newcomer takes a job of the cap")
		require.True(t, r, "premise: drawn under the newcomer rules")
	}

	require.NoError(t, tsUnbond(t, f, srv, 200, r189MinStake), "premise: out of the phase, no gate")
	g125RequireWithdrawn(t, f, p, id, "a newcomer without its stake, out of the phase")
	_, _, r := g125Welcome(t, f, p, id)
	require.True(t, r, "still drawn under the newcomer rules")
	require.Equal(t, r189NewcomerAuditBps, f.keeper.NewcomerAuditBpsForTest(f.ctx, id), "its audit rate stays")

	w, c, _ := g125Welcome(t, f, p, kept)
	require.Equal(t, r189ZeroStakeDrawWeight, w, "the newcomer that keeps min_stake keeps the entry weight")
	require.True(t, c, "and the cap")
}

// The border: a newcomer at exactly min_stake keeps the newcomer's entry weight, even where that weight is above
// min_stake, which Params.Validate allows with the open phase off.
func TestTSANewcomerAtMinStakeKeepsTheEntryWeight(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	p.OpenPhase = &types.OpenPhaseParams{}
	p.Stake.ZeroStakeDrawWeightUdndr = 2 * p.MinStake
	if err := keeper.ValidateButForTheMode(p); err != nil {
		t.Skipf("no valid params put the entry weight above min_stake: %v", err)
	}
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, p.MinStake)
	require.NoError(t, err)
	w, _, _ := g125Welcome(t, f, p, id)
	require.Equal(t, min(2*p.MinStake, p.Stake.DrawCapUdndr), w, "at min_stake: the entry weight")
}
