package app

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/runtime"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	emissionkeeper "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// These benches run the epoch 16 validator rules on the real x/staking, x/distribution and x/gov of
// the application, wired by depinject as the node wires them: the validator gate is reached through
// the staking message server, and the vote count through the gov keeper's Tally.

const dndrU = int64(1_000_000)

type valWorld struct {
	app   *App
	ctx   sdk.Context
	msgs  stakingtypes.MsgServer
	accts map[string]sdk.AccAddress
}

func newValWorld(t *testing.T, names ...string) *valWorld {
	t.Helper()
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	ctx := app.BaseApp.NewUncachedContext(false, cmtproto.Header{Height: 2, ChainID: "epoch16-validators", Time: time.Unix(1_800_000_000, 0)})
	w := &valWorld{app: app, ctx: ctx, msgs: stakingkeeper.NewMsgServerImpl(app.StakingKeeper), accts: map[string]sdk.AccAddress{}}

	var balances []banktypes.Balance
	total := math.ZeroInt()
	for _, n := range names {
		a := sdk.AccAddress([]byte(fmt.Sprintf("%-20s", n)))
		w.accts[n] = a
		amt := math.NewInt(2_000_000 * dndrU)
		balances = append(balances, banktypes.Balance{Address: a.String(), Coins: sdk.NewCoins(sdk.NewCoin("udndr", amt))})
		total = total.Add(amt)
	}
	app.AuthKeeper.InitGenesis(ctx, *authtypes.DefaultGenesisState())
	for _, n := range names {
		app.AuthKeeper.SetAccount(ctx, app.AuthKeeper.NewAccountWithAddress(ctx, w.accts[n]))
	}
	app.BankKeeper.InitGenesis(ctx, &banktypes.GenesisState{Params: banktypes.DefaultParams(), Balances: balances,
		Supply: sdk.NewCoins(sdk.NewCoin("udndr", total))})
	sp := stakingtypes.DefaultParams()
	sp.BondDenom = "udndr"
	sp.MinCommissionRate = math.LegacyNewDecWithPrec(5, 2)
	sg := stakingtypes.NewGenesisState(sp, nil, nil)
	app.StakingKeeper.InitGenesis(ctx, sg)
	app.DistrKeeper.InitGenesis(ctx, *distrtypes.DefaultGenesisState())
	gg := govv1.DefaultGenesisState()
	gg.Params.MinDeposit = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(1)))
	gg.Params.ExpeditedMinDeposit = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(2)))
	govkeeper.InitGenesis(ctx, app.AuthKeeper, app.BankKeeper, app.GovKeeper, gg)
	return w
}

func (w *valWorld) setEmission(t *testing.T, mut func(p *emissiontypes.Params)) {
	t.Helper()
	p := emissiontypes.DefaultParams()
	mut(&p)
	require.NoError(t, p.Validate())
	require.NoError(t, w.app.EmissionKeeper.Params.Set(w.ctx, p))
}

func (w *valWorld) createValidator(name string, self int64) error {
	op := sdk.ValAddress(w.accts[name])
	msg, err := stakingtypes.NewMsgCreateValidator(op.String(), ed25519.GenPrivKey().PubKey(),
		sdk.NewCoin("udndr", math.NewInt(self*dndrU)), stakingtypes.NewDescription(name, "", "", "", ""),
		stakingtypes.NewCommissionRates(math.LegacyNewDecWithPrec(5, 2), math.LegacyOneDec(), math.LegacyNewDecWithPrec(1, 2)),
		math.OneInt())
	if err != nil {
		return err
	}
	cc, write := w.ctx.CacheContext()
	if _, err := w.msgs.CreateValidator(cc, msg); err != nil {
		return err
	}
	write()
	return nil
}

func (w *valWorld) run(f func(sdk.Context) error) error {
	cc, write := w.ctx.CacheContext()
	if err := f(cc); err != nil {
		return err
	}
	write()
	return nil
}

func (w *valWorld) delegate(del, val string, amt int64) error {
	return w.run(func(c sdk.Context) error {
		_, err := w.msgs.Delegate(c, stakingtypes.NewMsgDelegate(w.accts[del].String(), sdk.ValAddress(w.accts[val]).String(),
			sdk.NewCoin("udndr", math.NewInt(amt*dndrU))))
		return err
	})
}

func (w *valWorld) undelegate(del, val string, amt int64) error {
	return w.run(func(c sdk.Context) error {
		_, err := w.msgs.Undelegate(c, stakingtypes.NewMsgUndelegate(w.accts[del].String(), sdk.ValAddress(w.accts[val]).String(),
			sdk.NewCoin("udndr", math.NewInt(amt*dndrU))))
		return err
	})
}

