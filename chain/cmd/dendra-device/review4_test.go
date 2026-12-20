package main

// Reviewer bench, fourth pass (f6e93dd5): a released opening ("open-released", watched) never blocks.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Run 1: the node answers open-job A "code 5" and keeps it. Run 2 releases A with a pin at s; A lands
// before signAndSend reads the account, so the pin refuses B (good). Run 3: A is a watched entry; the
// node hides A's record, the watched entry is skipped, no pin is returned, and C is signed at s+1.
func TestRevWatchedReleaseNeverBlocksWhenTheNodeHidesIt(t *testing.T) {
	r := newRig(t, 100, nil)
	var heldA []byte
	jidA := ""
	phase := 0
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		p := req.URL.Path
		switch {
		case phase == 0 && p == "/rest/cosmos/tx/v1beta1/txs" && req.Method == http.MethodPost && txIsOpen(body):
			heldA = append([]byte(nil), body...)
			var in struct {
				TxBytes string `json:"tx_bytes"`
			}
			json.Unmarshal(body, &in)
			raw, _ := base64.StdEncoding.DecodeString(in.TxBytes)
			sum := sha256.Sum256(raw)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"tx_response": map[string]any{"txhash": strings.ToUpper(hex.EncodeToString(sum[:])), "code": 5, "raw_log": "mempool is full"}})
			return true
		case phase == 1 && strings.HasPrefix(p, "/rest/cosmos/tx/v1beta1/txs/"):
			phase = 2
		case phase == 2 && strings.HasPrefix(p, "/rest/cosmos/auth/v1beta1/account_info/"):
			phase = 3
		case phase == 3 && strings.HasPrefix(p, "/rest/cosmos/auth/v1beta1/account_info/"):
			phase = 4
			rec := httptest.NewRecorder()
			inj, _ := http.NewRequest(http.MethodPost, "/rest/cosmos/tx/v1beta1/txs", io.NopCloser(bytes.NewReader(heldA)))
			inner.ServeHTTP(rec, inj)
		case phase == 5 && jidA != "" && (p == "/rest/dendra/jobs/v1/job/"+jidA):
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"not found"}`))
			return true
		}
		return false
	})
	start := r.f.balance(r.d.addr)
	_, err1 := r.ask(t, fastOptions("q"))
	phase = 1
	_, err2 := r.ask(t, fastOptions("q"))
	for id := range r.f.jobs {
		jidA = id
	}
	t.Logf("run 1: %v\nrun 2: %v\njobs after run 2=%d (A=%s)", err1, err2, len(r.f.jobs), jidA)
	phase = 5
	out3, err3 := r.ask(t, fastOptions("q"))
	t.Logf("run 3: err=%v settled=%v jobs=%d spent=%d\njournal:\n%s", err3, out3 != nil && out3.Settled, len(r.f.jobs), start-r.f.balance(r.d.addr), r.journalText())
	if len(r.f.jobs) > 1 {
		t.Fatalf("two escrows: %d jobs, the watched release of A did not block run 3", len(r.f.jobs))
	}
}
