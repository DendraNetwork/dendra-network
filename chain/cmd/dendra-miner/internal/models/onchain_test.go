package models

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// TestDeclareOnChain runs one declaration pass of the kit's own code against a real node, through the real
// dendrad CLI. It runs only when the end-to-end bench of the served models sets DENDRA_MODELS_E2E_MINER
// (dendra/onchain-staging/dendra_served_models_disposable_test.sh, on a disposable chain); otherwise it is
// skipped and says so. The bench reads the report it prints on the line MODELS_E2E_REPORT.
//
// Environment: DENDRA_MODELS_E2E_MINER (miner id, also its key name), _NODE, _CHAIN_ID, _KEYRING_DIR,
// _HOME, _WORK (comma-separated, the settings' models= line), _EMBEDDER, _JUDGE (1 for the judge role on),
// _WANT (the state the pass must end in: declared or agreed).
func TestDeclareOnChain(t *testing.T) {
	get := func(k string) string { return os.Getenv("DENDRA_MODELS_E2E_" + k) }
	id := get("MINER")
	if id == "" {
		t.Skip("DENDRA_MODELS_E2E_MINER unset: run by the served models disposable bench only")
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		t.Fatal(err)
	}
	chaincli.Use(runner)
	c := &chaincli.Chain{Node: get("NODE"), ChainID: get("CHAIN_ID"), ID: id, KeyDir: get("KEYRING_DIR"), Backend: "test", Home: get("HOME")}
	var work []string
	for _, w := range strings.Split(get("WORK"), ",") {
		if w = strings.TrimSpace(w); w != "" {
			work = append(work, w)
		}
	}
	d := &Declarer{Chain: c, ID: id, Wish: Wish{Work: work, Embedder: get("EMBEDDER"), Judge: get("JUDGE") == "1"}}
	r := d.Pass(time.Now())
	b, _ := json.Marshal(r)
	t.Logf("MODELS_E2E_REPORT %s", b)
	if want := get("WANT"); r.State != want {
		t.Fatalf("state %q, want %q: %s", r.State, want, r.Why)
	}
}
