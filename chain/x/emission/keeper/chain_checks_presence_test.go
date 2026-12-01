package keeper_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	module "github.com/DendraNetwork/dendra-network/chain/x/emission/module"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// presenceSimProject stands in for emission.params.project_addresses, which the mainnet table leaves to the
// key ceremony (its decide text: exactly the four pockets of the project). These four accounts play them.
var presenceSimProject = []sdk.AccAddress{acct("project-validator"), acct("project-treasury"), acct("project-startup"), acct("project-team")}

// presenceSimTable reads the entries of the mainnet genesis table
// (dendra/onchain-staging/mainnet-genesis-table.json): DENDRA_MAINNET_TABLE when it is set, as
// app/genesis_mainnet_decided_table_test.go::TestMainnetGenesisFromTheDecidedTable reads it, and otherwise its
// place in the repository, as app/modelregistry_price_cap_test.go::TestModelPriceCapIsTheTableSupply does. The
// public tree has no dendra/onchain-staging, and there alone the test skips; a tree that holds the directory
// without the table, or a table that does not parse, is red.
func presenceSimTable(t *testing.T) map[string]map[string]json.RawMessage {
	t.Helper()
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		staging := filepath.Join("..", "..", "..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to read", staging)
		}
		path = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the mainnet genesis table")
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	require.NotEmpty(t, tab.Entries, "%s has no entries", path)
	return tab.Entries
}

// presenceSimSet writes v at the path keys of obj, opening the objects on the way.
func presenceSimSet(t *testing.T, obj map[string]any, keys []string, v any) {
	t.Helper()
	for _, k := range keys[:len(keys)-1] {
		next, ok := obj[k].(map[string]any)
		if !ok {
			require.Nilf(t, obj[k], "%s is not an object", k)
			next = map[string]any{}
			obj[k] = next
		}
		obj = next
	}
	obj[keys[len(keys)-1]] = v
}

// presenceSimMainnetParams reads the emission params of the mainnet table as a genesis carries them: every
// emission.params entry written at its path in one JSON object, decoded by the module's codec, the proto
// JSON InitGenesis reads the genesis file with, which refuses a key the params do not have. This package
// cannot run app/genesis_mainnet.go::BuildMainnetGenesis; app/chain_checks_presence_test.go goes through
// it. An entry still to decide must have its stand-in here, a stand-in of an entry the table now decides is
// stale, and every field of the presence params must have its entry, so that none takes the zero of an
// absent key. It returns the params and the Reserve of the table (supply.pockets.reserve_udndr).
func presenceSimMainnetParams(t *testing.T) (types.Params, uint64) {
	t.Helper()
	entries := presenceSimTable(t)
	project := make([]any, 0, len(presenceSimProject))
	for _, a := range presenceSimProject {
		project = append(project, a.String())
	}
	standIns := map[string]any{"emission.params.project_addresses": project}

	var paths []string
	for p := range entries {
		if strings.HasPrefix(p, "emission.params.") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	obj, used := map[string]any{}, map[string]bool{}
	for _, p := range paths {
		e := entries[p]
		var v any
		if _, open := e["decide"]; open {
			s, ok := standIns[p]
			require.Truef(t, ok, "%s is still to decide in the table and has no stand-in here: write how the key ceremony fills it", p)
			used[p] = true
			v = s
		} else {
			raw, ok := e["value"]
			require.Truef(t, ok, "table entry %s holds neither a value nor a decide", p)
			v = raw
		}
		presenceSimSet(t, obj, strings.Split(strings.TrimPrefix(p, "emission.params."), "."), v)
	}
	for p := range standIns {
		require.Truef(t, used[p], "the stand-in of %s is stale: the table decides it now", p)
	}

	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	// The codec writes every field, zeros included: each one is a key the table must hold.
	bz, err := enc.Codec.MarshalJSON(&types.PresenceParams{})
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bz, &fields))
	require.NotEmpty(t, fields)
	for k := range fields {
		require.Containsf(t, entries, "emission.params.presence."+k, "the table does not decide presence.%s, which would read as zero", k)
	}
	for _, k := range []string{"emission.params.model", "emission.params.epoch_blocks"} {
		require.Containsf(t, entries, k, "the table does not decide %s", k)
	}

	bz, err = json.Marshal(obj)
	require.NoError(t, err)
	var p types.Params
	require.NoError(t, enc.Codec.UnmarshalJSON(bz, &p), "the emission params of the table, read by the module codec")
	require.NoError(t, p.Validate())
	// app/genesis_mainnet_pay.go::CheckMainnetPresencePay refuses any other model.
	require.Equal(t, types.EmissionModel_EMISSION_MODEL_PRESENCE, p.Model)
	require.NotNil(t, p.Presence)

	e, ok := entries["supply.pockets.reserve_udndr"]
	require.True(t, ok, "the table has no supply.pockets.reserve_udndr")
	v, ok := e["value"]
	require.True(t, ok, "supply.pockets.reserve_udndr holds no value")
	var s string
	require.NoError(t, json.Unmarshal(v, &s), "supply.pockets.reserve_udndr is a string of digits, as the binary writes an amount")
	reserve, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err, "supply.pockets.reserve_udndr %q", s)
	require.Positive(t, reserve)
	return p, reserve
}