func (w *valWorld) redelegate(del, from, to string, amt int64) error {
	return w.run(func(c sdk.Context) error {
		_, err := w.msgs.BeginRedelegate(c, stakingtypes.NewMsgBeginRedelegate(w.accts[del].String(), sdk.ValAddress(w.accts[from]).String(),
			sdk.ValAddress(w.accts[to]).String(), sdk.NewCoin("udndr", math.NewInt(amt*dndrU))))
		return err
	})
}

func (w *valWorld) bond(t *testing.T) {
	t.Helper()
	_, err := w.app.StakingKeeper.EndBlocker(w.ctx)
	require.NoError(t, err)
}

func (w *valWorld) requireNoPending(t *testing.T) {
	t.Helper()
	n := 0
	require.NoError(t, w.app.EmissionKeeper.GatePending.Walk(w.ctx, nil, func(collections.Pair[sdk.AccAddress, sdk.ValAddress], math.LegacyDec) (bool, error) {
		n++
		return false, nil
	}))
	require.Zero(t, n, "the gate leaves no record between two messages")
}

func gateParams(project []string, public, external bool) func(*emissiontypes.Params) {
	return func(p *emissiontypes.Params) {
		p.ProjectAddresses = project
		p.ValidatorGate = &emissiontypes.ValidatorGateParams{Enabled: true, PublicDelegationOpen: public,
			ExternalValidatorsOpen: external, ExternalMaxBps: 3333}
	}
}

func TestValidatorGate(t *testing.T) {
	w := newValWorld(t, "project", "external", "public")
	project := []string{w.accts["project"].String()}
	w.setEmission(t, gateParams(project, false, false))

	require.NoError(t, w.createValidator("project", 600_000), "the project's validator bonds")
	w.bond(t)
	require.ErrorContains(t, w.createValidator("external", 100_000), "external validators are closed")
	require.ErrorContains(t, w.delegate("public", "project", 1000), "public delegation is closed")
	require.NoError(t, w.delegate("project", "project", 1000), "the project adds to its own stake")
	w.requireNoPending(t)

	// Public delegation opens; leaving is never refused, even once it closes again.
	w.setEmission(t, gateParams(project, true, false))
	require.NoError(t, w.delegate("public", "project", 50_000))
	w.setEmission(t, gateParams(project, false, false))
	require.NoError(t, w.undelegate("public", "project", 10_000), "a partial exit while public delegation is closed")
	require.ErrorContains(t, w.delegate("public", "project", 1), "public delegation is closed")
	require.NoError(t, w.undelegate("public", "project", 40_000), "a full exit")
	w.requireNoPending(t)

	// External validators open, under a third of the stake.
	w.setEmission(t, gateParams(project, true, true))
	require.NoError(t, w.createValidator("external", 100_000), "100 000 of 701 000 is under a third")
	w.bond(t)
	require.ErrorContains(t, w.delegate("external", "external", 300_000), "external_max_bps", "401 000 of 1 001 000 is above a third")
	require.NoError(t, w.delegate("public", "external", 100_000), "200 000 of 901 000")
	require.ErrorContains(t, w.redelegate("project", "project", "external", 300_000), "external_max_bps",
		"moving project stake to an external validator counts on both sides")
	require.NoError(t, w.undelegate("external", "external", 50_000), "an external validator may always shrink")
	w.requireNoPending(t)

	// External validators closed again: an external validator that exists may not grow its own stake.
	w.setEmission(t, gateParams(project, true, false))
	require.ErrorContains(t, w.delegate("external", "external", 1), "external validators are closed")
	require.NoError(t, w.undelegate("external", "external", 1))

	// The switch: off, the gate refuses nothing.
	w.setEmission(t, func(p *emissiontypes.Params) { p.ProjectAddresses = project })
	require.NoError(t, w.delegate("external", "external", 900_000))
	w.requireNoPending(t)
}

