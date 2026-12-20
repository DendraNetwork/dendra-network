package main

// Reviewer bench, third pass: the release of an open-job at an unchanged sequence (1fbac97e).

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

func txIsOpen(body []byte) bool {
	var req struct {
		TxBytes string `json:"tx_bytes"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	return !txIsSettle(body) && req.TxBytes != ""
}

// Run 1: the node answers open-job A "code 5" and keeps it (refused-at-check). Run 2 reads the
// account at sequence s and releases A; A lands in a block before run 2 reads the sequence again in
// signAndSend, so B is signed at s+1 and both escrows exist. The release's premise, "the next
// open-job takes this very sequence", is not held by the code that signs it.
func TestRevReleasedOpenLandsAndTheNextTakesAnotherSequence(t *testing.T) {
	r := newRig(t, 100, nil)
	var heldA []byte
	phase := 0 // 0 run 1; 1 run 2 before its tx read; 2 after its tx read; 3 after resolveEarlier's account read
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
			phase = 3 // resolveEarlier's read: sequence s, A is released
		case phase == 3 && strings.HasPrefix(p, "/rest/cosmos/auth/v1beta1/account_info/"):
			phase = 4 // signAndSend's read: A lands in a block first
			rec := httptest.NewRecorder()
			inj, _ := http.NewRequest(http.MethodPost, "/rest/cosmos/tx/v1beta1/txs", io.NopCloser(bytes.NewReader(heldA)))
			inner.ServeHTTP(rec, inj)
			t.Logf("A injected: %s", strings.TrimSpace(rec.Body.String()))
		}
		return false
	})
	start := r.f.balance(r.d.addr)
	_, err1 := r.ask(t, fastOptions("q"))
	t.Logf("run 1: err=%v jobs=%d", err1, len(r.f.jobs))
	phase = 1
	out2, err2 := r.ask(t, fastOptions("q"))
	settled := out2 != nil && out2.Settled
	t.Logf("run 2: err=%v settled=%v jobs=%d spent=%d\njournal:\n%s", err2, settled, len(r.f.jobs), start-r.f.balance(r.d.addr), r.journalText())
	if len(r.f.jobs) > 1 {
		t.Fatalf("two escrows: %d jobs opened by the account across two runs", len(r.f.jobs))
	}
}
