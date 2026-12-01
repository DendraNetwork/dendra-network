package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The mainnet genesis builder is exercised on fabricated inputs: test addresses, test amounts and a test
// conversion list. None of them is a mainnet value; the real table follows G1 and the real list E6 and E8.

const mainnetTestChainID = "dendra-test-1"

var mainnetTestTime = time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)

// Test amounts, in udndr. They add up to the total supply of the test table; the conversion is taken from the
// community pocket.
var mainnetTestPockets = map[string]int64{
	PocketReserve:   3_000_000_000_000,
	PocketCommunity: 2_800_000_000_000,
	PocketTreasury:  2_000_000_000_000,
	PocketStartup:   1_000_000_000_000,
	PocketValidator: 700_000_000_000,
	PocketTeam:      500_000_000_000,
}

// Test locks of the vesting pockets, in the shape of the example table: startup 200 000 DNDR free then 24
// periods, team 100 000 free then 12, treasury 20 % free then 24, each period 30 days. Every locked part leaves a
// remainder when divided by its periods, so the bench sees where the remainder goes.
var mainnetTestVesting = map[string]mainnetTestLock{
	PocketTreasury: {free: 400_000_000_000, periods: 24},
	PocketStartup:  {free: 200_000_000_000, periods: 24},
	PocketTeam:     {free: 100_000_000_000, periods: 12},
}

type mainnetTestLock struct{ free, periods int64 }

const (
	mainnetTestSupply = 10_000_000_000_000
	mainnetTestCap    = 3_000_000_000
	mainnetTestBond   = 600_000_000_000
	mainnetTestPeriod = 30 * 24 * 60 * 60 // seconds
	// mainnetTestTreasuryBond is what the treasury bonds to the project validator at genesis, the example table's
	// 1 500 000 DNDR.
	mainnetTestTreasuryBond = 1_500_000_000_000
)

func testAccount(seed string) string {
	h := sha256.Sum256([]byte(seed))
	return sdk.AccAddress(h[:20]).String()
}

type mainnetFixture struct {
	app      *App
	defaults map[string]json.RawMessage
	chk      MainnetChecks
	table    map[string]any
	list     map[string]any
	valKey   *secp256k1.PrivKey
	// startupKey signs for the startup pocket, which the vesting bench spends from.
	startupKey *secp256k1.PrivKey
	// treasuryKey signs the treasury's MsgDelegate gentx.
	treasuryKey *secp256k1.PrivKey
	// listRaw, when set, replaces the encoding of list (for byte-level sabotage).
	listRaw []byte
	// sha and total, when set, replace the digest and total derived from the list.
	sha, total string
	// bondDenom, when set, is the denom the gentx bonds in.
	bondDenom string
	// gentxFee is the fee the gentx pays, none by default.
	gentxFee sdk.Coins
	// gentxChainID, when set, is the chain id the gentx is signed for.
	gentxChainID string
}

func newMainnetFixture(t *testing.T) *mainnetFixture {
	t.Helper()
	a := newGuardAppOn(t, dbm.NewMemDB(), mainnetTestChainID, nil)
	f := &mainnetFixture{app: a, defaults: map[string]json.RawMessage(a.DefaultGenesis())}
	// The genutil basic of AppConfig, whose gentx rule the client command line also uses.
	basics := module.NewBasicManagerFromManager(a.ModuleManager, map[string]module.AppModuleBasic{
		genutiltypes.ModuleName: appConfigBasics(t)[genutiltypes.ModuleName],
	})
	f.chk = MainnetChecks{
		ValidateGenesis: func(s map[string]json.RawMessage) error { return basics.ValidateGenesis(a.AppCodec(), a.TxConfig(), s) },
		DecodeTx:        func(bz []byte) (sdk.Tx, error) { return a.TxConfig().TxJSONDecoder()(bz) },
	}
	f.valKey = secp256k1.GenPrivKeyFromSecret([]byte("mainnet test validator"))
	f.startupKey = secp256k1.GenPrivKeyFromSecret([]byte("mainnet test startup"))
	f.treasuryKey = secp256k1.GenPrivKeyFromSecret([]byte("mainnet test treasury"))

	pockets := map[string]any{}
	for role, amt := range mainnetTestPockets {
		p := map[string]any{"amount_udndr": sdkmath.NewInt(amt).String()}
		if role != PocketReserve && role != PocketCommunity {
			p["address"] = testAccount("pocket " + role)
		}
		if lock, ok := mainnetTestVesting[role]; ok {
			p["vesting"] = map[string]any{"free_udndr": sdkmath.NewInt(lock.free).String(), "periods": lock.periods,
				"period_seconds": mainnetTestPeriod}
		}
		pockets[role] = p
	}
	pockets[PocketValidator].(map[string]any)["address"] = sdk.AccAddress(f.valKey.PubKey().Address()).String()
	pockets[PocketStartup].(map[string]any)["address"] = sdk.AccAddress(f.startupKey.PubKey().Address()).String()
	pockets[PocketTreasury].(map[string]any)["address"] = sdk.AccAddress(f.treasuryKey.PubKey().Address()).String()
	pockets[PocketTreasury].(map[string]any)["genesis_bond_udndr"] = sdkmath.NewInt(mainnetTestTreasuryBond).String()
	pockets[PocketValidator].(map[string]any)["genesis_bond_udndr"] = sdkmath.NewInt(mainnetTestBond).String()

	params := map[string]any{}
	for _, path := range mainnetParamPaths {
		raw, err := appStatePath(f.defaults, path)
		require.NoError(t, err)
		var v map[string]any
		require.NoError(t, json.Unmarshal(raw, &v))
		params[path] = v
	}
	params["jobs.params"].(map[string]any)["team_address"] = pockets[PocketTeam].(map[string]any)["address"]
	// IBC closed at genesis (R225, genesis_mainnet_ibc.go): the binary's defaults open all of it.
	params["interchainaccounts.host_genesis_state.params"] = map[string]any{"host_enabled": false, "allow_messages": []any{}}
	params["interchainaccounts.controller_genesis_state.params"] = map[string]any{"controller_enabled": false}
	params["transfer.params"] = map[string]any{"send_enabled": false, "receive_enabled": false}
	// Epoch 16: sealed juries and G90 at the decided rate (genesis_mainnet_judges.go).
	jp := params["jobs.params"].(map[string]any)
	jp["sealed_verdicts"] = true
	jp["verdict_commit_blocks"] = "120"
	jp["verdict_reveal_blocks"] = "60"
	jp["audit_max_rounds"] = "2"
	jp["unwound_honest_pay_bps"] = "5000"
	params["staking.params"].(map[string]any)["bond_denom"] = MainnetDenom
	params["gov.params"].(map[string]any)["min_deposit"] = []any{map[string]any{"denom": MainnetDenom, "amount": "10000000"}}
	params["gov.params"].(map[string]any)["expedited_min_deposit"] = []any{map[string]any{"denom": MainnetDenom, "amount": "50000000"}}
	// The validator economy of the launch (app/validator_economy.go::CheckLaunchValidatorEconomy), the project
	// addresses the four pockets of the project.
	params["staking.params"].(map[string]any)["min_commission_rate"] = "0.050000000000000000"
	params["staking.params"].(map[string]any)["unbonding_time"] = "1209600s"
	params["distribution.params"].(map[string]any)["community_tax"] = "0.050000000000000000"
	em := params["emission.params"].(map[string]any)
	em["project_addresses"] = []any{pockets[PocketValidator].(map[string]any)["address"], pockets[PocketTreasury].(map[string]any)["address"],
		pockets[PocketStartup].(map[string]any)["address"], pockets[PocketTeam].(map[string]any)["address"]}
	em["governance"] = map[string]any{"project_only_tally": true}
	em["validator_gate"] = map[string]any{"enabled": true, "public_delegation_open": false,
		"external_validators_open": false, "external_max_bps": "3333"}
	// The mainnet pays by the presence model (genesis_mainnet_pay.go::CheckMainnetPresencePay), GPU presence
	// measured by availability challenges every 10 blocks over an epoch of 240 (R169, CheckPresenceCadence).
	em["model"] = "EMISSION_MODEL_PRESENCE"
	em["epoch_blocks"] = "240"
	em["presence"] = map[string]any{"gpu_enabled": true, "gpu_rate_per_epoch": "300000", "gpu_stake_cap": "500000000",
		"period_epochs": "90", "periods_per_year": "4", "outflow_cap_bps_per_year": "1000"}
	params["jobs.params"].(map[string]any)["avail_epoch_blocks"] = "10"

	var cons map[string]any
	bz, err := cmtjson.Marshal(cmttypes.DefaultConsensusParams()) // the form a genesis file writes
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(bz, &cons))

	f.table = map[string]any{
		"chain_id":             mainnetTestChainID,
		"genesis_time":         mainnetTestTime.Format(time.RFC3339Nano),
		"initial_height":       1,
		"total_supply_udndr":   sdkmath.NewInt(mainnetTestSupply).String(),
		"pockets":              pockets,
		"conversion":           map[string]any{"funded_by": PocketCommunity, "cap_udndr": sdkmath.NewInt(mainnetTestCap).String()},
		"params":               params,
		"consensus_params":     cons,
		"modelregistry_models": mainnetTestModels(),
	}
	params["jobs.params"].(map[string]any)["enforce_model_registry"] = true
	f.list = map[string]any{
		"schema":            2,
		"payer":             testAccount("season payer"),
		"season_end_height": 2_000_000,
		"last_day":          31,
		"paid_udndr": map[string]any{
			testAccount("participant a"): 1_000_000_000,
			testAccount("participant b"): 1_500_000_000,
			testAccount("participant c"): 150_000_000,
		},
		"total_paid_udndr":          2_650_000_000,
		"set_aside_udndr":           map[string]any{},
		"total_set_aside_udndr":     0,
		"rankings_total_paid_udndr": 2_650_000_000,
		"rankings_sha256":           map[string]any{},
		"payments":                  []any{},
		"amendments":                []any{},
		"total_amended_udndr":       0,
	}
	return f
}

