package main

// Reviewer bench, seventh pass (8e5d564b): "failed in its block" is a node's word, taken without the
// account's sequence it implies.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Run 1 leaves A unresolved (answer lost), A is kept by a holder. Run 2: the node answers A's hash
// with a block result of code 5 (a failed transaction would have moved the account's sequence; the
// node says the sequence is still s, which is the truth). The entry is closed "failed-in-block", no
// pin; A lands just before signAndSend reads the account, and C is signed at s+1.
func TestRevFabricatedFailureInBlockClosesAHeldOpening(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	held := openA(t, r)
	hashA := strings.ToUpper(held[0].hash)
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		if req.Method == http.MethodGet && strings.EqualFold(strings.TrimPrefix(req.URL.Path, "/rest/cosmos/tx/v1beta1/txs/"), hashA) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"tx_response": map[string]any{"txhash": hashA, "code": 5, "raw_log": "out of gas"}})
			return true
		}
		return false
	})
	f.mu.Lock()
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 2 { // run 2: pre-check is read 1; resolveEarlier closed A without reading; signAndSend is read 2
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	_, err2 := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	f.onAccountRead = nil
	f.mu.Unlock()
	t.Logf("run 2: %v\njobs=%d violations=%v\njournal:\n%s", err2, len(f.jobs), f.openViolations(), r.journalText())
	if bad := f.openViolations(); len(bad) > 0 {
		t.Fatalf("two escrows: %v", bad)
	}
}
