package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	sdkmath "cosmossdk.io/math"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/cosmos/cosmos-sdk/codec"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The mainnet genesis builder (roadmap G4, G5 for the state it writes, G21 for the conversion list).
//
// It writes a genesis from three inputs and nothing else: a table of decided values, the season's conversion
// list and the list's published digest and total. No value of the mainnet is written in this file. A field the
// table does not give is an error, never a default: the table carries every parameter object of every module of
// this binary, each with every field the binary's default genesis has (mainnetParamPaths).
//
// What the genesis cannot hold, by construction: the table names six pockets by role and nothing else, so a
// faucet, the season generator or the season payout account have no place to be written; the list's payer is
// refused wherever it appears. The emission state is written whole, its last_supply at the initial supply, so
// the first epoch measures demand from the genesis supply rather than from zero. The startup, team and treasury
// pockets are periodic vesting accounts on the lock the table gives each (vestingPocketAccount), so their release
// is a rule of x/bank rather than a promise.
//
// VerifyMainnetGenesis rebuilds the expected genesis from the same inputs and compares a file to it, so the file
// that a validator signs a gentx into, and the one published, are checked by the same rule.

// MainnetDenom is the chain's only denom. The keepers write it as a literal (x/jobs/keeper/msg_server_miner.go
// bonds in it, x/emission pays in it), so a table cannot choose another.
const MainnetDenom = "udndr"

// The pockets of the genesis, by role (docs/ECONOMIE-MAINNET.md §2). Their accounts are numbered in this order,
// then the conversion list's in the order of their addresses.
const (
	PocketReserve   = "reserve"
	PocketCommunity = "community"
	PocketTreasury  = "treasury"
	PocketStartup   = "startup"
	PocketValidator = "validator"
	PocketTeam      = "team"
)

var mainnetPocketRoles = []string{PocketReserve, PocketCommunity, PocketTreasury, PocketStartup, PocketValidator, PocketTeam}

// vestingPockets are the pockets written as periodic vesting accounts (docs/ECONOMIE-MAINNET.md §2): the table
// gives each its free part and its periods, and x/bank holds it to them. The validator pocket bonds by its gentx
// and the reserve is the emission module's: neither vests.
var vestingPockets = map[string]bool{PocketTreasury: true, PocketStartup: true, PocketTeam: true}

// projectPocketRoles are the pockets of the project, which emission.params.project_addresses lists exactly
// (crossCheckParams): the validator pocket first, whose absence the validator gate reports.
var projectPocketRoles = []string{PocketValidator, PocketTreasury, PocketStartup, PocketTeam}

// moduleHeldPockets are the pockets a module account holds, by the module's name: the reserve is x/emission's, and
// the community pocket is the community pool of x/distribution, which only governance spends
// (MsgCommunityPoolSpend). Their addresses are derived, never written in the table.
var moduleHeldPockets = map[string]string{PocketReserve: emissiontypes.ModuleName, PocketCommunity: distrtypes.ModuleName}

// conversionFunders are the pockets the conversion may be taken from: the community, or the treasury, which
// holds the former delegation pocket.
var conversionFunders = map[string]bool{PocketCommunity: true, PocketTreasury: true}

// mainnetParamPaths is every parameter object of the binary's default genesis, by its path under app_state.
// TestMainnetParamPathsCoverTheDefaultGenesis fails when a module adds one that is not listed.
var mainnetParamPaths = []string{
	"auth.params", "bank.params", "distribution.params", "emission.params", "gov.params",
	"ibc.client_genesis.params", "ibc.connection_genesis.params",
	"interchainaccounts.controller_genesis_state.params", "interchainaccounts.host_genesis_state.params",
	"jobs.params", "modelregistry.params", "slashing.params", "staking.params", "transfer.params",
}

// mainnetTableKeys is every key of the table, all required.
var mainnetTableKeys = []string{
	"chain_id", "consensus_params", "conversion", "genesis_time", "initial_height", "modelregistry_models",
	"params", "pockets", "total_supply_udndr",
}

// MainnetInputs are the builder's inputs, as their files and flags give them.
type MainnetInputs struct {
	Table          []byte
	List           []byte
	ListSHA256     string
	ListTotalUdndr string
}

// MainnetChecks are the module and transaction checks the builder borrows from the binary.
type MainnetChecks struct {
	// ValidateGenesis runs every module's genesis validation over an app state.
	ValidateGenesis func(map[string]json.RawMessage) error
	// DecodeTx reads one gentx of genutil.gen_txs; it is used by the verification only.
	DecodeTx func([]byte) (sdk.Tx, error)
}

type mainnetPocket struct {
	role    string
	address string
	amount  sdkmath.Int
	// vesting is the lock of a vesting pocket (vestingPockets), nil for the others.
	vesting *pocketVesting
	// genesisBond is what the treasury bonds to the project validator by its MsgDelegate gentx
	// (treasury.genesis_bond_udndr of the table, "0" for none), and what the validator pocket bonds by its
	// MsgCreateValidator gentx (validator.genesis_bond_udndr, positive); zero for the other pockets.
	genesisBond sdkmath.Int
}

// pocketVesting is the lock the table gives a vesting pocket: free is spendable from the genesis, and the rest of
// the pocket vests in periods of periodSeconds of block time.
type pocketVesting struct {
	free          sdkmath.Int
	periods       int64
	periodSeconds int64
}

type mainnetTable struct {
	chainID         string
	genesisTime     time.Time
	initialHeight   int64
	totalSupply     sdkmath.Int
	pockets         map[string]*mainnetPocket
	fundedBy        string
	capU            sdkmath.Int
	params          map[string]json.RawMessage
	consensusParams json.RawMessage
	models          json.RawMessage
}

// BuildMainnetGenesis writes the mainnet genesis from the inputs over the binary's default app state. It returns
// the first refusal it meets, and a genesis only once VerifyMainnetGenesis accepts it.
func BuildMainnetGenesis(cdc codec.Codec, defaults map[string]json.RawMessage, in MainnetInputs, chk MainnetChecks) (*genutiltypes.AppGenesis, error) {
	tbl, err := parseMainnetTable(in.Table, defaults)
	if err != nil {
		return nil, err
	}
	list, err := ReadConversionList(in.List, in.ListSHA256, in.ListTotalUdndr, tbl.capU)
	if err != nil {
		return nil, err
	}
	gen, err := assembleMainnetGenesis(cdc, defaults, tbl, list)
	if err != nil {
		return nil, err
	}
	if err := VerifyMainnetGenesis(cdc, defaults, in, chk, gen, false); err != nil {
		return nil, fmt.Errorf("the built genesis fails its own verification: %w", err)
	}
	return gen, nil
}