// stableBytes is final_season_payout.py::stable_bytes: sorted keys, one space of indent, one trailing newline.
func stableBytes(t *testing.T, v any) []byte {
	t.Helper()
	bz, err := json.MarshalIndent(v, "", " ")
	require.NoError(t, err)
	return append(bz, '\n')
}

func (f *mainnetFixture) inputs(t *testing.T) MainnetInputs {
	t.Helper()
	table, err := json.Marshal(f.table)
	require.NoError(t, err)
	list := f.listRaw
	if list == nil {
		list = stableBytes(t, f.list)
	}
	sum := sha256.Sum256(list)
	in := MainnetInputs{Table: table, List: list, ListSHA256: hex.EncodeToString(sum[:]), ListTotalUdndr: "2650000000"}
	if f.sha != "" {
		in.ListSHA256 = f.sha
	}
	if f.total != "" {
		in.ListTotalUdndr = f.total
	}
	return in
}

func (f *mainnetFixture) build(t *testing.T) (*genutiltypes.AppGenesis, error) {
	t.Helper()
	return BuildMainnetGenesis(f.app.AppCodec(), f.defaults, f.inputs(t), f.chk)
}

func (f *mainnetFixture) pocket(role string) map[string]any {
	return f.table["pockets"].(map[string]any)[role].(map[string]any)
}

// address is where a pocket's coins are held: a module account for the reserve and the community pocket, which the
// table gives no address, the table's address for the others.
func (f *mainnetFixture) address(role string) string {
	switch role {
	case PocketReserve:
		return authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
	case PocketCommunity:
		return authtypes.NewModuleAddress(distrtypes.ModuleName).String()
	}
	return f.pocket(role)["address"].(string)
}

func (f *mainnetFixture) vesting(role string) map[string]any {
	return f.pocket(role)["vesting"].(map[string]any)
}

func (f *mainnetFixture) param(path string) map[string]any {
	return f.table["params"].(map[string]any)[path].(map[string]any)
}

func (f *mainnetFixture) paid() map[string]any { return f.list["paid_udndr"].(map[string]any) }

// gentx is a MsgCreateValidator of the validator pocket, signed by its key for the genesis (account 0,
// sequence 0, the numbers the ante handler checks at height 0).
func (f *mainnetFixture) gentx(t *testing.T, bond int64, consKey *ed25519.PrivKey) json.RawMessage {
	t.Helper()
	denom := MainnetDenom
	if f.bondDenom != "" {
		denom = f.bondDenom
	}
	msg, err := stakingtypes.NewMsgCreateValidator(
		sdk.ValAddress(f.valKey.PubKey().Address()).String(), consKey.PubKey(),
		sdk.NewCoin(denom, sdkmath.NewInt(bond)), stakingtypes.NewDescription("test", "", "", "", ""),
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)),
		sdkmath.OneInt())
	require.NoError(t, err)
	chainID := mainnetTestChainID
	if f.gentxChainID != "" {
		chainID = f.gentxChainID
	}
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), f.app.TxConfig(), []sdk.Msg{msg}, f.gentxFee,
		simtestutil.DefaultGenTxGas, chainID, []uint64{0}, []uint64{0}, f.valKey)
	require.NoError(t, err)
	bz, err := f.app.TxConfig().TxJSONEncoder()(tx)
	require.NoError(t, err)
	return bz
}

// unsignedGentx is the validator pocket's MsgCreateValidator with a fee payer or a fee granter set. It is not
// signed: the verification decodes a gentx and never checks its signature, which InitChain does.
func (f *mainnetFixture) unsignedGentx(t *testing.T, consKey *ed25519.PrivKey, payer, granter sdk.AccAddress) json.RawMessage {
	t.Helper()
	msg, err := stakingtypes.NewMsgCreateValidator(
		sdk.ValAddress(f.valKey.PubKey().Address()).String(), consKey.PubKey(),
		sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestBond)), stakingtypes.NewDescription("test", "", "", "", ""),
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)),
		sdkmath.OneInt())
	require.NoError(t, err)
	b := f.app.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(msg))
	if payer != nil {
		b.SetFeePayer(payer)
	}
	if granter != nil {
		b.SetFeeGranter(granter)
	}
	bz, err := f.app.TxConfig().TxJSONEncoder()(b.GetTx())
	require.NoError(t, err)
	return bz
}

// valoper is the validator the validator pocket's gentx creates.
func (f *mainnetFixture) valoper() string {
	return sdk.ValAddress(f.valKey.PubKey().Address()).String()
}

// delegation is a MsgDelegate gentx signed by key for the genesis (account 0, sequence 0), for the chain id the
// fixture signs gentxs for.
func (f *mainnetFixture) delegation(t *testing.T, key *secp256k1.PrivKey, valoper string, amount sdk.Coin, fee sdk.Coins) json.RawMessage {
	t.Helper()
	msg := stakingtypes.NewMsgDelegate(sdk.AccAddress(key.PubKey().Address()).String(), valoper, amount)
	chainID := mainnetTestChainID
	if f.gentxChainID != "" {
		chainID = f.gentxChainID
	}
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(2)), f.app.TxConfig(), []sdk.Msg{msg}, fee,
		simtestutil.DefaultGenTxGas, chainID, []uint64{0}, []uint64{0}, key)
	require.NoError(t, err)
	bz, err := f.app.TxConfig().TxJSONEncoder()(tx)
	require.NoError(t, err)
	return bz
}

// treasuryDelegation is the treasury's gentx of the table: genesis_bond_udndr to the validator pocket's validator.
func (f *mainnetFixture) treasuryDelegation(t *testing.T) json.RawMessage {
	t.Helper()
	return f.delegation(t, f.treasuryKey, f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)), nil)
}

// genTxs are the gentxs of the launch in their order of delivery: the validator pocket's MsgCreateValidator, then the
// treasury's MsgDelegate.
func (f *mainnetFixture) genTxs(t *testing.T, consKey *ed25519.PrivKey) []json.RawMessage {
	t.Helper()
	return []json.RawMessage{f.gentx(t, mainnetTestBond, consKey), f.treasuryDelegation(t)}
}

