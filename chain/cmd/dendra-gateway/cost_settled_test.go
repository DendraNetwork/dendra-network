package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Bench of cost_udndr, the cost a priced question reports. The chain ignores the reward a
// settlement names: SettleSemantic shares the whole escrow less the burn among the winners
// (x/jobs/keeper/msg_server_settle_semantic.go::SettleSemantic, `per := distributable /
// uint64(nWin)`, only the remainder of that division going back to the client), and the
// optimistic branch pays the whole escrow too (settleOptimistic). So the client pays the escrow
// in both verification modes, and a cost below it under-reports what left its account.

const costChainScript = `#!/bin/sh
H=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
for key do :; done
case "$1 $2 $3" in
  "query jobs params") echo '{"params":{"verification_mode":'"$GW_MODE"',"enforce_model_registry":false}}' ;;
  "query jobs assigned-committee") echo '{"members":["dm1","dm2","dm3"]}' ;;
  "query jobs list-miner") echo '{"miner":[{"miner_id":"dm1","operator":"o1","enc_pubkey":"'"$GW_PUB"'"},{"miner_id":"dm2","operator":"o2","enc_pubkey":"'"$GW_PUB"'"},{"miner_id":"dm3","operator":"o3","enc_pubkey":"'"$GW_PUB"'"}],"pagination":{}}' ;;
  "query jobs get-beacon") echo '{"beacon":{"job_id":"'"$key"'","seed":"1234567890123456"}}' ;;
  "query jobs get-commit") echo '{"commit":{"job_id":"'"$key"'","result_commit":"abc"}}' ;;
  "query tx "*|"query tx") echo '{"txhash":"'$H'","height":"9","code":0,"tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"0"}]}}}}' ;;
  "tx jobs "*|"tx jobs") echo '{"txhash":"'$H'","code":0}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`

func costFixture(t *testing.T, mode string) *networkJobs {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(costChainScript), 0700); err != nil {
		t.Fatal(err)
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GW_MODE", mode)
	t.Setenv("GW_PUB", hex.EncodeToString(key.PublicKey().Bytes()))
	// A relay that holds the sealed requests and has no answer yet: no miner has answered.
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(200)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(relay.Close)
	cfg := &config{chainRead: "cli", env: envReader(nil), committeeK: 3}
	chain := newChainClient(cfg, func(string, ...any) {})
	chain.chainIDv = gasTestnetChainID // the one chain where no gas price is sent
	return &networkJobs{cfg: cfg, chain: chain, relay: newRelayClient(relay.URL, "", nil), logf: func(string, ...any) {}}
}

func TestCostIsTheEscrowTheChainTakes(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run("mode "+mode, func(t *testing.T) {
			jobs := costFixture(t, mode)
			// The metered price: escrow 500 + 10 x (1 + 32) = 830, the metered fee 520 shared by three.
			r, err := jobs.quickMetered("prompt", 500, 10, 32, "payer", "", 0)
			if err != nil {
				t.Fatal(err)
			}
			if r.FeeEscrow == nil || r.FeeActual == nil || *r.FeeEscrow != 830 || *r.FeeActual != *r.FeeEscrow {
				t.Errorf("metered: escrow %v, cost %v; the chain takes the escrow, 830", deref(r.FeeEscrow), deref(r.FeeActual))
			}
			// The registry price of a free question: escrow 1000, a reward of 333 to each of three.
			r, err = jobs.quickPriced("prompt", 1000, 32, "payer", "", 0, &txMeter{})
			if err != nil {
				t.Fatal(err)
			}
			if r.FeeEscrow == nil || r.FeeActual == nil || *r.FeeEscrow != 1000 || *r.FeeActual != *r.FeeEscrow {
				t.Errorf("priced: escrow %v, cost %v; the chain takes the escrow, 1000", deref(r.FeeEscrow), deref(r.FeeActual))
			}
			if !strings.Contains(r.JID, "x") || r.Settle == nil || !r.Settle.Settled {
				t.Errorf("the priced question did not settle: %+v", r.Settle)
			}
		})
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
