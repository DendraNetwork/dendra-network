package main

import (
	"net/http"
	"strings"
	"testing"
)

// stateSyncCalls are the RPC methods a node that joins by state sync calls on its rpc_servers, read in CometBFT
// v0.39.4: light/provider/http/http.go (validatorSet calls Validators, signedHeader calls Commit) and
// statesync/stateprovider.go (State calls ConsensusParams through the light RPC client). status is how
// deploy/join.sh reads the head and the chain id before it picks the trust height, and block gives it the hash.
// The mainnet's only public RPC is behind this gate: without one of these, no new node can join from a snapshot,
// and after the first upgrade that breaks consensus no node can join at all (audit genese-2026-11-25, S5).
var stateSyncCalls = []string{"status", "block", "commit", "validators", "consensus_params"}

// Every call of the state-sync client passes the gate, in the two forms CometBFT's HTTP client uses (a JSON-RPC
// object posted to the base, and the path form), with the height it asks for.
func TestStateSyncClientCallsPass(t *testing.T) {
	n, g := setup(t)
	for _, m := range stateSyncCalls {
		if !isAllowed(m) {
			t.Errorf("%s is refused: the light client of a state-sync join calls it", m)
			continue
		}
		body := `{"jsonrpc":"2.0","id":3,"method":"` + m + `","params":{"height":"42"}}`
		if code, resp := post(t, g.URL+"/", body); code != http.StatusOK || !strings.Contains(resp, "answer") {
			t.Errorf("POST %s: %d %s", m, code, resp)
		}
		if code, _ := get(t, g.URL+"/"+m+"?height=42"); code != http.StatusOK {
			t.Errorf("GET /%s?height=42: %d", m, code)
		}
	}
	c := n.calls()
	for _, want := range []string{
		`POST / {"jsonrpc":"2.0","id":3,"method":"commit","params":{"height":"42"}}`,
		`POST / {"jsonrpc":"2.0","id":3,"method":"consensus_params","params":{"height":"42"}}`,
		"GET /commit?height=42 ",
		"GET /consensus_params?height=42 ",
	} {
		if !contains(c, want) {
			t.Errorf("the node did not receive %q unchanged; it saw %v", want, c)
		}
	}
}

// Opening the two methods opens nothing else: the light client's evidence report stays refused (it writes to the
// node), and so does every method that names a peer.
func TestStateSyncOpensNothingElse(t *testing.T) {
	for _, m := range []string{"broadcast_evidence", "net_info", "dump_consensus_state", "consensus_state", "genesis", "genesis_chunked"} {
		if isAllowed(m) {
			t.Errorf("%s is allowed", m)
		}
	}
	if len(allowed) != 12 {
		t.Errorf("%d methods allowed, want the 12 named in allowed.go: a new one needs its caller and its bench", len(allowed))
	}
}