// unsignedTx holds msgs with a fee payer or a fee granter set, unsigned like unsignedGentx.
func (f *mainnetFixture) unsignedTx(t *testing.T, payer, granter sdk.AccAddress, msgs ...sdk.Msg) json.RawMessage {
	t.Helper()
	b := f.app.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(msgs...))
	if payer != nil {
		b.SetFeePayer(payer)
	}
	if granter != nil {
		b.SetFeeGranter(granter)
	}
	bz, err := f.app.TxConfig().TxJSONEncoder()(b.GetTx())
	require.NoError(t, err)
	return bz
}

// withGenTxs returns the genesis with its genutil.gen_txs replaced, the step collect-gentxs performs.
func (f *mainnetFixture) withGenTxs(t *testing.T, gen *genutiltypes.AppGenesis, txs ...json.RawMessage) *genutiltypes.AppGenesis {
	t.Helper()
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	g := genutiltypes.GenesisState{GenTxs: txs}
	var err error
	state[genutiltypes.ModuleName], err = f.app.AppCodec().MarshalJSON(&g)
	require.NoError(t, err)
	out := *gen
	out.AppState, err = json.Marshal(state)
	require.NoError(t, err)
	return &out
}

func (f *mainnetFixture) verify(t *testing.T, gen *genutiltypes.AppGenesis, requireGenTx bool) error {
	t.Helper()
	return VerifyMainnetGenesis(f.app.AppCodec(), f.defaults, f.inputs(t), f.chk, gen, requireGenTx)
}

// A built genesis, its gentxs collected, starts a chain whose state is the table and the list: the supply, each
// pocket, each conversion entry, nothing else holding coins, and the emission state at the initial supply.
func TestMainnetGenesisStartsAChainWithTheTableAndTheList(t *testing.T) {
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	gen = f.withGenTxs(t, gen, f.genTxs(t, consKey)...)
	require.NoError(t, f.verify(t, gen, true))
	require.Empty(t, gen.Consensus.Params.Authority.Authority, "no consensus authority: x/gov stays the authority of every module")

	cmtPub, err := cryptocodec.ToCmtPubKeyInterface(consKey.PubKey())
	require.NoError(t, err)
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(cmtPub, (mainnetTestBond+mainnetTestTreasuryBond)/1_000_000)})
	c := startGenesisChain(t, f.app, mainnetTestChainID, gen, valSet)
	ctx := c.headCtx()

	require.Equal(t, sdkmath.NewInt(mainnetTestSupply), f.app.BankKeeper.GetSupply(ctx, MainnetDenom).Amount, "total supply")

	want := map[string]sdkmath.Int{}
	for role, amt := range mainnetTestPockets {
		want[f.address(role)] = sdkmath.NewInt(amt)
	}
	want[f.address(PocketCommunity)] = sdkmath.NewInt(mainnetTestPockets[PocketCommunity] - 2_650_000_000)
	want[f.pocket(PocketValidator)["address"].(string)] = sdkmath.NewInt(mainnetTestPockets[PocketValidator] - mainnetTestBond)
	want[f.pocket(PocketTreasury)["address"].(string)] = sdkmath.NewInt(mainnetTestPockets[PocketTreasury] - mainnetTestTreasuryBond)
	want[authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String()] = sdkmath.NewInt(mainnetTestBond + mainnetTestTreasuryBond)
	for addr, amt := range f.paid() {
		want[addr] = sdkmath.NewInt(int64(amt.(int)))
	}
	got := map[string]sdkmath.Int{}
	f.app.BankKeeper.IterateAllBalances(ctx, func(addr sdk.AccAddress, coin sdk.Coin) bool {
		require.Equal(t, MainnetDenom, coin.Denom)
		got[addr.String()] = coin.Amount
		return false
	})
	require.Equal(t, len(want), len(got), "the accounts holding coins are the six pockets, the bonded pool and the list, and nothing else")
	for addr, amt := range want {
		require.True(t, amt.Equal(got[addr]), "balance of %s: %s, want %s", addr, got[addr], amt)
	}

	reserve, err := f.app.EmissionKeeper.Reserve.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(mainnetTestPockets[PocketReserve]), reserve)
	last, err := f.app.EmissionKeeper.LastSupply.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(mainnetTestSupply), last, "last_supply starts at the initial supply")
	acc := f.app.AuthKeeper.GetAccount(ctx, authtypes.NewModuleAddress(emissiontypes.ModuleName))
	_, isModule := acc.(sdk.ModuleAccountI)
	require.True(t, isModule, "the reserve is held by the emission module account")

	for _, role := range []string{PocketValidator, PocketTreasury, PocketStartup, PocketTeam} {
		addr, err := sdk.AccAddressFromBech32(f.pocket(role)["address"].(string))
		require.NoError(t, err)
		withdraw, err := f.app.DistrKeeper.GetDelegatorWithdrawAddr(ctx, addr)
		require.NoError(t, err)
		require.Equal(t, authtypes.NewModuleAddress(emissiontypes.ModuleName).String(), withdraw.String(),
			"the %s pocket withdraws its staking rewards to the emission module account", role)
	}
	ep, err := f.app.EmissionKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.True(t, ep.ValidatorGateOrZero().Enabled, "the validator gate is on from the first block")
}

// Every project address of the table withdraws its staking rewards to the emission module account, one entry each,
// in the order of their addresses, whatever order the table lists them in.
func TestMainnetGenesisWritesTheProjectWithdrawAddresses(t *testing.T) {
	f := newMainnetFixture(t)
	var project []string
	for _, role := range []string{PocketValidator, PocketTreasury, PocketStartup, PocketTeam} {
		project = append(project, f.pocket(role)["address"].(string))
	}
	sort.Sort(sort.Reverse(sort.StringSlice(project)))
	listed := make([]any, len(project))
	for i, a := range project {
		listed[i] = a
	}
	f.param("emission.params")["project_addresses"] = listed
	gen, err := f.build(t)
	require.NoError(t, err)

	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	var dist distrtypes.GenesisState
	require.NoError(t, f.app.AppCodec().UnmarshalJSON(state[distrtypes.ModuleName], &dist))
	emission := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
	sort.Strings(project)
	want := make([]distrtypes.DelegatorWithdrawInfo, len(project))
	for i, a := range project {
		want[i] = distrtypes.DelegatorWithdrawInfo{DelegatorAddress: a, WithdrawAddress: emission}
	}
	require.Equal(t, want, dist.DelegatorWithdrawInfos)
}

// The built app state holds the modules of the binary's default genesis and no other: the builder names no module
// of its own, so a module the binary drops (x/group, x/nft, x/circuit, x/params) leaves the genesis with it.
func TestMainnetGenesisHoldsTheModulesOfTheBinary(t *testing.T) {
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	got := make([]string, 0, len(state))
	for k := range state {
		got = append(got, k)
	}
	want := make([]string, 0, len(f.defaults))
	for k := range f.defaults {
		want = append(want, k)
	}
	sort.Strings(got)
	sort.Strings(want)
	require.Equal(t, want, got)
}

// InitChainMainnetGenesis delivers the gentxs as a node would: a gentx signed for another chain id passes the
// file comparison and is refused there, the treasury's delegation as much as the validator's gentx, and a good file
// gives one validator and the same app hash every run.
func TestMainnetInitChainCheck(t *testing.T) {
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	good := f.withGenTxs(t, gen, f.genTxs(t, consKey)...)
	a, err := InitChainMainnetGenesis(good)
	require.NoError(t, err)
	require.Equal(t, 1, a.Validators)
	require.Len(t, a.AppHash, 32)
	b, err := InitChainMainnetGenesis(good)
	require.NoError(t, err)
	require.Equal(t, a.AppHash, b.AppHash, "the same file gives the same app hash")

	f2 := *f
	f2.gentxChainID = "dendra-other-1"
	for name, txs := range map[string][]json.RawMessage{
		"the validator's gentx": {f2.gentx(t, mainnetTestBond, consKey), f.treasuryDelegation(t)},
		"the treasury's gentx":  {f.gentx(t, mainnetTestBond, consKey), f2.treasuryDelegation(t)},
	} {
		other := f.withGenTxs(t, gen, txs...)
		require.NoError(t, f.verify(t, other, true), "%s signed for another chain: the file comparison does not check signatures", name)
		_, err = InitChainMainnetGenesis(other)
		require.ErrorContains(t, err, "InitChain refused the genesis", "%s signed for another chain", name)
	}

	// A module that returns an error, rather than panicking: the emission reserve counter above its balance.
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(good.AppState, &state))
	var em map[string]any
	require.NoError(t, json.Unmarshal(state[emissiontypes.ModuleName], &em))
	em["state"].(map[string]any)["reserve"] = "3000000000001"
	state[emissiontypes.ModuleName], err = json.Marshal(em)
	require.NoError(t, err)
	unbacked := *good
	unbacked.AppState, err = json.Marshal(state)
	require.NoError(t, err)
	_, err = InitChainMainnetGenesis(&unbacked)
	require.ErrorContains(t, err, "InitChain refused the genesis")
	require.ErrorContains(t, err, "are not backed by the module account", "the cause the module gives, not a panic further down")
	require.NotContains(t, err.Error(), "runtime error")
}

