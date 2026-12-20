package main

// Every claim of a node about the fate of an opening (its job is there, its transaction failed in its
// block) is cross-checked with the account's sequence, read after it: a transaction that a block took
// has used its sequence. A node that lies on that one value only is not believed, at each place the
// client takes such a claim (resolveEarlier and awaitOpen).

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failsEveryTransaction makes the node answer any transaction read with a block result of code 5.
func failsEveryTransaction(r *rig) {
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		const prefix = "/rest/cosmos/tx/v1beta1/txs/"
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, prefix) {
			h := strings.ToUpper(strings.TrimPrefix(req.URL.Path, prefix))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"tx_response": map[string]any{"txhash": h, "code": 5, "raw_log": "out of gas"}})
			return true
		}
		return false
	})
}

// showsEveryJob makes the node show any job asked for as open under the client's account (under the lock).
func showsEveryJob(r *rig) {
	f := r.f
	f.onRequest = func() {
		p := f.restPaths[len(f.restPaths)-1]
		if id, ok := strings.CutPrefix(p, "/dendra/jobs/v1/job/"); ok && f.jobs[id] == nil {
			f.jobs[id] = &fakeJob{id: id, creator: r.d.addr, fee: 1000, model: "fake-model", state: "open"}
		}
	}
}

// resolveEarlier, failure claim: the node says A failed in its block, the account is still at A's
// sequence, and A lands just before the run signs: the entry stays pending and pinned, so one escrow.
func TestAskKeepsAnOpeningWhoseFailureOnlyTheNodeReports(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	held := openA(t, r)
	failsEveryTransaction(r)
	f.mu.Lock()
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 3 { // run 2: pre-check, resolveEarlier, then signAndSend
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	_, _ = r.ask(t, fastOptions("q"))
	f.mu.Lock()
	f.onAccountRead = nil
	bad := f.openViolations()
	f.mu.Unlock()
	if len(bad) > 0 || len(f.jobs) > 1 || strings.Contains(r.journalText(), " failed-in-block ") {
		t.Fatalf("violations %v, jobs %d\n%s", bad, len(f.jobs), r.journalText())
	}
}

// resolveEarlier, inclusion claim: the node shows A's job although the account is still at A's
// sequence: A is not read as opened, and the run is pinned.
func TestAskDoesNotReadAnOpeningAsOpenedOnAJobTheSequenceDoesNotShow(t *testing.T) {
	r := newRig(t, 100, nil)
	openA(t, r)
	pend, _, err := r.d.journal.pendingOpens()
	if err != nil || len(pend) != 1 {
		t.Fatalf("%v %v", pend, err)
	}
	r.f.mu.Lock()
	showsEveryJob(r)
	r.f.mu.Unlock()
	pin, err := r.d.resolveEarlier(t.Context())
	if err != nil || pin == nil || strings.Contains(r.journalText(), pend[0].jid+" opened ") {
		t.Fatalf("pin %v err %v\n%s", pin, err, r.journalText())
	}
}

// resolveEarlier, the sequence taken by an opening the journal calls opened: the account does not
// show the sequence used, so the other entry of that sequence is not abandoned.
func TestAskDoesNotAbandonAnOpeningOnASequenceTheAccountDoesNotShowUsed(t *testing.T) {
	r := newRig(t, 100, nil)
	ts := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00")
	x := ts + " devx open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400 limit=50\n" + ts + " devx opened fee_udndr=1000\n"
	y := ts + " devy open-signed tx=" + strings.Repeat("CD", 32) + " seq=0 fee_udndr=400 limit=50\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(x+y), 0o600); err != nil {
		t.Fatal(err)
	}
	pin, err := r.d.resolveEarlier(t.Context())
	if err != nil || pin == nil || strings.Contains(r.journalText(), "devy open-abandoned ") {
		t.Fatalf("pin %v err %v\n%s", pin, err, r.journalText())
	}
}

// awaitOpen, inclusion claim: the node shows the job at once while the transaction waits in the
// mempool and the account has not moved: the opening is not read as opened, its fate stays unknown.
func TestAskDoesNotReadItsOpeningAsOpenedOnAJobTheSequenceDoesNotShow(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.holdBlocks = true })
	r.f.mu.Lock()
	showsEveryJob(r)
	r.f.mu.Unlock()
	_, err := r.ask(t, fastOptions("q"))
	j := r.journalText()
	if err == nil || strings.Contains(j, " opened ") || !strings.Contains(j, " open-unknown ") {
		t.Fatalf("err %v\n%s", err, j)
	}
}

// awaitOpen, failure claim: the node says the opening failed in its block while it waits in the
// mempool and the account has not moved: not recorded as failed.
func TestAskDoesNotReadItsOpeningAsFailedOnACodeTheSequenceDoesNotShow(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.holdBlocks = true })
	failsEveryTransaction(r)
	_, err := r.ask(t, fastOptions("q"))
	j := r.journalText()
	if err == nil || strings.Contains(j, " failed-in-block ") || !strings.Contains(j, " open-unknown ") {
		t.Fatalf("err %v\n%s", err, j)
	}
}

// awaitOpen, failure claim with a landing between the claim and the account read: the job is read
// again after the account, and the opening that did land is read as opened, not as failed.
func TestAskReadsItsOpeningAsOpenedWhenItLandsBehindAFalseFailure(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.holdBlocks = true })
	failsEveryTransaction(r)
	f := r.f
	f.mu.Lock()
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 3 { // pre-check, signAndSend, then awaitOpen's cross-check
			f.mine()
		}
	}
	f.mu.Unlock()
	_, _ = r.ask(t, fastOptions("q"))
	f.mu.Lock()
	f.onAccountRead = nil
	f.mu.Unlock()
	j := r.journalText()
	if strings.Contains(j, " failed-in-block ") || !strings.Contains(j, " opened ") {
		t.Fatalf("%s", j)
	}
}
