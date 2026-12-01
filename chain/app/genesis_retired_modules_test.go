package app

import (
	"encoding/json"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/stretchr/testify/require"
)

// retiredModules are the SDK modules this network does not run (app_config.go): the binary wires none of them,
// the mainnet genesis builder writes none of them, and the genesis check refuses a file that carries one.
var retiredModules = []string{"circuit", "group", "nft", "params"}

func TestRetiredModulesAreNotWired(t *testing.T) {
	f := newMainnetFixture(t)
	versions := f.app.ModuleManager.GetVersionMap()
	perms := GetMaccPerms()
	blocked := BlockedAddresses()
	for _, name := range retiredModules {
		_, inManager := f.app.ModuleManager.Modules[name]
		require.False(t, inManager, "the module manager runs %s", name)
		_, inVersions := versions[name]
		require.False(t, inVersions, "the version map holds %s", name)
		_, inDefaults := f.defaults[name]
		require.False(t, inDefaults, "the default genesis holds %s", name)
		require.Nil(t, f.app.GetKey(name), "a store is mounted for %s", name)
		_, inPerms := perms[name]
		require.False(t, inPerms, "%s has a module account", name)
		require.False(t, blocked[name], "%s is a blocked address", name)
	}

	gen, err := f.build(t)
	require.NoError(t, err)
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	for _, name := range retiredModules {
		_, ok := state[name]
		require.False(t, ok, "the mainnet genesis builder writes %s", name)
	}
}

func TestMainnetVerifyRefusesARetiredModule(t *testing.T) {
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	for _, name := range retiredModules {
		t.Run(name, func(t *testing.T) {
			f := newMainnetFixture(t)
			gen, err := f.build(t)
			require.NoError(t, err)
			gen = f.withGenTxs(t, gen, f.genTxs(t, consKey)...)
			require.NoError(t, f.verify(t, gen, true), "the genesis as built is accepted")

			var state map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(gen.AppState, &state))
			state[name] = json.RawMessage("{}")
			out := *gen
			out.AppState, err = json.Marshal(state)
			require.NoError(t, err)
			require.ErrorContains(t, f.verify(t, &out, true), "app_state carries "+name)
		})
	}
}