func parseMainnetTable(raw []byte, defaults map[string]json.RawMessage) (*mainnetTable, error) {
	top, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("table: %w", err)
	}
	if err := exactKeys(top, mainnetTableKeys); err != nil {
		return nil, fmt.Errorf("table: %w", err)
	}
	t := &mainnetTable{pockets: map[string]*mainnetPocket{}}

	if err := json.Unmarshal(top["chain_id"], &t.chainID); err != nil || t.chainID == "" {
		return nil, fmt.Errorf("table: chain_id must be a non-empty string")
	}
	if t.chainID == epoch14GenesisChainID {
		return nil, fmt.Errorf("table: chain_id %q is the testnet's, and a mainnet genesis takes a new one", t.chainID)
	}
	var gt string
	if err := json.Unmarshal(top["genesis_time"], &gt); err != nil {
		return nil, fmt.Errorf("table: genesis_time must be a string")
	}
	// UTC only, written with Z: a local offset would make the published genesis time depend on a place.
	if !strings.HasSuffix(gt, "Z") {
		return nil, fmt.Errorf("table: genesis_time %q is not written in UTC with a Z", gt)
	}
	if t.genesisTime, err = time.Parse(time.RFC3339Nano, gt); err != nil {
		return nil, fmt.Errorf("table: genesis_time %q: %w", gt, err)
	}
	var ih json.Number
	if err := decodeNumber(top["initial_height"], &ih); err != nil {
		return nil, fmt.Errorf("table: initial_height: %w", err)
	}
	if ih.String() != "1" {
		return nil, fmt.Errorf("table: initial_height is %s, and a new chain starts at height 1", ih)
	}
	t.initialHeight = 1
	if t.totalSupply, err = stringAmount(top["total_supply_udndr"]); err != nil {
		return nil, fmt.Errorf("table: total_supply_udndr: %w", err)
	}

	pockets, err := decodeObject(top["pockets"])
	if err != nil {
		return nil, fmt.Errorf("table: pockets: %w", err)
	}
	if err := exactKeys(pockets, mainnetPocketRoles); err != nil {
		return nil, fmt.Errorf("table: pockets: %w", err)
	}
	for _, role := range mainnetPocketRoles {
		p, err := parsePocket(role, pockets[role])
		if err != nil {
			return nil, fmt.Errorf("table: pocket %s: %w", role, err)
		}
		t.pockets[role] = p
	}

	conv, err := decodeObject(top["conversion"])
	if err != nil {
		return nil, fmt.Errorf("table: conversion: %w", err)
	}
	if err := exactKeys(conv, []string{"cap_udndr", "funded_by"}); err != nil {
		return nil, fmt.Errorf("table: conversion: %w", err)
	}
	if err := json.Unmarshal(conv["funded_by"], &t.fundedBy); err != nil || !conversionFunders[t.fundedBy] {
		return nil, fmt.Errorf("table: conversion.funded_by must be %q or %q", PocketCommunity, PocketTreasury)
	}
	if t.capU, err = stringAmount(conv["cap_udndr"]); err != nil {
		return nil, fmt.Errorf("table: conversion.cap_udndr: %w", err)
	}

	if t.params, err = decodeObject(top["params"]); err != nil {
		return nil, fmt.Errorf("table: params: %w", err)
	}
	if err := exactKeys(t.params, mainnetParamPaths); err != nil {
		return nil, fmt.Errorf("table: params: %w", err)
	}
	for _, path := range mainnetParamPaths {
		def, err := appStatePath(defaults, path)
		if err != nil {
			return nil, err
		}
		if err := sameShape("params."+path, def, t.params[path]); err != nil {
			return nil, fmt.Errorf("table: %w", err)
		}
	}
	// The genesis file writes consensus parameters with CometBFT's JSON (64-bit integers as strings), and the
	// table takes them in the same form.
	defCons, err := cmtjson.Marshal(cmttypes.DefaultConsensusParams())
	if err != nil {
		return nil, err
	}
	t.consensusParams = top["consensus_params"]
	if err := sameShape("consensus_params", defCons, t.consensusParams); err != nil {
		return nil, fmt.Errorf("table: %w", err)
	}
	t.models = top["modelregistry_models"]
	if !isJSONArray(t.models) {
		return nil, errors.New("table: modelregistry_models must be a JSON array, empty when no model is registered at genesis")
	}

	// The addresses of the pockets are distinct, and none the table writes is a module account: crediting a module
	// where the table names a cold key would hand the coins to that module's rules.
	seen := map[string]string{}
	for _, role := range mainnetPocketRoles {
		p := t.pockets[role]
		if _, held := moduleHeldPockets[role]; !held {
			if name, isModule := moduleAccountNames()[p.address]; isModule {
				return nil, fmt.Errorf("table: pocket %s is at %s, the account of module %s", role, p.address, name)
			}
		}
		if prior, dup := seen[p.address]; dup {
			return nil, fmt.Errorf("table: pockets %s and %s have the same address %s", prior, role, p.address)
		}
		seen[p.address] = role
	}
	return t, nil
}