func TestMainnetGenesisIsTheSameBytesFromTheSameInputs(t *testing.T) {
	f := newMainnetFixture(t)
	a, err := f.build(t)
	require.NoError(t, err)
	b, err := f.build(t)
	require.NoError(t, err)
	ja, err := json.Marshal(a)
	require.NoError(t, err)
	jb, err := json.Marshal(b)
	require.NoError(t, err)
	require.Equal(t, ja, jb)
}

// Every refusal of the table, one sabotage each, on an otherwise valid fixture.
func TestMainnetTableRefusals(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(f *mainnetFixture)
		match string
	}{
		{"missing top-level key", func(f *mainnetFixture) { delete(f.table, "consensus_params") }, "missing key(s) [consensus_params]"},
		{"unknown top-level key", func(f *mainnetFixture) { f.table["faucet"] = map[string]any{} }, "unknown key(s) [faucet]"},
		{"a faucet pocket", func(f *mainnetFixture) {
			f.table["pockets"].(map[string]any)["faucet"] = map[string]any{"address": testAccount("faucet"), "amount_udndr": "1"}
		}, "unknown key(s) [faucet]"},
		{"a missing pocket", func(f *mainnetFixture) { delete(f.table["pockets"].(map[string]any), PocketStartup) }, "missing key(s) [startup]"},
		{"the reserve given an address", func(f *mainnetFixture) { f.pocket(PocketReserve)["address"] = testAccount("x") }, "unknown key(s) [address]"},
		{"the community pocket given an address", func(f *mainnetFixture) { f.pocket(PocketCommunity)["address"] = testAccount("x") },
			"pocket community: missing key(s) [], unknown key(s) [address]"},
		{"a zero pocket", func(f *mainnetFixture) { f.pocket(PocketTeam)["amount_udndr"] = "0" }, "not a positive integer"},
		{"an amount as a number", func(f *mainnetFixture) { f.pocket(PocketTeam)["amount_udndr"] = 500 }, "not a string of digits"},
		{"an amount beyond 64 bits", func(f *mainnetFixture) { f.pocket(PocketTeam)["amount_udndr"] = "18446744073709551616" }, "fits 64 bits"},
		// What the treasury bonds at genesis (genesis_mainnet.go::parsePocket, ::assembleMainnetGenesis).
		{"a missing treasury bond", func(f *mainnetFixture) { delete(f.pocket(PocketTreasury), "genesis_bond_udndr") },
			"pocket treasury: missing key(s) [genesis_bond_udndr]"},
		{"a genesis bond on the startup pocket", func(f *mainnetFixture) { f.pocket(PocketStartup)["genesis_bond_udndr"] = "1" },
			"pocket startup: missing key(s) [], unknown key(s) [genesis_bond_udndr]"},
		{"a treasury bond as a number", func(f *mainnetFixture) { f.pocket(PocketTreasury)["genesis_bond_udndr"] = 1500 },
			"pocket treasury: genesis_bond_udndr: 1500 is not a string of digits"},
		{"a negative treasury bond", func(f *mainnetFixture) { f.pocket(PocketTreasury)["genesis_bond_udndr"] = "-1" },
			`pocket treasury: genesis_bond_udndr: "-1" is not a positive integer`},
		{"a treasury bond above the pocket", func(f *mainnetFixture) {
			f.pocket(PocketTreasury)["genesis_bond_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketTreasury] + 1).String()
		}, "pocket treasury: genesis_bond_udndr is 2000000000001 udndr, more than the 2000000000000 udndr the pocket credits"},
		{"a treasury bond above what the conversion leaves", func(f *mainnetFixture) {
			f.table["conversion"].(map[string]any)["funded_by"] = PocketTreasury
			f.pocket(PocketTreasury)["genesis_bond_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketTreasury]).String()
		}, "pocket treasury: genesis_bond_udndr is 2000000000000 udndr, more than the 1997350000000 udndr the pocket credits"},
		// What the validator pocket bonds by its gentx (genesis_mainnet.go::parsePocket, ::checkValidatorGenTx).
		{"a missing validator bond", func(f *mainnetFixture) { delete(f.pocket(PocketValidator), "genesis_bond_udndr") },
			"pocket validator: missing key(s) [genesis_bond_udndr]"},
		{"a validator bond of zero", func(f *mainnetFixture) { f.pocket(PocketValidator)["genesis_bond_udndr"] = "0" },
			`pocket validator: genesis_bond_udndr: "0" is not a positive integer`},
		{"a validator bond above the pocket", func(f *mainnetFixture) {
			f.pocket(PocketValidator)["genesis_bond_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketValidator] + 1).String()
		}, "pocket validator: genesis_bond_udndr is 700000000001 udndr, more than the 700000000000 udndr of the pocket"},
		// The lock of a vesting pocket (genesis_mainnet.go::parseVesting, ::vestingPocketAccount).
		{"a vesting pocket without its vesting", func(f *mainnetFixture) { delete(f.pocket(PocketStartup), "vesting") },
			"pocket startup: missing key(s) [vesting]"},
		{"vesting on the validator pocket", func(f *mainnetFixture) {
			f.pocket(PocketValidator)["vesting"] = f.pocket(PocketTeam)["vesting"]
		}, "pocket validator: missing key(s) [], unknown key(s) [vesting]"},
		{"a missing vesting field", func(f *mainnetFixture) { delete(f.vesting(PocketTeam), "period_seconds") },
			"pocket team: vesting: missing key(s) [period_seconds]"},
		{"an unknown vesting field", func(f *mainnetFixture) { f.vesting(PocketTeam)["cliff_seconds"] = 1 },
			"pocket team: vesting: missing key(s) [], unknown key(s) [cliff_seconds]"},
		{"a free part above the pocket", func(f *mainnetFixture) {
			f.vesting(PocketStartup)["free_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketStartup] + 1).String()
		}, "pocket startup: vesting.free_udndr is 1000000000001 udndr, and the pocket credits 1000000000000 udndr"},
		{"a free part equal to the pocket", func(f *mainnetFixture) {
			f.vesting(PocketTeam)["free_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketTeam]).String()
		}, "pocket team: vesting.free_udndr is 500000000000 udndr, and the pocket credits 500000000000 udndr: a vesting pocket keeps a locked part"},
		{"a free part the conversion leaves above the pocket", func(f *mainnetFixture) {
			f.table["conversion"].(map[string]any)["funded_by"] = PocketTreasury
			f.vesting(PocketTreasury)["free_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketTreasury] - 1).String()
		}, "pocket treasury: vesting.free_udndr is 1999999999999 udndr, and the pocket credits 1997350000000 udndr"},
		{"a free part as a number", func(f *mainnetFixture) { f.vesting(PocketTeam)["free_udndr"] = 100 }, "pocket team: vesting: free_udndr: 100 is not a string of digits"},
		{"zero periods", func(f *mainnetFixture) { f.vesting(PocketStartup)["periods"] = 0 },
			`pocket startup: vesting: periods: "0" is not a positive integer`},
		{"a zero period", func(f *mainnetFixture) { f.vesting(PocketTeam)["period_seconds"] = 0 },
			`pocket team: vesting: period_seconds: "0" is not a positive integer`},
		{"a negative period", func(f *mainnetFixture) { f.vesting(PocketTeam)["period_seconds"] = -2592000 },
			`pocket team: vesting: period_seconds: "-2592000" is not a positive integer`},
		{"periods as a string", func(f *mainnetFixture) { f.vesting(PocketTreasury)["periods"] = "24" },
			`pocket treasury: vesting: periods: "24" is not a JSON number`},
		{"a fractional period", func(f *mainnetFixture) { f.vesting(PocketTreasury)["period_seconds"] = 2592000.5 },
			`pocket treasury: vesting: period_seconds: "2592000.5" is not a positive integer`},
		{"a period count beyond 64 bits", func(f *mainnetFixture) {
			f.vesting(PocketStartup)["periods"] = json.Number("9223372036854775808")
		}, `pocket startup: vesting: periods: "9223372036854775808" does not fit 64 bits`},
		{"periods that end beyond a 64-bit block time", func(f *mainnetFixture) {
			f.vesting(PocketStartup)["periods"] = 2
			f.vesting(PocketStartup)["period_seconds"] = json.Number("9223372036854775807")
		}, "pocket startup: 2 periods of 9223372036854775807 seconds from the genesis time end beyond a 64-bit block time"},
		{"a locked part smaller than its periods", func(f *mainnetFixture) {
			f.vesting(PocketStartup)["free_udndr"] = sdkmath.NewInt(mainnetTestPockets[PocketStartup] - 23).String()
		}, "pocket startup: the locked 23 udndr cannot give each of its 24 periods one udndr"},
		{"a param as a number where the binary writes a string", func(f *mainnetFixture) { f.param("jobs.params")["min_stake"] = 1000 },
			"params.jobs.params.min_stake is a JSON number, and the binary writes a string there"},
		{"a param as a string where the binary writes a boolean", func(f *mainnetFixture) { f.param("bank.params")["default_send_enabled"] = "true" },
			"is a JSON string, and the binary writes a boolean there"},
		{"two pockets at one address", func(f *mainnetFixture) { f.pocket(PocketStartup)["address"] = f.pocket(PocketTreasury)["address"] }, "same address"},
		{"a pocket at a module account", func(f *mainnetFixture) {
			f.pocket(PocketTreasury)["address"] = authtypes.NewModuleAddress("distribution").String()
		}, "the account of module distribution"},
		{"a pocket address in upper case", func(f *mainnetFixture) {
			f.pocket(PocketTreasury)["address"] = strings.ToUpper(f.pocket(PocketTreasury)["address"].(string))
		}, "canonical"},
		{"pockets that miss the total supply", func(f *mainnetFixture) { f.table["total_supply_udndr"] = "10000000000001" }, "announces a total supply"},
		{"conversion from the team", func(f *mainnetFixture) { f.table["conversion"].(map[string]any)["funded_by"] = PocketTeam }, "funded_by must be"},
		{"conversion that empties its pocket", func(f *mainnetFixture) {
			f.pocket(PocketCommunity)["amount_udndr"] = "2650000000"
			f.pocket(PocketTreasury)["amount_udndr"] = sdkmath.NewInt(2_000_000_000_000 + 2_800_000_000_000 - 2_650_000_000).String()
		}, "takes all of pocket community"},
		{"a missing param object", func(f *mainnetFixture) { delete(f.table["params"].(map[string]any), "slashing.params") }, "missing key(s) [slashing.params]"},
		{"a missing param field", func(f *mainnetFixture) { delete(f.param("jobs.params"), "min_stake") }, "params.jobs.params: missing key(s) [min_stake]"},
		{"a missing emission field", func(f *mainnetFixture) { delete(f.param("emission.params"), "reserve_release_bps") }, "missing key(s) [reserve_release_bps]"},
		{"an unknown param field", func(f *mainnetFixture) { f.param("gov.params")["faucet_amount"] = "1" }, "unknown key(s) [faucet_amount]"},
		{"a missing nested consensus field", func(f *mainnetFixture) {
			delete(f.table["consensus_params"].(map[string]any)["abci"].(map[string]any), "vote_extensions_enable_height")
		}, "consensus_params.abci: missing key(s) [vote_extensions_enable_height]"},
		{"team_address not the team pocket", func(f *mainnetFixture) { f.param("jobs.params")["team_address"] = testAccount("other") }, "team_address"},
		// Epoch 16 (genesis_mainnet_judges.go): juries in the open, G90 off or at another rate.
		{"juries in the open", func(f *mainnetFixture) { f.param("jobs.params")["sealed_verdicts"] = false }, "sealed_verdicts is false"},
		{"G90 off", func(f *mainnetFixture) { f.param("jobs.params")["unwound_honest_pay_bps"] = "0" }, "unwound_honest_pay_bps is 0"},
		{"G90 at the whole part", func(f *mainnetFixture) { f.param("jobs.params")["unwound_honest_pay_bps"] = "10000" }, "unwound_honest_pay_bps is 10000"},
		{"bond denom", func(f *mainnetFixture) { f.param("staking.params")["bond_denom"] = "stake" }, "bond_denom"},
		{"deposit denom", func(f *mainnetFixture) {
			f.param("gov.params")["min_deposit"] = []any{map[string]any{"denom": "stake", "amount": "1"}}
		}, "gov.params.min_deposit"},
		{"empty deposit", func(f *mainnetFixture) { f.param("gov.params")["expedited_min_deposit"] = []any{} }, "expedited_min_deposit is empty"},
		{"a local genesis time", func(f *mainnetFixture) { f.table["genesis_time"] = "2026-11-20T01:00:00+01:00" }, "not written in UTC"},
		{"initial height 2", func(f *mainnetFixture) { f.table["initial_height"] = 2 }, "starts at height 1"},
		{"the testnet chain id", func(f *mainnetFixture) { f.table["chain_id"] = "dendra-testnet" }, "testnet's"},
		{"an empty chain id", func(f *mainnetFixture) { f.table["chain_id"] = "" }, "chain_id must be"},
		{"models not a list", func(f *mainnetFixture) { f.table["modelregistry_models"] = map[string]any{} }, "modelregistry_models must be"},
		// The enforced model registry (genesis_mainnet_models.go::CheckMainnetModels), one piece each.
		// The pay that reaches only the miners that work (genesis_mainnet_pay.go::CheckMainnetPresencePay).
		{"the reserve split model", func(f *mainnetFixture) { f.param("emission.params")["model"] = "EMISSION_MODEL_RESERVE_SPLIT" },
			"presence pay: emission.params.model is EMISSION_MODEL_RESERVE_SPLIT"},
		{"availability paid without demand", func(f *mainnetFixture) { f.param("jobs.params")["avail_require_demand"] = false },
			"presence pay: jobs.params.avail_require_demand is false"},
		{"registry not enforced", func(f *mainnetFixture) { f.param("jobs.params")["enforce_model_registry"] = false },
			"model registry: jobs.params.enforce_model_registry is false"},
		{"no model declarable", func(f *mainnetFixture) { f.param("jobs.params")["max_served_models"] = "0" },
			"model registry: jobs.params.max_served_models is 0"},
		{"no model at all", func(f *mainnetFixture) { f.table["modelregistry_models"] = []any{} }, "model registry: no MODEL_KIND_TEXT"},
		{"no judge", func(f *mainnetFixture) {
			f.table["modelregistry_models"] = mainnetTestModelsWithout("MODEL_KIND_JUDGE")
		},
			"model registry: no MODEL_KIND_JUDGE"},
		{"no embedder", func(f *mainnetFixture) {
			f.table["modelregistry_models"] = mainnetTestModelsWithout("MODEL_KIND_EMBEDDING")
		}, "model registry: no MODEL_KIND_EMBEDDING"},
		{"a text model announced, not active", func(f *mainnetFixture) {
			ms := mainnetTestModels()
			ms[0].(map[string]any)["activate_height"] = "100"
			f.table["modelregistry_models"] = ms
		}, "model registry: no MODEL_KIND_TEXT"},
		{"a model with a mutable revision", func(f *mainnetFixture) {
			ms := mainnetTestModels()
			ms[0].(map[string]any)["artifacts"].([]any)[0].(map[string]any)["hf_revision"] = "main"
			f.table["modelregistry_models"] = ms
		}, "module validation"},
		// G8: the compute configuration and the weights merkle root of each model (x/modelregistry/types/model.go).
		{"a model without its compute configuration", func(f *mainnetFixture) {
			ms := mainnetTestModels()
			delete(ms[0].(map[string]any), "compute")
			f.table["modelregistry_models"] = ms
		}, "module validation: genesis model: model " + mainnetTestTextModel + ": compute configuration required"},
		{"a judge without its weights merkle root", func(f *mainnetFixture) {
			ms := mainnetTestModels()
			delete(ms[1].(map[string]any)["artifacts"].([]any)[0].(map[string]any), "merkle_root")
			f.table["modelregistry_models"] = ms
		}, "merkle_root must be 64 lowercase hex digits"},
		{"module validation", func(f *mainnetFixture) { f.param("jobs.params")["protocol_fee_bps"] = "20000" }, "module validation"},
		// The launch validator economy, one piece each (app/validator_economy.go::CheckLaunchValidatorEconomy).
		{"a minimum commission below the launch's", func(f *mainnetFixture) {
			f.param("staking.params")["min_commission_rate"] = "0.000000000000000000"
		}, "launch validator economy: staking.params.min_commission_rate"},
		{"an unbonding time of 21 days", func(f *mainnetFixture) { f.param("staking.params")["unbonding_time"] = "1814400s" },
			"launch validator economy: staking.params.unbonding_time"},
		{"a community tax of 2 %", func(f *mainnetFixture) { f.param("distribution.params")["community_tax"] = "0.020000000000000000" },
			"launch validator economy: distribution.params.community_tax"},
		{"external stake voting", func(f *mainnetFixture) {
			f.param("emission.params")["governance"] = map[string]any{"project_only_tally": false}
		}, "launch validator economy: emission.params.governance.project_only_tally"},
		{"the validator gate off", func(f *mainnetFixture) {
			f.param("emission.params")["validator_gate"].(map[string]any)["enabled"] = false
		}, "launch validator economy: emission.params.validator_gate"},
		{"public delegation open", func(f *mainnetFixture) {
			f.param("emission.params")["validator_gate"].(map[string]any)["public_delegation_open"] = true
		}, "launch validator economy: emission.params.validator_gate"},
		{"the validator pocket outside the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketTreasury)["address"]}
		}, "the validator pocket"},
		{"no project address", func(f *mainnetFixture) { f.param("emission.params")["project_addresses"] = []any{} }, "the validator pocket"},
		// The project addresses are the four pockets of the project, no fewer and no more
		// (genesis_mainnet.go::crossCheckParams).
		{"the treasury pocket outside the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketValidator)["address"], f.pocket(PocketStartup)["address"],
				f.pocket(PocketTeam)["address"]}
		}, "table: emission.params.project_addresses lacks the treasury pocket dendra1"},
		{"the startup pocket outside the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketValidator)["address"], f.pocket(PocketTreasury)["address"],
				f.pocket(PocketTeam)["address"]}
		}, "table: emission.params.project_addresses lacks the startup pocket dendra1"},
		{"the team pocket outside the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketValidator)["address"], f.pocket(PocketTreasury)["address"],
				f.pocket(PocketStartup)["address"]}
		}, "table: emission.params.project_addresses lacks the team pocket " + testAccount("pocket team")},
		{"an address outside the pockets in the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = append(f.param("emission.params")["project_addresses"].([]any), testAccount("outsider"))
		}, "table: emission.params.project_addresses lists " + testAccount("outsider") + ", which is not a pocket of the project"},
		{"the reserve's account in the project", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = append(f.param("emission.params")["project_addresses"].([]any),
				authtypes.NewModuleAddress(emissiontypes.ModuleName).String())
		}, "which is not a pocket of the project"},
		{"a project address in upper case", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketValidator)["address"],
				strings.ToUpper(f.pocket(PocketTreasury)["address"].(string))}
		}, "emission.params.project_addresses"},
		{"a project address twice", func(f *mainnetFixture) {
			f.param("emission.params")["project_addresses"] = []any{f.pocket(PocketValidator)["address"], f.pocket(PocketValidator)["address"]}
		}, "twice"},
		{"consensus validation", func(f *mainnetFixture) {
			f.table["consensus_params"].(map[string]any)["block"].(map[string]any)["max_bytes"] = "0"
		}, "consensus_params"},
		{"a consensus authority", func(f *mainnetFixture) {
			f.table["consensus_params"].(map[string]any)["authority"].(map[string]any)["authority"] = testAccount("authority")
		}, "consensus_params.authority"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			tc.edit(f)
			_, err := f.build(t)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.match)
		})
	}
}

