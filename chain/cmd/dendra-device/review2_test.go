package main

// Reviewer benches, second pass (money lens), against 678dc942.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func txIsSettle(body []byte) bool {
	var req struct {
		TxBytes string `json:"tx_bytes"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	raw, _ := base64.StdEncoding.DecodeString(req.TxBytes)
	tx, err := decodeTx(raw)
	if err != nil {
		return false
	}
	for _, m := range tx.GetMsgs() {
		if _, ok := m.(*jobstypes.MsgSettleSemantic); ok {
			return true
		}
	}
	return false
}

// A node that answers a settlement "refused at CheckTx (code 5)" while it relays it, and hides the
// "+paid" marker: the client does not count the fee of a refused transaction, so each retry is signed
// against the whole budget again. Every signed transaction is a fee anyone holding it can have taken.
func TestRevLyingCheckTxSettleOverspends(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.minGas = "1udndr" })
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		p := req.URL.Path
		switch {
		case p == "/rest/cosmos/tx/v1beta1/simulate" && txIsSettle(body):
			rec := httptest.NewRecorder()
			req.Body = io.NopCloser(bytes.NewReader(body))
			inner.ServeHTTP(rec, req)
			if rec.Code != 200 {
				w.WriteHeader(rec.Code)
				w.Write(rec.Body.Bytes())
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"gas_info": map[string]any{"gas_used": "700000"}})
			return true
		case p == "/rest/cosmos/tx/v1beta1/txs" && req.Method == http.MethodPost && txIsSettle(body):
			rec := httptest.NewRecorder()
			req.Body = io.NopCloser(bytes.NewReader(body))
			inner.ServeHTTP(rec, req)
			var doc map[string]map[string]any
			json.Unmarshal(rec.Body.Bytes(), &doc)
			doc["tx_response"]["code"] = 5
			doc["tx_response"]["raw_log"] = "insufficient fee"
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(doc)
			return true
		case strings.HasPrefix(p, "/rest/dendra/jobs/v1/job/"):
			rec := httptest.NewRecorder()
			inner.ServeHTTP(rec, req)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			w.Write([]byte(strings.ReplaceAll(rec.Body.String(), "+paid", "")))
			return true
		}
		return false
	})
	start := r.f.balance(r.d.addr)
	o := fastOptions("q")
	o.MaxCost = 1000 + 1_300_000
	out, err := r.ask(t, o)
	spent := start - r.f.balance(r.d.addr)
	settles := 0
	for _, tx := range r.f.broadcasts {
		for _, m := range tx.msgs {
			if _, ok := m.(*jobstypes.MsgSettleSemantic); ok {
				settles++
			}
		}
	}
	var sfee uint64
	if out != nil {
		sfee = out.SettleFee
	}
	t.Logf("err=%v settle txs taken=%d client-counted settle fee=%d spent=%d bound=%d", err, settles, sfee, spent, o.MaxCost)
	if spent > o.MaxCost {
		t.Fatalf("spent %d udndr, above --max-dndr %d", spent, o.MaxCost)
	}
}

// A run stopped after "open-signed" (the transaction never left): the next run is refused until the
// account sequence moves or the chain passes the timeout height, though nothing is in any mempool.
func TestRevStoppedBeforeBroadcastBlocksTheNextRun(t *testing.T) {
	r := newRig(t, 100, nil)
	line := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00") + " devdeadbeef open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400\n"
	os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(line), 0o600)
	_, err := r.ask(t, fastOptions("q"))
	t.Logf("err=%v broadcasts=%d", err, len(r.f.broadcasts))
	if err != nil && strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("blocked by a transaction that never left: %v", err)
	}
}