// parsePocket reads one pocket. A pocket a module holds (moduleHeldPockets) has its module's address, derived and
// never written: a table that gives it an address could only give a wrong one. A vesting pocket carries its lock,
// and the treasury what it bonds at genesis.
func parsePocket(role string, raw json.RawMessage) (*mainnetPocket, error) {
	obj, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	module, held := moduleHeldPockets[role]
	keys := []string{"address", "amount_udndr"}
	if held {
		keys = []string{"amount_udndr"}
	}
	if vestingPockets[role] {
		keys = append(keys, "vesting")
	}
	if role == PocketTreasury || role == PocketValidator {
		keys = append(keys, "genesis_bond_udndr")
	}
	if err := exactKeys(obj, keys); err != nil {
		return nil, err
	}
	p := &mainnetPocket{role: role, genesisBond: sdkmath.ZeroInt()}
	if p.amount, err = stringAmount(obj["amount_udndr"]); err != nil {
		return nil, fmt.Errorf("amount_udndr: %w", err)
	}
	if vestingPockets[role] {
		if p.vesting, err = parseVesting(obj["vesting"]); err != nil {
			return nil, fmt.Errorf("vesting: %w", err)
		}
	}
	if role == PocketTreasury {
		if p.genesisBond, err = stringAmountOrZero(obj["genesis_bond_udndr"]); err != nil {
			return nil, fmt.Errorf("genesis_bond_udndr: %w", err)
		}
	}
	// The validator pocket bonds exactly this by its MsgCreateValidator gentx (checkValidatorGenTx): a positive
	// amount, at most the pocket.
	if role == PocketValidator {
		if p.genesisBond, err = stringAmount(obj["genesis_bond_udndr"]); err != nil {
			return nil, fmt.Errorf("genesis_bond_udndr: %w", err)
		}
		if p.genesisBond.GT(p.amount) {
			return nil, fmt.Errorf("genesis_bond_udndr is %s udndr, more than the %s udndr of the pocket", p.genesisBond, p.amount)
		}
	}
	if held {
		p.address = authtypes.NewModuleAddress(module).String()
		return p, nil
	}
	if err := json.Unmarshal(obj["address"], &p.address); err != nil {
		return nil, fmt.Errorf("address is not a string")
	}
	if err := canonicalAccountAddress(p.address); err != nil {
		return nil, fmt.Errorf("address: %w", err)
	}
	return p, nil
}

// parseVesting reads the lock of a vesting pocket: free_udndr, an amount the table may set to "0", then periods and
// period_seconds, positive integers. Whether the pocket can carry that lock is checked where it is credited
// (vestingPocketAccount), after the conversion list has taken its part.
func parseVesting(raw json.RawMessage) (*pocketVesting, error) {
	obj, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	if err := exactKeys(obj, []string{"free_udndr", "period_seconds", "periods"}); err != nil {
		return nil, err
	}
	v := &pocketVesting{}
	if v.free, err = stringAmountOrZero(obj["free_udndr"]); err != nil {
		return nil, fmt.Errorf("free_udndr: %w", err)
	}
	if v.periods, err = positiveCount(obj["periods"]); err != nil {
		return nil, fmt.Errorf("periods: %w", err)
	}
	if v.periodSeconds, err = positiveCount(obj["period_seconds"]); err != nil {
		return nil, fmt.Errorf("period_seconds: %w", err)
	}
	// Sanity bounds of a lock, not values of the mainnet: the account carries one entry per period, and each
	// transaction of the pocket reads and writes them all, so a table that swapped periods and
	// period_seconds would freeze the pocket under the block gas limit.
	if v.periods > maxVestingPeriods {
		return nil, fmt.Errorf("periods: %d is more than %d", v.periods, maxVestingPeriods)
	}
	if v.periodSeconds < minVestingPeriodSeconds {
		return nil, fmt.Errorf("period_seconds: %d is less than %d (one day)", v.periodSeconds, minVestingPeriodSeconds)
	}
	return v, nil
}

// maxVestingPeriods bounds the periods of a vesting pocket: ten years of monthly periods, above every
// schedule of docs/ECONOMIE-MAINNET.md §2 (24 at most). minVestingPeriodSeconds is one day.
const (
	maxVestingPeriods       = 120
	minVestingPeriodSeconds = 86_400
)

// stringAmount reads an amount written as a JSON string of digits, the form the SDK writes amounts in.
func stringAmount(raw json.RawMessage) (sdkmath.Int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return sdkmath.Int{}, fmt.Errorf("%s is not a string of digits", string(raw))
	}
	return parsePositiveAmount(s)
}

// stringAmountOrZero reads an amount that the table may set to nothing, written "0", or else as stringAmount reads
// it. The zero is written by the table, never assumed for a missing field.
func stringAmountOrZero(raw json.RawMessage) (sdkmath.Int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && s == "0" {
		return sdkmath.ZeroInt(), nil
	}
	return stringAmount(raw)
}

// positiveCount reads a count written as a JSON number in plain digits: 0 < n, and n fits an int64.
func positiveCount(raw json.RawMessage) (int64, error) {
	var n json.Number
	if err := decodeNumber(raw, &n); err != nil {
		return 0, err
	}
	if !positiveInteger.MatchString(n.String()) {
		return 0, fmt.Errorf("%q is not a positive integer written in plain digits", n.String())
	}
	v, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q does not fit 64 bits", n.String())
	}
	return v, nil
}

// vestingPocketAccount writes a vesting pocket as a periodic vesting account. Its balance, written in x/bank, is the
// whole credited pocket; what it locks, original_vesting, is that pocket less its free part, released in periods of
// period_seconds of block time from the genesis time. The periods carry equal integer amounts of udndr and the last
// one also carries the remainder of the division, so they sum to the locked part. x/bank then lets the account
// spend its balance less LockedCoins at the block time, and a period's coins become spendable at the second the
// period ends (x/auth/vesting/types/vesting_account.go, PeriodicVestingAccount.GetVestedCoins).
func vestingPocketAccount(base *authtypes.BaseAccount, role string, credited sdkmath.Int, v *pocketVesting, genesis time.Time) (*vestingtypes.PeriodicVestingAccount, error) {
	if !v.free.LT(credited) {
		return nil, fmt.Errorf("table: pocket %s: vesting.free_udndr is %s udndr, and the pocket credits %s udndr: a vesting pocket keeps a locked part",
			role, v.free, credited)
	}
	locked := credited.Sub(v.free)
	if locked.LT(sdkmath.NewInt(v.periods)) {
		return nil, fmt.Errorf("table: pocket %s: the locked %s udndr cannot give each of its %d periods one udndr", role, locked, v.periods)
	}
	start := genesis.Unix()
	// The end, start + periods x period_seconds, is a Unix time of 64 bits in the account: refuse it rather than wrap.
	if start < 0 || v.periodSeconds > (math.MaxInt64-start)/v.periods {
		return nil, fmt.Errorf("table: pocket %s: %d periods of %d seconds from the genesis time end beyond a 64-bit block time",
			role, v.periods, v.periodSeconds)
	}
	each := locked.QuoRaw(v.periods)
	periods := make(vestingtypes.Periods, v.periods)
	for i := range periods {
		amt := each
		if i == len(periods)-1 {
			amt = each.Add(locked.ModRaw(v.periods))
		}
		periods[i] = vestingtypes.Period{Length: v.periodSeconds, Amount: sdk.NewCoins(sdk.NewCoin(MainnetDenom, amt))}
	}
	acc, err := vestingtypes.NewPeriodicVestingAccount(base, sdk.NewCoins(sdk.NewCoin(MainnetDenom, locked)), start, periods)
	if err != nil {
		return nil, fmt.Errorf("pocket %s: %w", role, err)
	}
	return acc, nil
}