// The bound is strict: external stake may not reach external_max_bps of the stake. With 600 000 DNDR
// of project stake and a bound of 2500 bps, 199 999 DNDR external is under it and 200 000 is on it.
// The project itself may delegate to an external validator while public delegation is closed, and
// that stake counts as external.
func TestValidatorGateBoundIsStrict(t *testing.T) {
	w := newValWorld(t, "project", "external")
	project := []string{w.accts["project"].String()}
	open := func(p *emissiontypes.Params) {
		gateParams(project, false, true)(p)
		p.ValidatorGate.ExternalMaxBps = 2500
	}
	w.setEmission(t, open)
	require.NoError(t, w.createValidator("project", 600_000))
	w.bond(t)
	require.NoError(t, w.createValidator("external", 199_998))
	require.NoError(t, w.delegate("external", "external", 1))
	require.ErrorContains(t, w.delegate("external", "external", 1), "external_max_bps", "200 000 of 800 000 is the bound itself")
	require.ErrorContains(t, w.delegate("project", "external", 1), "external_max_bps", "project stake on an external validator is external")
	require.NoError(t, w.undelegate("external", "external", 10))
	require.NoError(t, w.delegate("project", "external", 5), "the project may bond to an external validator, public delegation closed")
	w.requireNoPending(t)
}

// Project stake counts for the bound only while bonded: a project validator outside the active set
// does not make room for external stake. With one active seat, 600 000 bonded and 100 000 unbonded
// for the project, and the bound at a third, 300 000 external is refused (it would be 30 % if the
// unbonded project stake counted).
func TestValidatorGateCountsOnlyBondedProjectStake(t *testing.T) {
	w := newValWorld(t, "project", "project2", "external")
	sp, err := w.app.StakingKeeper.GetParams(w.ctx)
	require.NoError(t, err)
	sp.MaxValidators = 1
	require.NoError(t, w.app.StakingKeeper.SetParams(w.ctx, sp))
	project := []string{w.accts["project"].String(), w.accts["project2"].String()}
	w.setEmission(t, gateParams(project, false, true))
	require.NoError(t, w.createValidator("project", 600_000))
	require.NoError(t, w.createValidator("project2", 100_000))
	w.bond(t)
	require.NoError(t, w.createValidator("external", 250_000))
	require.ErrorContains(t, w.delegate("external", "external", 50_000), "external_max_bps")
}

// The gate also holds the genesis transactions: x/emission loads its params before genutil delivers
// them (app_config.go), and a refused genesis transaction stops InitChain.
func TestValidatorGateRunsBeforeTheGenesisTransactions(t *testing.T) {
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	order := app.ModuleManager.OrderInitGenesis
	pos := map[string]int{}
	for i, m := range order {
		pos[m] = i
	}
	require.Less(t, pos[stakingtypes.ModuleName], pos[emissiontypes.ModuleName])
	require.Less(t, pos[emissiontypes.ModuleName], pos["genutil"])
}

// voteWorld bonds a project validator, an external one and public delegators, and casts votes.
func voteWorld(t *testing.T, r *rand.Rand) (*valWorld, uint64) {
	t.Helper()
	w := newValWorld(t, "project", "external", "d1", "d2", "d3")
	w.setEmission(t, func(p *emissiontypes.Params) { p.ProjectAddresses = []string{w.accts["project"].String()} })
	require.NoError(t, w.createValidator("project", 600_000+r.Int63n(1000)))
	require.NoError(t, w.createValidator("external", 100_000+r.Int63n(1000)))
	for _, d := range []string{"d1", "d2", "d3"} {
		for _, v := range []string{"project", "external"} {
			if r.Intn(3) != 0 {
				require.NoError(t, w.delegate(d, v, 1+r.Int63n(50_000)))
			}
		}
	}
	w.bond(t)
	gk := w.app.GovKeeper
	prop, err := gk.SubmitProposal(w.ctx, nil, "", "title", "summary", w.accts["d1"], false)
	require.NoError(t, err)
	require.NoError(t, gk.ActivateVotingPeriod(w.ctx, prop))
	options := []govv1.VoteOption{govv1.OptionYes, govv1.OptionNo, govv1.OptionAbstain, govv1.OptionNoWithVeto}
	for _, v := range []string{"project", "external", "d1", "d2", "d3"} {
		if r.Intn(4) == 0 {
			continue
		}
		var opts govv1.WeightedVoteOptions
		if r.Intn(2) == 0 {
			opts = govv1.NewNonSplitVoteOption(options[r.Intn(4)])
		} else {
			opts = govv1.WeightedVoteOptions{govv1.NewWeightedVoteOption(options[r.Intn(4)], math.LegacyNewDecWithPrec(3, 1)),
				govv1.NewWeightedVoteOption(options[r.Intn(4)], math.LegacyNewDecWithPrec(7, 1))}
			if opts[0].Option == opts[1].Option {
				opts = govv1.NewNonSplitVoteOption(opts[0].Option)
			}
		}
		require.NoError(t, gk.AddVote(w.ctx, prop.Id, w.accts[v], opts, ""))
	}
	return w, prop.Id
}