// TestChainChecksEmissionPresenceSimulation runs the model the mainnet genesis must select
// (app/genesis_mainnet_pay.go::CheckMainnetPresencePay), with the emission params of the mainnet table, over
// epochs of x/emission/keeper/presence.go::runPresenceEpoch that pay GPU presence (at the payee, at the share
// of challenges passed), validator and delegator presence (commission, withdraw addresses), the judges from
// their fees and the complement (judge_pay.go::judgesOwed), and the G90 dues, under the single outflow cap,
// with refused transfers and the sweep of coins no counter promises. The account holds every counter of the
// identity: a WorkPool and an AvailPool the presence model never pays, and the judges' fees x/jobs keeps
// sending (judge_pay.go::AddJudgeFees). After every transition the identity holds; after every epoch, the cap,
// the Reserve's account of what left it, what the judges' fees paid, and every coin outside the module is a
// counted payment. The project's accounts are paid nothing. Two Reserves: the table's, and a thousandth of
// it, under which the cap binds at once.
func TestChainChecksEmissionPresenceSimulation(t *testing.T) {
	params, tableReserve := presenceSimMainnetParams(t)
	for _, reserve := range []uint64{tableReserve, tableReserve / 1000} {
		for _, seed := range []int64{1, 42, 4242} {
			t.Run(fmt.Sprintf("reserve=%d/seed=%d", reserve, seed), func(t *testing.T) {
				presenceSimRun(t, params, reserve, seed)
			})
		}
	}
}