// moduleAccountNames maps the address of every module account this binary declares to its name.
func moduleAccountNames() map[string]string {
	out := map[string]string{}
	for name := range GetMaccPerms() {
		out[authtypes.NewModuleAddress(name).String()] = name
	}
	return out
}

// sameShape refuses a value whose object members differ from the default's, at every depth: a missing field
// would load as the type's zero, and an extra one names a parameter this binary does not have. Arrays and
// scalars are checked by the module's own validation, run on the whole genesis afterwards.
func sameShape(where string, def, got json.RawMessage) error {
	// Every value keeps the JSON type the binary writes there: a number where it writes a string would be
	// read through a float by every tool that is not the SDK codec.
	if !isJSONNull(def) && jsonKind(got) != jsonKind(def) {
		return fmt.Errorf("%s is a JSON %s, and the binary writes a %s there", where, jsonKind(got), jsonKind(def))
	}
	if !isJSONObject(def) {
		return nil
	}
	dobj, err := decodeObject(def)
	if err != nil {
		return fmt.Errorf("%s: default: %w", where, err)
	}
	gobj, err := decodeObject(got)
	if err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	keys := make([]string, 0, len(dobj))
	for k := range dobj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if err := exactKeys(gobj, keys); err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	for _, k := range keys {
		if err := sameShape(where+"."+k, dobj[k], gobj[k]); err != nil {
			return err
		}
	}
	return nil
}

func firstByte(raw json.RawMessage) byte {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return 0
	}
	return b[0]
}

// jsonKind names the JSON type of a value by its first byte.
func jsonKind(raw json.RawMessage) string {
	switch firstByte(raw) {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	case 0:
		return "nothing"
	default:
		return "number"
	}
}

func isJSONObject(raw json.RawMessage) bool { return firstByte(raw) == '{' }
func isJSONArray(raw json.RawMessage) bool  { return firstByte(raw) == '[' }
func isJSONNull(raw json.RawMessage) bool   { return string(bytes.TrimSpace(raw)) == "null" }

// appStatePath reads the object at a dotted path of an app state.
func appStatePath(state map[string]json.RawMessage, path string) (json.RawMessage, error) {
	parts := strings.Split(path, ".")
	cur, ok := state[parts[0]]
	if !ok {
		return nil, fmt.Errorf("the binary's genesis has no module %s", parts[0])
	}
	for _, p := range parts[1:] {
		obj, err := decodeObject(cur)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if cur, ok = obj[p]; !ok {
			return nil, fmt.Errorf("the binary's genesis has no %s", path)
		}
	}
	return cur, nil
}

