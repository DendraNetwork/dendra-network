package app

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The welcome decided by R273 and R275: 30 days without stake from the genesis, then the required stake rises in a
// straight line to the minimum of each role at day 60, when the welcome ends (ramp_end_time = end_time).
const (
	mainnetRampStartSeconds = 30 * 24 * 60 * 60
	mainnetWelcomeSeconds   = 60 * 24 * 60 * 60
)

// TestMainnetGenesisFromTheDecidedTable builds the mainnet genesis from the decided values of the mainnet table
// (dendra/onchain-staging/mainnet-genesis-table.json, the table dendra_genesis_garde.sh --mainnet judges against),
// over the builder fixture: every decided value is written at its path, and each entry the table still leaves to
// decide takes the stand-in below, which follows the rule its decide text gives for step 4 (the key ceremony, the
// genesis date, the release). BuildMainnetGenesis then runs every module's genesis validation (Params.Validate of
// x/jobs and x/emission among them) and the builder's own checks (crossCheckParams, the presence cadence and pay,
// the model registry, the judges).
//
// It runs only when DENDRA_MAINNET_TABLE names the table, which is not in the public tree. The bench
// dendra/onchain-staging/dendra_genesis_table_decided_test.sh drives it and runs the mainnet guard on the genesis
// written to DENDRA_DECIDED_GENESIS_OUT, with the season list written to DENDRA_DECIDED_LIST_OUT.
func TestMainnetGenesisFromTheDecidedTable(t *testing.T) {
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		t.Skip("DENDRA_MAINNET_TABLE is not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab))
	require.NotEmpty(t, tab.Entries, "the table has no entries")

	f := newMainnetFixture(t)
	rampStart := strconv.FormatInt(mainnetTestTime.Unix()+mainnetRampStartSeconds, 10)
	welcomeEnd := strconv.FormatInt(mainnetTestTime.Unix()+mainnetWelcomeSeconds, 10)
	standIns := map[string]any{
		// R189 (B): the key ceremony of step 4.
		"emission.params.project_addresses": f.param("emission.params")["project_addresses"],
		"jobs.params.team_address":          f.address(PocketTeam),
		"jobs.params.card_proof.attestor":   testAccount("card attestor"),
		"supply.pockets.treasury_address":   f.address(PocketTreasury),
		"supply.pockets.startup_address":    f.address(PocketStartup),
		"supply.pockets.validator_address":  f.address(PocketValidator),
		"supply.pockets.team_address":       f.address(PocketTeam),
		// R197: the launch date itself, posed at step 4; the fixture's test time.
		"genesis_time": f.table["genesis_time"],
		// R273, R275: genesis_time + 30 days and + 60 days, posed with genesis_time at step 4.
		"jobs.params.open_phase.ramp_start_time": rampStart,
		"jobs.params.open_phase.ramp_end_time":   welcomeEnd,
		"jobs.params.open_phase.end_time":        welcomeEnd,
		// R189 (A): the kit_version of the mainnet kit, read from VERSION at the release.
		"jobs.params.min_kit_version": "4",
	}

	paths := make([]string, 0, len(tab.Entries))
	for p := range tab.Entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	used := map[string]bool{}
	for _, p := range paths {
		e := tab.Entries[p]
		if _, open := e["decide"]; open {
			s, ok := standIns[p]
			require.Truef(t, ok, "%s is still to decide in the table and has no stand-in here: write how step 4 fills it", p)
			used[p] = true
			f.placeDecided(t, p, s)
			continue
		}
		v, ok := e["value"]
		require.Truef(t, ok, "table entry %s holds neither a value nor a decide", p)
		f.placeDecided(t, p, v)
	}
	for p := range standIns {
		require.Truef(t, used[p], "the stand-in of %s is stale: the table decides it now", p)
	}

	gen, err := f.build(t)
	require.NoError(t, err, "the decided table does not build a mainnet genesis")

	if out := os.Getenv("DENDRA_DECIDED_GENESIS_OUT"); out != "" {
		require.NoError(t, gen.SaveAs(out))
	}
	if out := os.Getenv("DENDRA_DECIDED_LIST_OUT"); out != "" {
		require.NoError(t, os.WriteFile(out, f.inputs(t).List, 0o600))
	}
}

// placeDecided writes one entry of the mainnet table into the builder's table: the top-level chain_id, the supply
// and its pockets, the consensus parameters, or a module parameter under its params object. A nested group the
// builder's table leaves null is opened; any other non-object on the way is a path the builder does not have.
func (f *mainnetFixture) placeDecided(t *testing.T, path string, v any) {
	t.Helper()
	switch {
	case strings.HasPrefix(path, "node."):
		// The node's configuration (node.minimum_gas_prices, R225): no input of the builder, read by the kit.
	case path == "chain_id", path == "genesis_time":
		f.table[path] = v
	case path == "supply.total_udndr":
		f.table["total_supply_udndr"] = v
	case path == "supply.conversion_funded_by":
		f.table["conversion"].(map[string]any)["funded_by"] = v
	case path == "supply.conversion_cap_udndr":
		f.table["conversion"].(map[string]any)["cap_udndr"] = v
	case path == "supply.pockets.treasury_genesis_bond_udndr":
		f.pocket(PocketTreasury)["genesis_bond_udndr"] = v
	case path == "supply.pockets.validator_genesis_bond_udndr":
		f.pocket(PocketValidator)["genesis_bond_udndr"] = v
	case strings.HasPrefix(path, "supply.pockets.") && strings.HasSuffix(path, "_address"):
		// supply.pockets.<role>_address, filled at the key ceremony: the address the builder's table gives the pocket.
		role := strings.TrimSuffix(strings.TrimPrefix(path, "supply.pockets."), "_address")
		p, ok := f.table["pockets"].(map[string]any)[role].(map[string]any)
		require.Truef(t, ok, "%s: the builder has no pocket %q", path, role)
		_, has := p["address"]
		require.Truef(t, has, "%s: the builder's pocket %q has no address (a module holds it)", path, role)
		p["address"] = v
	case strings.HasPrefix(path, "supply.vesting."):
		// supply.vesting.<role>.<key>: the lock of a vesting pocket. The table writes every value as a string of
		// digits; the builder reads the two counts as JSON numbers (parseVesting) and the free part as a string.
		parts := strings.Split(strings.TrimPrefix(path, "supply.vesting."), ".")
		require.Lenf(t, parts, 2, "%s: not supply.vesting.<role>.<key>", path)
		lock, ok := f.pocket(parts[0])["vesting"].(map[string]any)
		require.Truef(t, ok, "%s: the builder's pocket %q carries no lock", path, parts[0])
		_, known := lock[parts[1]]
		require.Truef(t, known, "%s: the builder's lock has no %q", path, parts[1])
		if parts[1] == "free_udndr" {
			lock[parts[1]] = v
			break
		}
		var s string
		require.NoErrorf(t, json.Unmarshal(asRaw(t, v), &s), "%s: a count written as a string of digits", path)
		lock[parts[1]] = json.Number(s)
	case strings.HasPrefix(path, "supply.pockets.") && strings.HasSuffix(path, "_udndr"):
		role := strings.TrimSuffix(strings.TrimPrefix(path, "supply.pockets."), "_udndr")
		p, ok := f.table["pockets"].(map[string]any)[role].(map[string]any)
		require.Truef(t, ok, "%s: the builder has no pocket %q", path, role)
		p["amount_udndr"] = v
	case strings.HasPrefix(path, "consensus.params."):
		setNestedParam(t, path, f.table["consensus_params"].(map[string]any), strings.Split(strings.TrimPrefix(path, "consensus.params."), "."), v)
	default:
		i := strings.Index(path, ".params.")
		require.Truef(t, i > 0, "%s: no place in the builder's table", path)
		obj, ok := f.table["params"].(map[string]any)[path[:i+len(".params")]].(map[string]any)
		require.Truef(t, ok, "%s: the builder's table has no %s", path, path[:i+len(".params")])
		setNestedParam(t, path, obj, strings.Split(path[i+len(".params."):], "."), v)
	}
}

// asRaw is a table value as JSON: the table's raw bytes as they are, a stand-in encoded.
func asRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	if raw, ok := v.(json.RawMessage); ok {
		return raw
	}
	bz, err := json.Marshal(v)
	require.NoError(t, err)
	return bz
}

func setNestedParam(t *testing.T, path string, obj map[string]any, keys []string, v any) {
	t.Helper()
	for _, k := range keys[:len(keys)-1] {
		next, ok := obj[k].(map[string]any)
		if !ok {
			require.Nilf(t, obj[k], "%s: %s is not an object in the builder's table", path, k)
			next = map[string]any{}
			obj[k] = next
		}
		obj = next
	}
	obj[keys[len(keys)-1]] = v
}