// Every refusal of the conversion list, one sabotage each.
func TestMainnetConversionListRefusals(t *testing.T) {
	a := testAccount("participant a")
	cases := []struct {
		name  string
		edit  func(f *mainnetFixture)
		match string
	}{
		{"a wrong digest", func(f *mainnetFixture) { f.sha = strings.Repeat("0", 64) }, "not the published"},
		{"a digest in upper case", func(f *mainnetFixture) {
			sum := sha256.Sum256(stableBytes(t, f.list))
			f.sha = strings.ToUpper(hex.EncodeToString(sum[:]))
		}, "64 lower-case hex"},
		{"an announced total that differs", func(f *mainnetFixture) { f.total = "2650000001" }, "announced total is 2650000001"},
		{"an announced total of zero", func(f *mainnetFixture) { f.total = "0" }, "announced total"},
		{"a file total that differs", func(f *mainnetFixture) { f.list["total_paid_udndr"] = 2_650_000_001 }, "total_paid_udndr says"},
		{"a bad checksum", func(f *mainnetFixture) {
			bad := a[:len(a)-1] + map[bool]string{true: "q", false: "p"}[a[len(a)-1] != 'q']
			f.paid()[bad] = f.paid()[a]
			delete(f.paid(), a)
		}, "not a bech32 address"},
		{"another prefix", func(f *mainnetFixture) {
			_, bz, _ := bech32.DecodeAndConvert(a)
			other, _ := bech32.ConvertAndEncode("cosmos", bz)
			f.paid()[other] = f.paid()[a]
			delete(f.paid(), a)
		}, "has the prefix"},
		{"a 32-byte address", func(f *mainnetFixture) {
			h := sha256.Sum256([]byte("long"))
			long, _ := bech32.ConvertAndEncode(AccountAddressPrefix, h[:])
			f.paid()[long] = 1
			f.list["total_paid_udndr"] = 2_650_000_001
			f.total = "2650000001"
		}, "holds 32 bytes"},
		{"an address in upper case", func(f *mainnetFixture) {
			f.paid()[strings.ToUpper(a)] = f.paid()[a]
			delete(f.paid(), a)
		}, "canonical"},
		{"an address written twice", func(f *mainnetFixture) {
			raw := string(stableBytes(t, f.list))
			entry := `"` + a + `": 1000000000`
			require.Contains(t, raw, entry)
			f.listRaw = []byte(strings.Replace(raw, entry, entry+",\n  "+entry, 1))
		}, "written twice"},
		{"a zero amount", func(f *mainnetFixture) { f.paid()[testAccount("zero")] = 0 }, "not a positive integer"},
		{"a negative amount", func(f *mainnetFixture) { f.paid()[testAccount("neg")] = -5 }, "not a positive integer"},
		{"a fractional amount", func(f *mainnetFixture) { f.paid()[testAccount("frac")] = 1.5 }, "not a positive integer"},
		{"an exponent", func(f *mainnetFixture) {
			raw := string(stableBytes(t, f.list))
			f.listRaw = []byte(strings.Replace(raw, `": 150000000`, `": 1.5e8`, 1))
		}, "not a positive integer"},
		{"a string amount", func(f *mainnetFixture) { f.paid()[a] = "1000000000" }, "not a JSON number"},
		{"an amount above the cap", func(f *mainnetFixture) {
			f.paid()[a] = mainnetTestCap + 1
			f.list["total_paid_udndr"] = mainnetTestCap + 1 + 1_650_000_000
			f.total = sdkmath.NewInt(mainnetTestCap + 1 + 1_650_000_000).String()
		}, "is credited 3000000001 udndr, above the cap"},
		{"a sum above the cap", func(f *mainnetFixture) {
			f.paid()[a] = 2_000_000_000
			f.list["total_paid_udndr"] = 3_650_000_000
			f.total = "3650000000"
		}, "sum to 3650000000 udndr, above the cap"},
		{"an empty list", func(f *mainnetFixture) { f.list["paid_udndr"] = map[string]any{} }, "paid_udndr is empty"},
		{"schema 1", func(f *mainnetFixture) { f.list["schema"] = 1 }, "reads schema 2 only"},
		{"schema as a string", func(f *mainnetFixture) { f.list["schema"] = "2" }, "reads schema 2 only"},
		{"an unknown key", func(f *mainnetFixture) { f.list["bonus_udndr"] = map[string]any{} }, "unknown key(s) [bonus_udndr]"},
		{"a missing key", func(f *mainnetFixture) { delete(f.list, "set_aside_udndr") }, "missing key(s) [set_aside_udndr]"},
		{"the payer credited", func(f *mainnetFixture) {
			f.paid()[f.list["payer"].(string)] = f.paid()[a]
			delete(f.paid(), a)
		}, "season's payer"},
		{"an invalid payer", func(f *mainnetFixture) { f.list["payer"] = "dendra1nothing" }, "payer"},
		{"data after the list", func(f *mainnetFixture) { f.listRaw = append(stableBytes(t, f.list), []byte("{}")...) }, "data after"},
		{"invalid bytes after the list", func(f *mainnetFixture) { f.listRaw = append(stableBytes(t, f.list), []byte("]garbage")...) }, "data after"},
		{"an entry at a pocket", func(f *mainnetFixture) {
			f.paid()[f.pocket(PocketTeam)["address"].(string)] = f.paid()[a]
			delete(f.paid(), a)
		}, "is pocket team"},
		{"an entry at a module account", func(f *mainnetFixture) {
			f.paid()[authtypes.NewModuleAddress("jobs").String()] = f.paid()[a]
			delete(f.paid(), a)
		}, "account of module jobs"},
		{"the payer as a pocket", func(f *mainnetFixture) { f.list["payer"] = f.pocket(PocketStartup)["address"] }, "season's payer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			tc.edit(f)
			_, err := f.build(t)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.match)
		})
	}
}