// setAppStatePath replaces the value at a dotted path of an app state. The rest of each object it rewrites is
// carried as it was.
func setAppStatePath(state map[string]json.RawMessage, path string, value json.RawMessage) error {
	parts := strings.Split(path, ".")
	var set func(raw json.RawMessage, rest []string) (json.RawMessage, error)
	set = func(raw json.RawMessage, rest []string) (json.RawMessage, error) {
		if len(rest) == 0 {
			return value, nil
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		child, ok := obj[rest[0]]
		if !ok {
			return nil, fmt.Errorf("the binary's genesis has no %s", path)
		}
		nv, err := set(child, rest[1:])
		if err != nil {
			return nil, err
		}
		obj[rest[0]] = nv
		return json.Marshal(obj)
	}
	cur, ok := state[parts[0]]
	if !ok {
		return fmt.Errorf("the binary's genesis has no module %s", parts[0])
	}
	nv, err := set(cur, parts[1:])
	if err != nil {
		return err
	}
	state[parts[0]] = nv
	return nil
}

// assembleMainnetGenesis writes the genesis. Every amount comes from the table or the list, and their sum must be
// the total supply the table announces.
func assembleMainnetGenesis(cdc codec.Codec, defaults map[string]json.RawMessage, t *mainnetTable, list *ConversionList) (*genutiltypes.AppGenesis, error) {
	moduleNames := moduleAccountNames()
	funder := t.pockets[t.fundedBy]
	net := funder.amount.Sub(list.Total)
	if !net.IsPositive() {
		return nil, fmt.Errorf("the conversion list (%s udndr) takes all of pocket %s (%s udndr)", list.Total, t.fundedBy, funder.amount)
	}
	credited := func(role string) sdkmath.Int {
		if role == t.fundedBy {
			return net
		}
		return t.pockets[role].amount
	}

	byAddress := map[string]string{}
	for _, role := range mainnetPocketRoles {
		byAddress[t.pockets[role].address] = "pocket " + role
	}
	byAddress[list.Payer] = "the season's payer"
	for _, e := range list.Entries {
		if who, taken := byAddress[e.Address]; taken {
			return nil, fmt.Errorf("conversion list: %s is %s", e.Address, who)
		}
		if name, isModule := moduleNames[e.Address]; isModule {
			return nil, fmt.Errorf("conversion list: %s is the account of module %s", e.Address, name)
		}
	}
	for _, role := range mainnetPocketRoles {
		if t.pockets[role].address == list.Payer {
			return nil, fmt.Errorf("pocket %s is at the season's payer %s", role, list.Payer)
		}
	}

	sum := sdkmath.ZeroInt()
	var balances []banktypes.Balance
	var accounts []authtypes.GenesisAccount
	number := uint64(0)
	coins := func(a sdkmath.Int) sdk.Coins { return sdk.NewCoins(sdk.NewCoin(MainnetDenom, a)) }
	for _, role := range mainnetPocketRoles {
		p := t.pockets[role]
		amt := credited(role)
		sum = sum.Add(amt)
		balances = append(balances, banktypes.Balance{Address: p.address, Coins: coins(amt)})
		addr, err := sdk.AccAddressFromBech32(p.address)
		if err != nil {
			return nil, err
		}
		base := authtypes.NewBaseAccount(addr, nil, number, 0)
		number++
		module, held := moduleHeldPockets[role]
		switch {
		case held:
			// A real module account, so the state says what the address is, with the permissions this binary gives
			// it: neither x/emission nor x/distribution mints or burns.
			accounts = append(accounts, authtypes.NewModuleAccount(base, module, GetMaccPerms()[module]...))
		case p.vesting != nil:
			acc, err := vestingPocketAccount(base, role, amt, p.vesting, t.genesisTime)
			if err != nil {
				return nil, err
			}
			accounts = append(accounts, acc)
		default:
			accounts = append(accounts, base)
		}
	}
	for _, e := range list.Entries {
		sum = sum.Add(e.Amount)
		balances = append(balances, banktypes.Balance{Address: e.Address, Coins: coins(e.Amount)})
		addr, err := sdk.AccAddressFromBech32(e.Address)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, authtypes.NewBaseAccount(addr, nil, number, 0))
		number++
	}
	if !sum.Equal(t.totalSupply) {
		return nil, fmt.Errorf("the pockets and the conversion list credit %s udndr, and the table announces a total supply of %s", sum, t.totalSupply)
	}
	// The treasury's gentx delegates out of the treasury's balance, locked part first (x/bank DelegateCoins and the
	// account's TrackDelegation): 0 <= genesis_bond_udndr <= what the pocket credits.
	if bond := t.pockets[PocketTreasury].genesisBond; bond.GT(credited(PocketTreasury)) {
		return nil, fmt.Errorf("table: pocket treasury: genesis_bond_udndr is %s udndr, more than the %s udndr the pocket credits",
			bond, credited(PocketTreasury))
	}
	if err := crossCheckParams(t); err != nil {
		return nil, err
	}

	state := map[string]json.RawMessage{}
	for k, v := range defaults {
		state[k] = v
	}
	for _, path := range mainnetParamPaths {
		if err := setAppStatePath(state, path, t.params[path]); err != nil {
			return nil, err
		}
	}
	if err := setAppStatePath(state, "modelregistry.models", t.models); err != nil {
		return nil, err
	}

	authGen := authtypes.GetGenesisStateFromAppState(cdc, state)
	packed, err := authtypes.PackAccounts(accounts)
	if err != nil {
		return nil, err
	}
	authGen.Accounts = packed
	if state[authtypes.ModuleName], err = cdc.MarshalJSON(&authGen); err != nil {
		return nil, err
	}

	bankGen := banktypes.GetGenesisStateFromAppState(cdc, state)
	bankGen.Balances = banktypes.SanitizeGenesisBalances(balances)
	bankGen.Supply = coins(t.totalSupply)
	if state[banktypes.ModuleName], err = cdc.MarshalJSON(bankGen); err != nil {
		return nil, err
	}

	var emGen emissiontypes.GenesisState
	if err := cdc.UnmarshalJSON(state[emissiontypes.ModuleName], &emGen); err != nil {
		return nil, err
	}
	reserve := t.pockets[PocketReserve].amount
	if !reserve.IsUint64() || !t.totalSupply.IsUint64() {
		return nil, errors.New("the reserve and the total supply must fit the emission counters (uint64)")
	}
	emGen.State = mainnetEmissionState(reserve.Uint64(), t.totalSupply.Uint64())
	if state[emissiontypes.ModuleName], err = cdc.MarshalJSON(&emGen); err != nil {
		return nil, err
	}

	// Every project address withdraws its staking rewards to the emission module account, which sweeps them into
	// the Reserve: one entry each, in the order of their addresses (crossCheckParams has refused a duplicate).
	emissionAddr := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
	project := append([]string(nil), emGen.Params.ProjectAddresses...)
	sort.Strings(project)
	withdraw := make([]distrtypes.DelegatorWithdrawInfo, 0, len(project))
	for _, a := range project {
		withdraw = append(withdraw, distrtypes.DelegatorWithdrawInfo{DelegatorAddress: a, WithdrawAddress: emissionAddr})
	}
	var distGen distrtypes.GenesisState
	if err := cdc.UnmarshalJSON(state[distrtypes.ModuleName], &distGen); err != nil {
		return nil, err
	}
	distGen.DelegatorWithdrawInfos = withdraw
	// The community pocket is the community pool. InitGenesis of x/distribution requires the module account to hold
	// exactly the pool and the outstanding rewards, and a new chain owes no reward.
	distGen.FeePool.CommunityPool = sdk.NewDecCoinsFromCoins(coins(credited(PocketCommunity))...)
	if state[distrtypes.ModuleName], err = cdc.MarshalJSON(&distGen); err != nil {
		return nil, err
	}

	consensus := cmttypes.DefaultConsensusParams()
	if err := cmtjson.Unmarshal(t.consensusParams, consensus); err != nil {
		return nil, fmt.Errorf("table: consensus_params: %w", err)
	}
	if err := consensus.ValidateBasic(); err != nil {
		return nil, fmt.Errorf("table: consensus_params: %w", err)
	}
	// CometBFT v0.39 and SDK v0.54 add an authority to the consensus parameters: when it is set, it replaces the
	// authority of every module for its parameter updates (x/gov on this network). The mainnet keeps x/gov.
	if consensus.Authority.Authority != "" {
		return nil, fmt.Errorf("table: consensus_params.authority is %q; the mainnet leaves it empty, so x/gov stays the authority of every module",
			consensus.Authority.Authority)
	}
	appState, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return &genutiltypes.AppGenesis{
		// Fixed, never the build's ldflags: two operators who build from the same inputs with two builds of the
		// same source write the same bytes. Neither field reaches the state.
		AppName:       Name,
		AppVersion:    "",
		GenesisTime:   t.genesisTime,
		ChainID:       t.chainID,
		InitialHeight: t.initialHeight,
		AppState:      appState,
		Consensus:     &genutiltypes.ConsensusGenesis{Params: consensus},
	}, nil
}

