package app

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// R225: IBC is closed at the mainnet genesis and opened later by a parameter vote. The builder refuses a table that
// opens any of its five switches: the interchain-accounts host and its message list, the controller, and the two
// directions of transfer. The fixture is closed (newMainnetFixture) and builds; each switch opened alone is refused
// for its own message, and a table that leaves a switch out is refused before (sameShape).
func TestMainnetIBCIsClosedAtGenesis(t *testing.T) {
	f := newMainnetFixture(t)
	_, err := f.build(t)
	require.NoError(t, err, "the closed fixture must build, otherwise the cases below go red for the wrong reason")

	for _, tc := range []struct {
		name, path, key string
		open            any
		want            string
	}{
		{"host on", "interchainaccounts.host_genesis_state.params", "host_enabled", true, "interchainaccounts.host_genesis_state.params.host_enabled is true"},
		{"host messages", "interchainaccounts.host_genesis_state.params", "allow_messages", []any{"*"}, "interchainaccounts.host_genesis_state.params.allow_messages lists 1 message type"},
		{"controller on", "interchainaccounts.controller_genesis_state.params", "controller_enabled", true, "interchainaccounts.controller_genesis_state.params.controller_enabled is true"},
		{"transfer sends", "transfer.params", "send_enabled", true, "transfer.params.send_enabled is true"},
		{"transfer receives", "transfer.params", "receive_enabled", true, "transfer.params.receive_enabled is true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.param(tc.path)[tc.key] = tc.open
			_, err := f.build(t)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "R225")
		})
	}
}