// FuzzPresenceEpochBacking holds one epoch of x/emission/keeper/presence.go::runPresenceEpoch to the identity over
// every counter it sums (Reserve, WorkPool, AvailPool, JudgeFees), whatever the account holds. Below their sum
// the epoch defers and nothing moves. At or above it, the coins that leave are what the epoch reports paid, the
// Reserve pays at most the outflow cap and loses exactly what it paid, the judges' fees pay the judges first and
// are never swept, and the surplus is swept whole with the sweep on and left whole with it off. The params are
// presence_test.go::launchPresence with the cap, the judges' complement and cap, and the sweep fuzzed: the
// mainnet table's own values run in TestChainChecksEmissionPresenceSimulation, which needs the table.
func FuzzPresenceEpochBacking(f *testing.F) {
	// reserve, work, avail, judges, balance, GPU stake, delegation, judge shares, G90 due, cap bps, complement bps, judges' cap, sweep
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_006_000), uint64(500*dndr), uint64(10_000*dndr), uint64(2), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_005_999), uint64(500*dndr), uint64(10_000*dndr), uint64(2), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_001_000), uint64(500*dndr), uint64(10_000*dndr), uint64(2), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_123_456), uint64(500*dndr), uint64(10_000*dndr), uint64(2), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_123_456), uint64(500*dndr), uint64(10_000*dndr), uint64(2), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), false)
	f.Add(uint64(18_000_000), uint64(0), uint64(0), uint64(4000), uint64(18_010_000), uint64(900*dndr), uint64(90_000*dndr), uint64(3), uint64(900*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	// No judge seat: the judges' fees outlive the epoch, and the identity must still count them.
	f.Add(uint64(3_000_000_000), uint64(700), uint64(300), uint64(5000), uint64(3_000_006_789), uint64(500*dndr), uint64(10_000*dndr), uint64(0), uint64(50*dndr), uint64(1000), uint64(20000), uint64(300*dndr), true)
	f.Fuzz(func(t *testing.T, reserve, work, avail, judges, balance, stake, deleg, shares, due, capBps, complementBps, judgeCap uint64, sweep bool) {
		reserve %= 10_000_000 * dndr
		work %= 1000 * dndr
		avail %= 1000 * dndr
		judges %= 1000 * dndr
		balance %= 2 * 10_000_000 * dndr // on both sides of the counters' sum
		stake %= 1000 * dndr
		deleg %= 100_000 * dndr
		shares %= 4
		due %= 5000 * dndr
		p := launchPresence()
		p.Presence.OutflowCapBpsPerYear = capBps % 10001
		p.Presence.JudgeComplementBps = complementBps % 100001
		p.Presence.JudgePayCapPerEpoch = judgeCap % (1000 * dndr)
		p.Presence.SweepEnabled = sweep
		fx := newPresenceFixture(t, p, reserve)
		src := &fakeJudges{}
		fx.k.SetJudgePaySource(src)
		require.NoError(t, fx.k.WorkPool.Set(fx.ctx, work))
		require.NoError(t, fx.k.AvailPool.Set(fx.ctx, avail))
		require.NoError(t, fx.k.AddJudgeFees(fx.ctx, judges))
		fx.bank.setBal(fx.ctx, fx.mod, balance)
		fx.staking.delegate(acct("delegator"), fx.addValidator("validator"), deleg)
		fx.src.claims = []types.GPUPresence{claim(acct("gpu"), stake)}
		if shares > 0 {
			src.seats = []types.JudgeSeat{{Payee: acct("judge"), Shares: shares}}
		}
		if due > 0 {
			src.dues = []types.UnwoundDue{{Payee: acct("primary"), Amount: due}}
		}
		required := reserve + work + avail + judges

		ev := fx.epoch(t)
		if balance < required {
			require.Equal(t, "emission_epoch_deferred", ev["type"], "an account that cannot back its counters defers")
			require.Equal(t, reserve, emissionCounter(t, fx.ctx, fx.k.Reserve))
			require.Equal(t, judges, emissionCounter(t, fx.ctx, fx.k.JudgeFees))
			require.Equal(t, balance, fx.bank.bal(fx.ctx, fx.mod))
			require.Zero(t, fx.bank.paidOut(fx.ctx, fx.mod))
			return
		}
		require.Equal(t, "emission_presence_epoch", ev["type"])
		num := func(key string) uint64 {
			v, err := strconv.ParseUint(ev[key], 10, 64)
			require.NoErrorf(t, err, "event attribute %s=%q", key, ev[key])
			return v
		}
		gp, dp, jp, jr, up := num("gpu_paid"), num("delegator_paid"), num("judge_paid"), num("judge_from_reserve"), num("unwound_paid")
		sw, budget := num("swept"), num("cap")
		surplus := balance - required
		if sweep {
			require.Equal(t, surplus, sw, "the sweep takes the surplus whole, and nothing a counter promises")
		} else {
			require.Zero(t, sw)
		}
		require.LessOrEqual(t, gp+dp+jr+up, budget, "one outflow cap for everything the Reserve pays")
		require.LessOrEqual(t, jr, jp)
		require.Equal(t, reserve+sw-gp-dp-jr-up, emissionCounter(t, fx.ctx, fx.k.Reserve), "the Reserve loses what it paid and gains what was swept")
		require.Equal(t, judges-(jp-jr), emissionCounter(t, fx.ctx, fx.k.JudgeFees), "the judges' fees pay the judges first")
		require.Equal(t, work, emissionCounter(t, fx.ctx, fx.k.WorkPool))
		require.Equal(t, avail, emissionCounter(t, fx.ctx, fx.k.AvailPool))
		require.Equal(t, gp+dp+jp+up, fx.bank.paidOut(fx.ctx, fx.mod), "the coins that left are what the epoch reports paid")
		assertEmissionSurplus(t, fx.ctx, fx.k, fx.bank.bal(fx.ctx, fx.mod), surplus-sw)
	})
}

func presenceSimRun(t *testing.T, params types.Params, reserve uint64, seed int64) {
	t.Helper()
	const epochs = 200
	pp := params.PresenceOrZero()
	r := rand.New(rand.NewSource(seed))
	f := newPresenceFixture(t, params, reserve)
	f.src.asSent = true // each claim carries its own share of the challenges passed, zero included
	judges := &fakeJudges{}
	f.k.SetJudgePaySource(judges)
	for i := 0; i < 4; i++ {
		v := f.addValidator(fmt.Sprint("v", i))
		f.staking.vals[v].Commission.Rate = math.LegacyNewDecWithPrec(int64(r.Intn(21)), 2)
	}
	bal := func() uint64 { return f.bank.bal(f.ctx, f.mod) }

	// Every counter of the identity is funded.
	const work, avail = uint64(700_000), uint64(300_000)
	fees := uint64(r.Intn(100)+1) * dndr
	require.NoError(t, f.k.WorkPool.Set(f.ctx, work))
	require.NoError(t, f.k.AvailPool.Set(f.ctx, avail))
	require.NoError(t, f.k.AddJudgeFees(f.ctx, fees))
	f.bank.setBal(f.ctx, f.mod, bal()+work+avail+fees)
	assertEmissionAccounting(t, f.ctx, f.k, bal())

	var pending, out, swept, gpuTotal, delegTotal, judgeTotal, unwoundTotal uint64
	seen := map[string]int{}
	for e := 0; e < epochs; e++ {
		if r.Intn(3) == 0 {
			del := acct(fmt.Sprint("d", r.Intn(30)))
			if r.Intn(10) == 0 {
				del = presenceSimProject[r.Intn(len(presenceSimProject))]
			}
			f.staking.delegate(del, r.Intn(4), uint64(r.Intn(50_000)+1)*dndr)
		}
		f.src.claims = nil
		for i, n := 0, r.Intn(40); i < n; i++ {
			a := acct(fmt.Sprint("g", r.Intn(60)))
			switch r.Intn(20) {
			case 0:
				a = presenceSimProject[r.Intn(len(presenceSimProject))]
			case 1:
				a = acct(fmt.Sprint("d", r.Intn(30))) // a delegator with a GPU claim is paid at its GPU rate only
			}
			f.src.claims = append(f.src.claims, types.GPUPresence{Address: a, OwnStake: uint64(r.Intn(900)) * dndr, PassedPpm: uint64(r.Intn(types.FullPresencePpm + 1))})
		}
		if r.Intn(8) == 0 {
			f.payee.to[string(acct(fmt.Sprint("g", r.Intn(60))))] = acct(fmt.Sprint("payee", r.Intn(5)))
		}
		if r.Intn(8) == 0 {
			f.wd.to[string(acct(fmt.Sprint("d", r.Intn(30))))] = acct(fmt.Sprint("withdraw", r.Intn(5)))
		}
		f.bank.refuse = map[string]bool{}
		if r.Intn(3) == 0 {
			f.bank.refuse[string(acct(fmt.Sprint("g", r.Intn(60))))] = true
		}
		if r.Intn(6) == 0 {
			f.bank.refuse[string(acct(fmt.Sprint("d", r.Intn(30))))] = true
		}
		if r.Intn(6) == 0 {
			f.bank.refuse[string(acct(fmt.Sprint("judge", r.Intn(6))))] = true
		}
		judges.seats = nil
		for i, n := 0, r.Intn(6); i < n; i++ {
			judges.seats = append(judges.seats, types.JudgeSeat{Payee: acct(fmt.Sprint("judge", r.Intn(6))), Shares: uint64(r.Intn(3) + 1)})
		}
		judges.dues = nil
		for i, n := 0, r.Intn(3); i < n; i++ {
			judges.dues = append(judges.dues, types.UnwoundDue{Payee: acct(fmt.Sprint("primary", r.Intn(5))), Amount: uint64(r.Intn(2000)+1) * dndr})
		}
		if r.Intn(3) == 0 {
			// x/jobs sends the judges' share of a job and has it counted in one step.
			fee := uint64(r.Intn(500)+1) * dndr
			f.bank.setBal(f.ctx, f.mod, bal()+fee)
			require.NoError(t, f.k.AddJudgeFees(f.ctx, fee))
			assertEmissionSurplus(t, f.ctx, f.k, bal(), pending)
		}
		if r.Intn(5) == 0 {
			// Coins no counter promises, as the project pockets' staking rewards withdrawn to this account.
			in := uint64(r.Intn(10*int(dndr)) + 1)
			f.bank.setBal(f.ctx, f.mod, bal()+in)
			pending += in
			assertEmissionSurplus(t, f.ctx, f.k, bal(), pending)
		}

		reserveBefore := emissionCounter(t, f.ctx, f.k.Reserve)
		feesBefore := emissionCounter(t, f.ctx, f.k.JudgeFees)
		ev := f.epoch(t)
		require.Equal(t, "emission_presence_epoch", ev["type"], "a backed account never defers")
		num := func(key string) uint64 {
			v, err := strconv.ParseUint(ev[key], 10, 64)
			require.NoErrorf(t, err, "event attribute %s=%q", key, ev[key])
			return v
		}
		gp, dp, jp, jr, up := num("gpu_paid"), num("delegator_paid"), num("judge_paid"), num("judge_from_reserve"), num("unwound_paid")
		sw, budget := num("swept"), num("cap")
		require.Equal(t, pending, sw, "the sweep takes exactly the coins no counter promises")
		pending = 0
		require.LessOrEqual(t, gp+dp+jr+up, budget, "one outflow cap for everything the Reserve pays")
		require.LessOrEqual(t, jp, pp.JudgePayCapPerEpoch, "the judges' own cap")
		require.LessOrEqual(t, jr, jp)
		require.Equal(t, reserveBefore+sw-gp-dp-jr-up, emissionCounter(t, f.ctx, f.k.Reserve), "the Reserve loses what it paid and gains what was swept")
		require.Equal(t, feesBefore-(jp-jr), emissionCounter(t, f.ctx, f.k.JudgeFees), "the judges' fees pay the judges first")
		require.Equal(t, work, emissionCounter(t, f.ctx, f.k.WorkPool), "the presence model pays no pool")
		require.Equal(t, avail, emissionCounter(t, f.ctx, f.k.AvailPool), "the presence model pays no pool")
		assertEmissionAccounting(t, f.ctx, f.k, bal())
		out += gp + dp + jp + up
		swept += sw
		gpuTotal += gp
		delegTotal += dp
		judgeTotal += jp
		unwoundTotal += up
		require.Equal(t, out, f.bank.paidOut(f.ctx, f.mod), "every coin outside the module is a counted payment")

		for key, hit := range map[string]bool{
			"gpu": gp > 0, "delegator": dp > 0, "judge": jp > 0, "judge_from_reserve": jr > 0, "unwound": up > 0, "swept": sw > 0,
			"prorata": ev["prorata"] == "true", "period_closed": ev["period_closed"] == "true", "braked": ev["braked"] == "true",
			"refused": ev["gpu"] == "transfer_failed" || ev["delegator"] == "transfer_failed" || ev["judge"] == "transfer_failed",
		} {
			if hit {
				seen[key]++
			}
		}
	}
	st := f.state(t)
	require.Equal(t, gpuTotal, st.GpuPaidTotal)
	require.Equal(t, delegTotal, st.DelegatorPaidTotal)
	require.Equal(t, swept, st.SweptTotal)
	require.Equal(t, judgeTotal, emissionCounter(t, f.ctx, f.k.JudgePaidTotal))
	require.Equal(t, unwoundTotal, emissionCounter(t, f.ctx, f.k.UnwoundPaidTotal))
	for _, a := range presenceSimProject {
		require.Zerof(t, f.bank.bal(f.ctx, a), "the project account %s is owed nothing", a)
	}
	// A path the simulation never took proves nothing: each one must have run.
	for _, key := range []string{"gpu", "delegator", "judge", "judge_from_reserve", "unwound", "swept", "prorata", "period_closed", "refused"} {
		require.Positivef(t, seen[key], "the simulation never reached %s", key)
	}
	t.Logf("seed=%d reserve=%d epochs=%d paid=%d swept=%d factor_ppm=%d reached=%v", seed, reserve, epochs, out, swept, st.FactorPpm, seen)
}