// crossCheckParams refuses parameters that contradict the pockets: the team share of x/jobs is paid to
// team_address, which is the team pocket (docs/ECONOMIE-MAINNET.md §2), every amount a module asks for is
// counted in the chain's denom (the bond, the governance deposits), and the project addresses of x/emission are
// the pockets of the project.
func crossCheckParams(t *mainnetTable) error {
	var jobs struct {
		TeamAddress string `json:"team_address"`
	}
	if err := json.Unmarshal(t.params["jobs.params"], &jobs); err != nil {
		return fmt.Errorf("table: params.jobs.params: %w", err)
	}
	if jobs.TeamAddress != t.pockets[PocketTeam].address {
		return fmt.Errorf("table: jobs.params.team_address is %q, and the team pocket is %s", jobs.TeamAddress, t.pockets[PocketTeam].address)
	}
	if err := checkMainnetJudges(t.params["jobs.params"]); err != nil { // epoch 16, genesis_mainnet_judges.go
		return err
	}
	if err := checkMainnetIBCClosed(t.params); err != nil { // R225, genesis_mainnet_ibc.go
		return err
	}
	var staking struct {
		BondDenom string `json:"bond_denom"`
	}
	if err := json.Unmarshal(t.params["staking.params"], &staking); err != nil {
		return fmt.Errorf("table: params.staking.params: %w", err)
	}
	if staking.BondDenom != MainnetDenom {
		return fmt.Errorf("table: staking.params.bond_denom is %q, not %s", staking.BondDenom, MainnetDenom)
	}
	var gov struct {
		MinDeposit          []sdk.Coin `json:"min_deposit"`
		ExpeditedMinDeposit []sdk.Coin `json:"expedited_min_deposit"`
	}
	if err := json.Unmarshal(t.params["gov.params"], &gov); err != nil {
		return fmt.Errorf("table: params.gov.params: %w", err)
	}
	for name, cs := range map[string][]sdk.Coin{"min_deposit": gov.MinDeposit, "expedited_min_deposit": gov.ExpeditedMinDeposit} {
		if len(cs) == 0 {
			return fmt.Errorf("table: gov.params.%s is empty", name)
		}
		for _, c := range cs {
			if c.Denom != MainnetDenom {
				return fmt.Errorf("table: gov.params.%s is in %q, not %s", name, c.Denom, MainnetDenom)
			}
		}
	}
	// The project addresses are the pockets of the project, no fewer and no more (docs/ECONOMIE-MAINNET.md §2): they
	// earn no presence pay, and each withdraws its staking rewards to the emission module account, which sweeps them
	// into the Reserve (CheckLaunchValidatorEconomy checks the withdraw entries the builder writes for them). The
	// validator gate lets only project addresses bond, so without the validator pocket InitChain refuses its gentx,
	// and without the treasury its delegation. Each address is written once and in canonical form: the withdraw
	// entries are compared as strings.
	var emission struct {
		ProjectAddresses []string `json:"project_addresses"`
	}
	if err := json.Unmarshal(t.params["emission.params"], &emission); err != nil {
		return fmt.Errorf("table: params.emission.params: %w", err)
	}
	project := make(map[string]bool, len(emission.ProjectAddresses))
	for _, a := range emission.ProjectAddresses {
		if err := canonicalAccountAddress(a); err != nil {
			return fmt.Errorf("table: emission.params.project_addresses: %w", err)
		}
		if project[a] {
			return fmt.Errorf("table: emission.params.project_addresses lists %s twice", a)
		}
		project[a] = true
	}
	if val := t.pockets[PocketValidator].address; !project[val] {
		return fmt.Errorf("table: the validator pocket %s is not in emission.params.project_addresses, and the validator gate would refuse its gentx", val)
	}
	pockets := map[string]bool{}
	for _, role := range projectPocketRoles {
		addr := t.pockets[role].address
		pockets[addr] = true
		if !project[addr] {
			return fmt.Errorf("table: emission.params.project_addresses lacks the %s pocket %s, and every pocket of the project is a project address", role, addr)
		}
	}
	for _, a := range emission.ProjectAddresses {
		if !pockets[a] {
			return fmt.Errorf("table: emission.params.project_addresses lists %s, which is not a pocket of the project", a)
		}
	}
	return presenceCadenceOfTable(t)
}

// presenceCadenceOfTable applies the cadence rule between x/jobs and x/emission to the table (R169,
// x/jobs/types::CheckPresenceCadence): with GPU presence paid, availability challenges armed, and with the
// prorata on, an emission epoch of whole challenge windows that forgives fewer challenges than it holds.
func presenceCadenceOfTable(t *mainnetTable) error {
	var jobs struct {
		AvailEpochBlocks flexUint64 `json:"avail_epoch_blocks"`
		PresenceProrata  *struct {
			Enabled        bool       `json:"enabled"`
			ForgivenChecks flexUint64 `json:"forgiven_checks"`
		} `json:"presence_prorata"`
	}
	if err := json.Unmarshal(t.params["jobs.params"], &jobs); err != nil {
		return fmt.Errorf("table: params.jobs.params: %w", err)
	}
	var emission struct {
		Model       json.RawMessage `json:"model"`
		EpochBlocks flexUint64      `json:"epoch_blocks"`
		Presence    *struct {
			GpuEnabled bool `json:"gpu_enabled"`
		} `json:"presence"`
	}
	if err := json.Unmarshal(t.params["emission.params"], &emission); err != nil {
		return fmt.Errorf("table: params.emission.params: %w", err)
	}
	jp := jobstypes.Params{AvailEpochBlocks: uint64(jobs.AvailEpochBlocks)}
	if pr := jobs.PresenceProrata; pr != nil {
		jp.PresenceProrata = &jobstypes.PresenceProrataParams{Enabled: pr.Enabled, ForgivenChecks: uint64(pr.ForgivenChecks)}
	}
	model := strings.Trim(string(emission.Model), `"`)
	presenceModel := model == emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE.String() ||
		model == strconv.Itoa(int(emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE))
	gpuPaid := presenceModel && emission.Presence != nil && emission.Presence.GpuEnabled
	if err := jobstypes.CheckPresenceCadence(jp, uint64(emission.EpochBlocks), gpuPaid); err != nil {
		return fmt.Errorf("table: %w", err)
	}
	return nil
}

// flexUint64 reads an unsigned integer written as a JSON number or as a string of digits, the two forms a
// table of protobuf JSON can hold; absent or null reads 0.
type flexUint64 uint64

func (f *flexUint64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexUint64(v)
	return nil
}

// mainnetEmissionState is the engine state of a chain that has run no epoch, with the reserve the emission
// module holds and last_supply at the initial supply. Every field of EmissionState is set here by name;
// TestMainnetEmissionStateNamesEveryField fails when the message gains one this function does not set.
func mainnetEmissionState(reserve, supply uint64) *emissiontypes.EmissionState {
	return &emissiontypes.EmissionState{
		Reserve:                  reserve,
		WorkPool:                 0, // nothing released before the first epoch
		AvailPool:                0,
		SecurityDistributedTotal: 0,
		LastEpoch:                0, // no epoch has run
		LastSupply:               supply,
		WorkPaidTotal:            0, // nothing paid from a pool yet
		AvailPaidTotal:           0,
		JudgeFees:                0, // epoch 16: no job has reached finality yet
		JudgePaidTotal:           0,
		UnwoundPaidTotal:         0, // G90: nothing unwound yet
	}
}