// The final file is compared to what the inputs build: anything a hand adds after the build is refused.
func TestMainnetVerifyRefusesAnEditedGenesis(t *testing.T) {
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	edit := func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis, module string, change func(m map[string]any)) *genutiltypes.AppGenesis {
		var state map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(gen.AppState, &state))
		var m map[string]any
		require.NoError(t, json.Unmarshal(state[module], &m))
		change(m)
		var err error
		state[module], err = json.Marshal(m)
		require.NoError(t, err)
		out := *gen
		out.AppState, err = json.Marshal(state)
		require.NoError(t, err)
		return &out
	}
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis
		match  string
	}{
		{"a faucet balance added", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return edit(t, f, gen, banktypes.ModuleName, func(m map[string]any) {
				m["balances"] = append(m["balances"].([]any), map[string]any{"address": testAccount("faucet"),
					"coins": []any{map[string]any{"denom": MainnetDenom, "amount": "1"}}})
			})
		}, "app_state.bank differs"},
		{"emission state removed", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return edit(t, f, gen, emissiontypes.ModuleName, func(m map[string]any) { delete(m, "state") })
		}, "app_state.emission differs"},
		{"last_supply at zero", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return edit(t, f, gen, emissiontypes.ModuleName, func(m map[string]any) { m["state"].(map[string]any)["last_supply"] = "0" })
		}, "app_state.emission differs"},
		{"a param changed", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return edit(t, f, gen, "jobs", func(m map[string]any) { m["params"].(map[string]any)["min_stake"] = "1" })
		}, "app_state.jobs differs"},
		{"a module removed", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			var state map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(gen.AppState, &state))
			delete(state, "modelregistry")
			out := *gen
			out.AppState, _ = json.Marshal(state)
			return &out
		}, "app_state has no modelregistry"},
		{"another chain id", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			out := *gen
			out.ChainID = "dendra-2"
			return &out
		}, "chain_id, genesis_time or initial_height"},
		{"another app name", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			out := *gen
			out.AppName = "dendrad"
			return &out
		}, "app_name"},
		{"the genesis time under an offset", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			out := *gen
			out.GenesisTime = gen.GenesisTime.In(time.FixedZone("plus one", 3600))
			return &out
		}, "chain_id, genesis_time or initial_height"},
		{"an app hash", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			out := *gen
			out.AppHash = []byte{1}
			return &out
		}, "app_hash"},
		{"consensus params changed", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			out := *gen
			p := *gen.Consensus.Params
			p.ABCI.VoteExtensionsEnableHeight = 7
			out.Consensus = &genutiltypes.ConsensusGenesis{Params: &p}
			return &out
		}, "consensus parameters"},
		{"no gentx", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return gen
		}, "gen_txs is empty"},
		{"a gentx of another key", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			f2 := *f
			f2.valKey = secp256k1.GenPrivKeyFromSecret([]byte("another validator"))
			return f.withGenTxs(t, gen, f2.gentx(t, mainnetTestBond, consKey), f.treasuryDelegation(t))
		}, "not for the validator pocket"},
		{"a gentx that pays a fee", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			f2 := *f
			f2.gentxFee = sdk.NewCoins(sdk.NewCoin(MainnetDenom, sdkmath.NewInt(90_000_000_000)))
			return f.withGenTxs(t, gen, f2.gentx(t, mainnetTestBond, consKey), f.treasuryDelegation(t))
		}, "gentx 0 pays a fee"},
		{"a gentx with a fee granter", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.unsignedGentx(t, consKey, nil, sdk.AccAddress(make([]byte, 20))), f.treasuryDelegation(t))
		}, "gentx 0 names a fee granter"},
		{"a gentx with another fee payer", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.unsignedGentx(t, consKey, sdk.AccAddress([]byte("another_fee_payer___")), nil), f.treasuryDelegation(t))
		}, "gentx 0 names another fee payer"},
		// The treasury's delegation (genesis_mainnet.go::checkGenTxs), one sabotage each.
		{"no treasury delegation where the table bonds the treasury", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey))
		}, "genutil.gen_txs holds 1 gentx(s), and the table makes two"},
		{"a second treasury delegation", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, append(f.genTxs(t, consKey), f.treasuryDelegation(t))...)
		}, "genutil.gen_txs holds 3 gentx(s), and the table makes two"},
		{"the delegation before the create-validator", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.treasuryDelegation(t), f.gentx(t, mainnetTestBond, consKey))
		}, "gentx 0 holds a *types.MsgDelegate, and the first gentx is the validator pocket's MsgCreateValidator"},
		{"a second create-validator in place of the delegation", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey), f.gentx(t, 1, ed25519.GenPrivKeyFromSecret([]byte("second"))))
		}, "gentx 1 holds a *types.MsgCreateValidator, and the second gentx is the treasury's MsgDelegate"},
		{"a treasury delegation of another amount", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey),
				f.delegation(t, f.treasuryKey, f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond-1)), nil))
		}, "gentx 1 bonds 1499999999999 udndr of the treasury, and the table's genesis_bond_udndr is 1500000000000"},
		{"a delegation from another pocket", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey),
				f.delegation(t, f.startupKey, f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)), nil))
		}, "gentx 1 delegates from " + sdk.AccAddress(secp256k1.GenPrivKeyFromSecret([]byte("mainnet test startup")).PubKey().Address()).String() +
			", not from the treasury pocket"},
		{"a delegation to another validator", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey), f.delegation(t, f.treasuryKey,
				sdk.ValAddress(f.treasuryKey.PubKey().Address()).String(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)), nil))
		}, "not to the validator pocket's validator"},
		{"a treasury delegation in another denom", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey),
				f.delegation(t, f.treasuryKey, f.valoper(), sdk.NewCoin("stake", sdkmath.NewInt(mainnetTestTreasuryBond)), nil))
		}, "gentx 1 bonds stake, not udndr"},
		{"a treasury delegation that pays a fee", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey), f.delegation(t, f.treasuryKey, f.valoper(),
				sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)), sdk.NewCoins(sdk.NewCoin(MainnetDenom, sdkmath.NewInt(1)))))
		}, "gentx 1 pays a fee of 1udndr"},
		{"a treasury delegation with a fee granter", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey), f.unsignedTx(t, nil, sdk.AccAddress(make([]byte, 20)),
				stakingtypes.NewMsgDelegate(f.pocket(PocketTreasury)["address"].(string), f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)))))
		}, "gentx 1 names a fee granter"},
		{"a treasury delegation with another fee payer", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond, consKey), f.unsignedTx(t, sdk.AccAddress(f.valKey.PubKey().Address()), nil,
				stakingtypes.NewMsgDelegate(f.pocket(PocketTreasury)["address"].(string), f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)))))
		}, "gentx 1 names another fee payer"},
		{"a gentx mixing a create-validator and a delegation", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			msg, err := stakingtypes.NewMsgCreateValidator(f.valoper(), consKey.PubKey(),
				sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestBond)), stakingtypes.NewDescription("test", "", "", "", ""),
				stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)),
				sdkmath.OneInt())
			require.NoError(t, err)
			return f.withGenTxs(t, gen, f.unsignedTx(t, nil, nil, msg,
				stakingtypes.NewMsgDelegate(f.pocket(PocketTreasury)["address"].(string), f.valoper(), sdk.NewCoin(MainnetDenom, sdkmath.NewInt(mainnetTestTreasuryBond)))),
				f.treasuryDelegation(t))
		}, "module validation"},
		{"an extra module", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			var state map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(gen.AppState, &state))
			state["faucet"] = json.RawMessage("null")
			out := *gen
			out.AppState, _ = json.Marshal(state)
			return &out
		}, "app_state carries faucet"},
		{"a gentx in another denom", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			f2 := *f
			f2.bondDenom = "stake"
			return f.withGenTxs(t, gen, f2.gentx(t, mainnetTestBond, consKey), f.treasuryDelegation(t))
		}, "gentx 0 bonds stake, not udndr"},
		{"a gentx bonding more than the pocket", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestPockets[PocketValidator]+1, consKey), f.treasuryDelegation(t))
		}, "gentx 0 bonds 700000000001 udndr of the validator pocket, and the table's genesis_bond_udndr is 600000000000"},
		// The validator's bond is the table's exactly (R129: 600 000 of its 700 000 DNDR), not any amount under the pocket.
		{"a gentx bonding less than the table", func(t *testing.T, f *mainnetFixture, gen *genutiltypes.AppGenesis) *genutiltypes.AppGenesis {
			return f.withGenTxs(t, gen, f.gentx(t, mainnetTestBond-1, consKey), f.treasuryDelegation(t))
		}, "gentx 0 bonds 599999999999 udndr of the validator pocket, and the table's genesis_bond_udndr is 600000000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			gen, err := f.build(t)
			require.NoError(t, err)
			err = f.verify(t, tc.mutate(t, f, gen), true)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.match)
		})
	}
}

