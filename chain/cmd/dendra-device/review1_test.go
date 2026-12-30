package main

// Reviewer benches (money lens). Copied into the reviewer's worktree only.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// wrap puts a handler in front of the fake network; inner gets the original request.
func wrap(r *rig, h func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool) {
	inner := r.f.srv.Config.Handler
	r.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if h(w, req, body, inner) {
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(w, req)
	})
}

// A node whose simulation claims 3,000,000 gas: the client widens it to 4,800,000 and pays it,
// although the bound only reserved 1,300,000 gas for both transactions.
func TestRevHostileSimulationSpendsBeyondTheBound(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.minGas = "1udndr" })
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		if req.URL.Path != "/rest/cosmos/tx/v1beta1/simulate" {
			return false
		}
		rec := httptest.NewRecorder()
		req.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(rec, req)
		if rec.Code != 200 {
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"gas_info": map[string]any{"gas_used": "3000000"}})
		return true
	})
	start := r.f.balance(r.d.addr)
	o := fastOptions("q")
	o.MaxCost = 1000 + 1_300_000 // escrow 1000 + reserve at 1udndr/gas, exactly the bound
	out, err := r.ask(t, o)
	spent := start - r.f.balance(r.d.addr)
	t.Logf("err=%v settled=%v openFee=%d settleFee=%d spent=%d bound=%d", err, out != nil && out.Settled, func() uint64 {
		if out != nil {
			return out.OpenFee
		}
		return 0
	}(), func() uint64 {
		if out != nil {
			return out.SettleFee
		}
		return 0
	}(), spent, o.MaxCost)
	if spent > o.MaxCost {
		t.Fatalf("spent %d udndr, above --max-dndr %d", spent, o.MaxCost)
	}
}

// The open-job broadcast reaches the node (CheckTx passes, the tx is in the mempool) and the answer
// is lost; the job record only shows one block later. The client reads it at once, says the
// transaction "could not be sent", and the escrow is locked anyway; a second run escrows again.
func TestRevLostOpenReplyBeforeTheBlockDoublesTheEscrow(t *testing.T) {
	r := newRig(t, 100, nil)
	hidden := map[string]int{}
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		p := req.URL.Path
		if strings.HasPrefix(p, "/rest/dendra/jobs/v1/job/") {
			jid := strings.TrimPrefix(p, "/rest/dendra/jobs/v1/job/")
			if hidden[jid] == 0 {
				hidden[jid] = 1
				w.WriteHeader(404)
				w.Write([]byte(`{"message":"not found"}`))
				return true
			}
		}
		return false
	})
	r.f.dropReply = true
	start := r.f.balance(r.d.addr)
	_, err := r.ask(t, fastOptions("q"))
	afterFirst := r.f.balance(r.d.addr)
	t.Logf("first run err=%v spent=%d jobs=%d", err, start-afterFirst, len(r.f.jobs))
	if err == nil { // the client found its job and went on
		if len(r.f.jobs) != 1 {
			t.Fatalf("%d jobs hold an escrow for one question", len(r.f.jobs))
		}
		return
	}
	_, err2 := r.ask(t, fastOptions("q"))
	t.Logf("second run err=%v jobs on chain=%d total spent=%d", err2, len(r.f.jobs), start-r.f.balance(r.d.addr))
	if len(r.f.jobs) > 1 && strings.Contains(err.Error(), "could not be sent") {
		t.Fatalf("double escrow: first run said %q while job escrow was locked; jobs=%d", err.Error(), len(r.f.jobs))
	}
}

// A settlement that fails in its block is read as success when the node omits "code" (proto3 drops
// a zero, and the client reads an absent field as zero).
func TestRevAbsentCodeReadsAsSuccess(t *testing.T) {
	r := newRig(t, 100, nil)
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		if strings.HasPrefix(req.URL.Path, "/rest/cosmos/tx/v1beta1/txs/") && req.Method == http.MethodGet {
			h := strings.TrimPrefix(req.URL.Path, "/rest/cosmos/tx/v1beta1/txs/")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"tx_response": map[string]any{"txhash": h}})
			return true
		}
		return false
	})
	_ = r
	n := r.d.node
	res, err := n.included(context.Background(), strings.Repeat("A", 64), 1e9, 1e7)
	t.Logf("included with no code field: res=%+v err=%v", res, err)
	if err == nil && res.Code == 0 {
		t.Fatalf("an absent code was read as success (code 0)")
	}
}