// VerifyMainnetGenesis compares a genesis file to the genesis the inputs build, and refuses a state without the
// launch validator economy (app/validator_economy.go::CheckLaunchValidatorEconomy). After the gentxs are
// collected, only genutil.gen_txs may differ; requireGenTx then asks for the launch's gentxs as checkGenTxs reads
// them: the validator pocket's MsgCreateValidator, then the treasury's MsgDelegate when the table bonds it.
func VerifyMainnetGenesis(cdc codec.Codec, defaults map[string]json.RawMessage, in MainnetInputs, chk MainnetChecks, gen *genutiltypes.AppGenesis, requireGenTx bool) error {
	tbl, err := parseMainnetTable(in.Table, defaults)
	if err != nil {
		return err
	}
	list, err := ReadConversionList(in.List, in.ListSHA256, in.ListTotalUdndr, tbl.capU)
	if err != nil {
		return err
	}
	want, err := assembleMainnetGenesis(cdc, defaults, tbl, list)
	if err != nil {
		return err
	}
	// The genesis time is compared as written (UTC, with Z), the same instant under an offset included.
	if gen.ChainID != want.ChainID || gen.GenesisTime.Format(time.RFC3339Nano) != want.GenesisTime.Format(time.RFC3339Nano) ||
		gen.InitialHeight != want.InitialHeight {
		return fmt.Errorf("chain_id, genesis_time or initial_height differ from the table (%s %s %d, the table gives %s %s %d)",
			gen.ChainID, gen.GenesisTime.Format(time.RFC3339Nano), gen.InitialHeight, want.ChainID, want.GenesisTime.Format(time.RFC3339Nano), want.InitialHeight)
	}
	if gen.AppName != want.AppName || gen.AppVersion != want.AppVersion {
		return fmt.Errorf("app_name %q and app_version %q differ from the builder's %q and %q", gen.AppName, gen.AppVersion, want.AppName, want.AppVersion)
	}
	if len(gen.AppHash) != 0 {
		return errors.New("the genesis carries an app_hash, and a new chain has none")
	}
	if gen.Consensus == nil || gen.Consensus.Params == nil || !reflect.DeepEqual(gen.Consensus.Params, want.Consensus.Params) {
		return errors.New("the consensus parameters differ from the table's")
	}
	if gen.Consensus != nil && len(gen.Consensus.Validators) != 0 {
		return errors.New("the genesis lists consensus validators, and they come from the gentxs only")
	}

	var got, exp map[string]json.RawMessage
	if err := json.Unmarshal(gen.AppState, &got); err != nil {
		return fmt.Errorf("app_state: %w", err)
	}
	if err := json.Unmarshal(want.AppState, &exp); err != nil {
		return err
	}
	genTxs, err := genutilTxs(cdc, got)
	if err != nil {
		return err
	}
	// Compare every module with the gentxs set aside: they are the one part a validator adds.
	strip := func(state map[string]json.RawMessage) (map[string]any, error) {
		out := map[string]any{}
		for k, v := range state {
			// Numbers are compared as their digits, never through a float.
			dec := json.NewDecoder(bytes.NewReader(v))
			dec.UseNumber()
			var x any
			if err := dec.Decode(&x); err != nil {
				return nil, fmt.Errorf("app_state.%s: %w", k, err)
			}
			if k == genutiltypes.ModuleName {
				if m, ok := x.(map[string]any); ok {
					delete(m, "gen_txs")
				}
			}
			out[k] = x
		}
		return out, nil
	}
	g, err := strip(got)
	if err != nil {
		return err
	}
	e, err := strip(exp)
	if err != nil {
		return err
	}
	for k := range e {
		if _, ok := g[k]; !ok {
			return fmt.Errorf("app_state has no %s", k)
		}
	}
	for k := range g {
		if _, ok := e[k]; !ok {
			return fmt.Errorf("app_state carries %s, which the table and the list do not build", k)
		}
	}
	names := make([]string, 0, len(g))
	for k := range g {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if !reflect.DeepEqual(g[k], e[k]) {
			return fmt.Errorf("app_state.%s differs from what the table and the list build", k)
		}
	}
	if chk.ValidateGenesis == nil {
		return errors.New("no module validation given")
	}
	if err := chk.ValidateGenesis(got); err != nil {
		return fmt.Errorf("module validation: %w", err)
	}
	// The validator economy of the launch. BuildMainnetGenesis runs this verification, so a table without it is
	// refused at the build too.
	if err := CheckLaunchValidatorEconomy(cdc, got); err != nil {
		return fmt.Errorf("launch validator economy: %w", err)
	}
	// The enforced model registry (genesis_mainnet_models.go::CheckMainnetModels).
	if err := CheckMainnetModels(cdc, got, want.InitialHeight); err != nil {
		return fmt.Errorf("model registry: %w", err)
	}
	// Pay that reaches only the miners that work (genesis_mainnet_pay.go::CheckMainnetPresencePay).
	if err := CheckMainnetPresencePay(cdc, got); err != nil {
		return fmt.Errorf("presence pay: %w", err)
	}
	if !requireGenTx {
		return nil
	}
	if len(genTxs) == 0 {
		return errors.New("genutil.gen_txs is empty: collect the validator's gentx first")
	}
	return checkGenTxs(genTxs, chk, tbl)
}

func genutilTxs(cdc codec.Codec, state map[string]json.RawMessage) ([]json.RawMessage, error) {
	raw, ok := state[genutiltypes.ModuleName]
	if !ok {
		return nil, errors.New("app_state has no genutil")
	}
	var g genutiltypes.GenesisState
	if err := cdc.UnmarshalJSON(raw, &g); err != nil {
		return nil, fmt.Errorf("app_state.genutil: %w", err)
	}
	return g.GenTxs, nil
}