// mainnetParamPaths lists every parameter object of the binary's default genesis: a module that adds one makes
// the table require it, after it is named here.
func TestMainnetParamPathsCoverTheDefaultGenesis(t *testing.T) {
	f := newMainnetFixture(t)
	var found []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		for k, child := range m {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if _, isObj := child.(map[string]any); isObj && k == "params" {
				found = append(found, p)
			}
			walk(p, child)
		}
	}
	for name, raw := range f.defaults {
		if len(raw) == 0 {
			continue // a module with no genesis section
		}
		var v any
		require.NoError(t, json.Unmarshal(raw, &v))
		walk(name, v)
	}
	sort.Strings(found)
	listed := append([]string(nil), mainnetParamPaths...)
	sort.Strings(listed)
	require.Equal(t, found, listed)
}

// mainnetEmissionState names the eleven fields of EmissionState. A twelfth field would start at the zero the
// builder never decided: this test makes the next field a decision.
func TestMainnetEmissionStateNamesEveryField(t *testing.T) {
	classified := map[string]bool{
		"Reserve": true, "WorkPool": true, "AvailPool": true, "SecurityDistributedTotal": true, "LastEpoch": true,
		"LastSupply": true, "WorkPaidTotal": true, "AvailPaidTotal": true,
		"JudgeFees": true, "JudgePaidTotal": true, "UnwoundPaidTotal": true, // epoch 16, all 0 at the genesis
	}
	typ := reflect.TypeOf(emissiontypes.EmissionState{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if strings.HasPrefix(name, "XXX_") {
			continue
		}
		require.True(t, classified[name], "EmissionState has a field %s that mainnetEmissionState does not set", name)
	}
	s := mainnetEmissionState(3, 10)
	require.Equal(t, uint64(3), s.Reserve)
	require.Equal(t, uint64(10), s.LastSupply)
}

// The reader refuses the payer by itself, without the builder's second check of the same address.
func TestMainnetConversionListReaderRefusesThePayer(t *testing.T) {
	f := newMainnetFixture(t)
	a := testAccount("participant a")
	f.paid()[f.list["payer"].(string)] = f.paid()[a]
	delete(f.paid(), a)
	raw := stableBytes(t, f.list)
	sum := sha256.Sum256(raw)
	_, err := ReadConversionList(raw, hex.EncodeToString(sum[:]), "2650000000", sdkmath.NewInt(mainnetTestCap))
	require.ErrorContains(t, err, "season's payer")
}

// The list in the format of final_season_payout.py::stable_bytes (sorted keys, one space of indent) is read,
// its entries in the order of their addresses. The disposable chain script reads bytes written by that Python
// function itself (dendra/onchain-staging/dendra_mainnet_genesis_disposable_test.sh).
func TestMainnetConversionListReadsThePythonBytes(t *testing.T) {
	f := newMainnetFixture(t)
	py := stableBytes(t, f.list)
	sum := sha256.Sum256(py)
	list, err := ReadConversionList(py, hex.EncodeToString(sum[:]), "2650000000", sdkmath.NewInt(mainnetTestCap))
	require.NoError(t, err)
	require.Len(t, list.Entries, 3)
	require.True(t, list.Total.Equal(sdkmath.NewInt(2_650_000_000)))
	for i := 1; i < len(list.Entries); i++ {
		require.Less(t, list.Entries[i-1].Address, list.Entries[i].Address)
	}
}

// mainnetTestTextModel is the text model of the mainnet test genesis: one id of the decided prices
// (genesis_mainnet_models.go::decidedModelPrices), at its three decided prices.
const mainnetTestTextModel = "text-24gb"

// mainnetTestModels is the registry of the mainnet test genesis: one text model, one judge and one embedding,
// active from height 1, in the JSON a table file writes.
func mainnetTestModels() []any {
	model := func(id, kind, digit string, fee bool) map[string]any {
		m := map[string]any{
			"id": id, "kind": kind, "param_count": "8000000000", "min_mem_mb": "8192", "activate_height": "1",
			"engines": []any{"ollama-0.34.4"}, "license": "apache-2.0",
			"artifacts": []any{map[string]any{
				"path": "model.gguf", "sha256": strings.Repeat(digit, 64), "size_bytes": "4920000000",
				"hf_repo": "org/model", "hf_revision": strings.Repeat("a", 40), "role": "ARTIFACT_ROLE_WEIGHTS", "format": "gguf",
				"merkle_root": strings.Repeat(digit+"f", 32),
			}},
			"compute": map[string]any{
				"engine": "ollama-0.34.4", "kv_cache_type": "q8_0", "speculative": false, "parallel_slots": 4, "context_tokens": 8192,
			},
		}
		if fee {
			m["min_job_fee_udndr"], m["price_out_per_mtok_udndr"], m["price_in_per_mtok_udndr"] = "2000", "2000000", "500000"
		}
		return m
	}
	return []any{
		model(mainnetTestTextModel, "MODEL_KIND_TEXT", "1", true),
		model("qwen3:30b-a3b-instruct-2507-q4_K_M", "MODEL_KIND_JUDGE", "2", false),
		model("all-MiniLM-L6-v2", "MODEL_KIND_EMBEDDING", "3", false),
	}
}

// mainnetTestModelsWithout is mainnetTestModels without the models of one kind.
func mainnetTestModelsWithout(kind string) []any {
	var out []any
	for _, m := range mainnetTestModels() {
		if m.(map[string]any)["kind"] != kind {
			out = append(out, m)
		}
	}
	return out
}