func tallyWith(t *testing.T, w *valWorld, k *govkeeper.Keeper, id uint64) govv1.TallyResult {
	t.Helper()
	return tallyVerdict(t, w, k, id).res
}

// tallyOutcome is what x/gov's Tally decides: whether the proposal passes, whether the deposits burn, and the
// counted results.
type tallyOutcome struct {
	passes, burn bool
	res          govv1.TallyResult
}

func tallyVerdict(t *testing.T, w *valWorld, k *govkeeper.Keeper, id uint64) tallyOutcome {
	t.Helper()
	cc, _ := w.ctx.CacheContext() // a tally removes the votes: each count reads them in its own copy
	prop, err := k.Proposals.Get(cc, id)
	require.NoError(t, err)
	passes, burn, res, err := k.Tally(cc, prop)
	require.NoError(t, err)
	return tallyOutcome{passes, burn, res}
}

// With the switch off, the count supplied to x/gov gives what the SDK's own count gives, on random
// delegations and weighted votes, validators voting for their delegators included: the same results and the
// same decision, the quorum included, since x/gov measures it against the power the count returns.
func TestVoteResultsMatchTheSDKCount(t *testing.T) {
	for seed := int64(1); seed <= 12; seed++ {
		r := rand.New(rand.NewSource(seed))
		w, id := voteWorld(t, r)
		a := w.app
		sdkGov := govkeeper.NewKeeper(a.appCodec, runtime.NewKVStoreService(a.GetKey(govtypes.StoreKey)), a.AuthKeeper, a.BankKeeper,
			a.DistrKeeper, a.MsgServiceRouter(), govtypes.DefaultConfig(), authtypes.NewModuleAddress(govtypes.ModuleName).String(),
			govkeeper.NewDefaultCalculateVoteResultsAndVotingPower(a.StakingKeeper))
		require.Equal(t, tallyVerdict(t, w, sdkGov, id), tallyVerdict(t, w, a.GovKeeper, id), "seed %d", seed)

		// The two functions themselves, all four outputs: the power that voted, the bonded power the quorum is
		// measured against, the results and the error.
		count := func(fn govkeeper.CalculateVoteResultsAndVotingPowerFn) []any {
			cc, _ := w.ctx.CacheContext()
			prop, err := a.GovKeeper.Proposals.Get(cc, id)
			require.NoError(t, err)
			voted, bonded, res, err := fn(cc, *a.GovKeeper, prop)
			return []any{voted.String(), bonded.String(), res, err}
		}
		sdkOut := count(govkeeper.NewDefaultCalculateVoteResultsAndVotingPower(a.StakingKeeper))
		require.Equal(t, sdkOut, count(a.calculateVoteResults), "seed %d", seed)
		require.NotEqual(t, "0", sdkOut[1], "premise: the world has bonded power")
	}
}

// With the switch on, only the project's own delegations count; every other vote is removed uncounted.
func TestProjectOnlyTally(t *testing.T) {
	w := newValWorld(t, "project", "external", "public")
	w.setEmission(t, func(p *emissiontypes.Params) {
		p.ProjectAddresses = []string{w.accts["project"].String()}
		p.Governance = &emissiontypes.GovernanceParams{ProjectOnlyTally: true}
	})
	require.NoError(t, w.createValidator("project", 600_000))
	require.NoError(t, w.createValidator("external", 100_000))
	require.NoError(t, w.delegate("public", "project", 50_000))
	require.NoError(t, w.delegate("public", "external", 20_000))
	w.bond(t)
	gk := w.app.GovKeeper
	prop, err := gk.SubmitProposal(w.ctx, nil, "", "title", "summary", w.accts["public"], false)
	require.NoError(t, err)
	require.NoError(t, gk.ActivateVotingPeriod(w.ctx, prop))
	require.NoError(t, gk.AddVote(w.ctx, prop.Id, w.accts["project"], govv1.NewNonSplitVoteOption(govv1.OptionYes), ""))
	require.NoError(t, gk.AddVote(w.ctx, prop.Id, w.accts["external"], govv1.NewNonSplitVoteOption(govv1.OptionNoWithVeto), ""))
	require.NoError(t, gk.AddVote(w.ctx, prop.Id, w.accts["public"], govv1.NewNonSplitVoteOption(govv1.OptionNo), ""))

	cc, _ := w.ctx.CacheContext()
	passes, _, res, err := gk.Tally(cc, prop)
	require.NoError(t, err)
	require.Equal(t, math.NewInt(650_000*dndrU).String(), res.YesCount,
		"the project's stake, and the public delegation to its validator, whose own vote no longer counts")
	require.Equal(t, "0", res.NoCount, "the public delegator's vote is not counted")
	require.Equal(t, "0", res.NoWithVetoCount, "nor the external validator's")
	require.True(t, passes, "650 000 of 770 000 bonded reaches the quorum")
	n := 0
	require.NoError(t, gk.Votes.Walk(cc, collections.NewPrefixedPairRange[uint64, sdk.AccAddress](prop.Id),
		func(collections.Pair[uint64, sdk.AccAddress], govv1.Vote) (bool, error) { n++; return false, nil }))
	require.Zero(t, n, "uncounted votes are removed like counted ones")

	// Off, the same votes count as the SDK counts them.
	w.setEmission(t, func(p *emissiontypes.Params) { p.ProjectAddresses = []string{w.accts["project"].String()} })
	cc, _ = w.ctx.CacheContext()
	_, _, res, err = gk.Tally(cc, prop)
	require.NoError(t, err)
	require.Equal(t, math.NewInt(70_000*dndrU).String(), res.NoCount)
	require.Equal(t, math.NewInt(100_000*dndrU).String(), res.NoWithVetoCount)
}