// checkGenTxs accepts the gentxs of the launch in the order InitChain delivers them (x/genutil/gentx.go,
// DeliverGenTxs): first one MsgCreateValidator signed for the validator pocket, in the chain's denom, bonding at most
// what that pocket holds; then, when the table bonds part of the treasury at genesis, one MsgDelegate of exactly
// treasury.genesis_bond_udndr from the treasury to that validator. Each gentx holds one message and pays no fee.
// Anything else is refused: another count, another order, another sender, validator, denom or amount.
func checkGenTxs(txs []json.RawMessage, chk MainnetChecks, t *mainnetTable) error {
	if chk.DecodeTx == nil {
		return errors.New("no transaction decoder given")
	}
	pocket := t.pockets[PocketValidator]
	_, pocketBz, err := bech32.DecodeAndConvert(pocket.address)
	if err != nil {
		return err
	}
	treasury := t.pockets[PocketTreasury]
	_, treasuryBz, err := bech32.DecodeAndConvert(treasury.address)
	if err != nil {
		return err
	}
	want := 1
	if treasury.genesisBond.IsPositive() {
		want = 2
	}
	if len(txs) != want {
		if want == 1 {
			return fmt.Errorf("genutil.gen_txs holds %d gentx(s), and the table makes one: the validator pocket's MsgCreateValidator, the treasury bonding nothing at genesis", len(txs))
		}
		return fmt.Errorf("genutil.gen_txs holds %d gentx(s), and the table makes two: the validator pocket's MsgCreateValidator, then the treasury's MsgDelegate of %s udndr",
			len(txs), treasury.genesisBond)
	}
	for i, raw := range txs {
		tx, err := chk.DecodeTx(raw)
		if err != nil {
			return fmt.Errorf("gentx %d: %w", i, err)
		}
		// A gentx pays no fee: a fee would move coins from a pocket to fee_collector at InitChain, which the
		// rest of this file guarantees no account but the pockets, the bonded pool and the list holds.
		feeTx, ok := tx.(sdk.FeeTx)
		if !ok {
			return fmt.Errorf("gentx %d carries no fee field to check", i)
		}
		if !feeTx.GetFee().IsZero() {
			return fmt.Errorf("gentx %d pays a fee of %s, and a genesis transaction pays none", i, feeTx.GetFee())
		}
		if g := feeTx.FeeGranter(); len(g) != 0 {
			return fmt.Errorf("gentx %d names a fee granter, and a genesis transaction has none", i)
		}
		msgs := tx.GetMsgs()
		if len(msgs) != 1 {
			return fmt.Errorf("gentx %d holds %d messages, and a gentx holds one", i, len(msgs))
		}
		signer, signerAddr := pocketBz, pocket.address
		if i == 0 {
			if err := checkValidatorGenTx(msgs[0], pocket, pocketBz); err != nil {
				return fmt.Errorf("gentx 0 %w", err)
			}
		} else {
			if err := checkTreasuryGenTx(msgs[0], treasury, treasuryBz, pocketBz); err != nil {
				return fmt.Errorf("gentx 1 %w", err)
			}
			signer, signerAddr = treasuryBz, treasury.address
		}
		// A signed transaction's fee payer is its first signer unless it names another, which would pay at InitChain.
		if p := feeTx.FeePayer(); len(p) != 0 && !bytes.Equal(p, signer) {
			return fmt.Errorf("gentx %d names another fee payer than its signer %s", i, signerAddr)
		}
	}
	return nil
}

// checkValidatorGenTx accepts the first gentx's message: the validator pocket's MsgCreateValidator in the chain's
// denom, bonding exactly the table's validator.genesis_bond_udndr (R129: 600 000 of its 700 000 DNDR).
func checkValidatorGenTx(msg sdk.Msg, pocket *mainnetPocket, pocketBz []byte) error {
	mcv, ok := msg.(*stakingtypes.MsgCreateValidator)
	if !ok {
		return fmt.Errorf("holds a %T, and the first gentx is the validator pocket's MsgCreateValidator", msg)
	}
	_, valBz, err := bech32.DecodeAndConvert(mcv.ValidatorAddress)
	if err != nil {
		return fmt.Errorf("has the validator address %q: %w", mcv.ValidatorAddress, err)
	}
	if !bytes.Equal(valBz, pocketBz) {
		return fmt.Errorf("is signed for %s, not for the validator pocket %s", mcv.ValidatorAddress, pocket.address)
	}
	if mcv.Value.Denom != MainnetDenom {
		return fmt.Errorf("bonds %s, not %s", mcv.Value.Denom, MainnetDenom)
	}
	if mcv.Value.Amount.IsNil() || !mcv.Value.Amount.Equal(pocket.genesisBond) {
		return fmt.Errorf("bonds %s udndr of the validator pocket, and the table's genesis_bond_udndr is %s", mcv.Value.Amount, pocket.genesisBond)
	}
	return nil
}

// checkTreasuryGenTx accepts the second gentx's message: the treasury's MsgDelegate of exactly the table's
// genesis_bond_udndr, in the chain's denom, to the validator the first gentx creates.
func checkTreasuryGenTx(msg sdk.Msg, treasury *mainnetPocket, treasuryBz, validatorBz []byte) error {
	md, ok := msg.(*stakingtypes.MsgDelegate)
	if !ok {
		return fmt.Errorf("holds a %T, and the second gentx is the treasury's MsgDelegate", msg)
	}
	_, delBz, err := bech32.DecodeAndConvert(md.DelegatorAddress)
	if err != nil {
		return fmt.Errorf("has the delegator address %q: %w", md.DelegatorAddress, err)
	}
	if !bytes.Equal(delBz, treasuryBz) {
		return fmt.Errorf("delegates from %s, not from the treasury pocket %s", md.DelegatorAddress, treasury.address)
	}
	_, valBz, err := bech32.DecodeAndConvert(md.ValidatorAddress)
	if err != nil {
		return fmt.Errorf("has the validator address %q: %w", md.ValidatorAddress, err)
	}
	if !bytes.Equal(valBz, validatorBz) {
		return fmt.Errorf("delegates to %s, not to the validator pocket's validator", md.ValidatorAddress)
	}
	if md.Amount.Denom != MainnetDenom {
		return fmt.Errorf("bonds %s, not %s", md.Amount.Denom, MainnetDenom)
	}
	if md.Amount.Amount.IsNil() || !md.Amount.Amount.Equal(treasury.genesisBond) {
		return fmt.Errorf("bonds %s udndr of the treasury, and the table's genesis_bond_udndr is %s", md.Amount.Amount, treasury.genesisBond)
	}
	return nil
}