// Public stake delegated to the project's validators follows their vote, so it cannot dilute the
// project out of the quorum: 600 000 of project stake and 1 500 000 public on the project's validator.
func TestProjectOnlyTallyIsNotDilutedByPublicDelegation(t *testing.T) {
	w := newValWorld(t, "project", "public")
	w.setEmission(t, func(p *emissiontypes.Params) {
		p.ProjectAddresses = []string{w.accts["project"].String()}
		p.Governance = &emissiontypes.GovernanceParams{ProjectOnlyTally: true}
	})
	require.NoError(t, w.createValidator("project", 600_000))
	require.NoError(t, w.delegate("public", "project", 1_500_000))
	w.bond(t)
	gk := w.app.GovKeeper
	prop, err := gk.SubmitProposal(w.ctx, nil, "", "title", "summary", w.accts["public"], false)
	require.NoError(t, err)
	require.NoError(t, gk.ActivateVotingPeriod(w.ctx, prop))
	require.NoError(t, gk.AddVote(w.ctx, prop.Id, w.accts["project"], govv1.NewNonSplitVoteOption(govv1.OptionYes), ""))
	cc, _ := w.ctx.CacheContext()
	passes, _, res, err := gk.Tally(cc, prop)
	require.NoError(t, err)
	require.True(t, passes)
	require.Equal(t, math.NewInt(2_100_000*dndrU).String(), res.YesCount)
}

// Turning the project-only count on by a params message is refused while the project could not meet
// the quorum: it would lock governance for good.
func TestProjectOnlyTallyRefusedWithoutTheQuorum(t *testing.T) {
	w := newValWorld(t, "project", "public", "pocket")
	require.NoError(t, w.createValidator("public", 600_000))
	require.NoError(t, w.createValidator("project", 100_000))
	w.bond(t)
	ms := emissionkeeper.NewMsgServerImpl(w.app.EmissionKeeper)
	gov := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	msg := func(project ...string) *emissiontypes.MsgUpdateParams {
		p := emissiontypes.DefaultParams()
		for _, n := range project {
			p.ProjectAddresses = append(p.ProjectAddresses, w.accts[n].String())
		}
		p.Governance = &emissiontypes.GovernanceParams{ProjectOnlyTally: true}
		return &emissiontypes.MsgUpdateParams{Authority: gov, Params: p}
	}
	_, err := ms.UpdateParams(w.ctx, msg("pocket"))
	require.ErrorContains(t, err, "under the quorum", "an address with no stake at all")
	_, err = ms.UpdateParams(w.ctx, msg("project"))
	require.ErrorContains(t, err, "under the quorum", "100 000 of 700 000 is under 33.4 %")
	// The project's delegation to a validator outside the project counts too: 100 000 on its own
	// validator and 300 000 on the other one.
	require.NoError(t, w.delegate("project", "public", 300_000))
	w.bond(t)
	_, err = ms.UpdateParams(w.ctx, msg("project", "pocket"))
	require.NoError(t, err, "400 000 of 1 000 000 meets the quorum")
	var seen bool
	for _, ev := range w.ctx.EventManager().Events() {
		if ev.Type == "emission_params_updated" {
			seen = true
		}
	}
	require.True(t, seen, "the switches of a params change are reported")
}
