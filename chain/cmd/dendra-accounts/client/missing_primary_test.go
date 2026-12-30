package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

const (
	restartJobID   = "wc81cd7d6c9afbe225a84a3fb4de4db3e"
	restartMiner   = "dm1sg8yrk5xkhanwqtuxv95cj"
	restartPrimary = "dm1fixtureprimary"
	restartModel   = "text-32gb"
	missingCommit  = "the dry run of settle-semantic gave no gas estimate, nothing was sent: failed to execute message; message index: 0: primary commit missing -> optimistic settlement impossible: invalid request"
)

type primaryRestart struct {
	name         string
	release      bool
	w, driver    *workload
	path, dir    string
	logs         strings.Builder
	nextQuestion chan time.Time

	head, until                      int64
	openingCost, finalCost           int64
	indexedBefore, retries, jobReads int
	chainState, diagnostic           string

	latePrimary, fast, gap, gapCommitRead bool
	failed, feeDisappears                 bool
	recoverBroadcast, recoverIntent       bool
	shouldSettle                          bool

	base       http.RoundTripper
	key, proof []byte
	job        *workloadobs.Job
}

func TestMissingPrimaryOnRestart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release bool
	}{
		{"late_primary_hashless", false},
		{"late_primary_legacy_limit", false},
		{"late_primary_lost", false},
		{"late_primary_out_of_gas", false},
		{"late_primary_fee_disappears", false},
		{"late_primary_recovered_intent", false},
		{"late_primary_fast", false},
		{"late_primary_gap", false},
		{"late_primary_slow_reads", false},
		{"late_primary_checkpoint_miner", false},
		{"late_primary_opening_refused", false},
		{"late_primary_opening_unspecified", false},
		{"late_primary_generation", false},
		{"late_primary_journal_miner", false},
		{"interrupted", false},
		{"opening_unknown", false},
		{"draw_before_open", false},
		{"waiting_without_closure", false},
		{"paid_by_other_signer", true},
		{"detached_then_paid", true},
		{"detached_then_indexed", true},
		{"detached_then_refunded", true},
		{"late_primary", false},
		{"late_primary_unreadable", false},
		{"late_primary_above_cap", false},
		{"second_seat_only", false},
		{"end_of_store", false},
		{"primary_present", false},
		{"store_unavailable", false},
		{"wrong_store_height", false},
		{"malformed_page", false},
		{"draw_unavailable", false},
		{"empty_primary", false},
		{"wrong_draw_height", false},
		{"unconfirmed_opening", false},
		{"late_draw", false},
		{"different_refusal", false},
		{"different_transaction", false},
		{"head_behind_commit", false},
		{"at_debit_deadline", false},
		{"inside_grace_period", false},
		{"unidentified_broadcast", false},
		{"late_primary_during_declaration", false},
		{"late_primary_stale_head", false},
		{"late_primary_interrupted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &primaryRestart{name: tc.name, release: tc.release}
			f.setup(t)
			f.check(t)
		})
	}
}

func primaryJob(w *workload) *workloadobs.Job {
	return &workloadobs.Job{JobID: restartJobID, Model: restartModel, Fee: 100, MinerID: restartMiner,
		Time: w.now(), GatewayReceipt: true, HTTPStatus: 200, Error: missingCommit,
		Answer: new("[3,1,2]"), Match: new(true), OpeningRefused: new(false),
		OpenUntil: 18350, DebitUntil: 18565, Hashes: []string{fmt.Sprintf("%064X", 1)},
		Stages: map[string]workloadobs.Stage{"open": {Height: 18350}, "draw": {Height: 18351}, "draw_observed": {Time: new(w.now())}, "commit": {Height: 18691}},
	}
}

func (f *primaryRestart) setup(t *testing.T) {
	t.Helper()
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	f.w, f.dir = w, dir
	f.path = filepath.Join(dir, "state.json")
	var err error
	f.key, err = json.Marshal(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	f.latePrimary = strings.HasPrefix(f.name, "late_primary")
	f.head = int64(19000)

	f.job = primaryJob(w)
	f.configureJob()
	f.configureRecovery()
	f.saveCheckpoint(t)
	w.logf = func(format string, a ...any) { fmt.Fprintf(&f.logs, format, a...) }
	f.chainState = "open"
	if f.name == "paid_by_other_signer" {
		f.chainState = "open+paid+optimistic"
	}
	f.driver = restartDriver(w)
	if f.gap {
		f.driver.commitHead = f.head - 5
	}
	f.base = w.http.Transport

	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { return f.respond(t, r) })
}

func (f *primaryRestart) configureJob() {
	w, j := f.w, f.job
	if f.latePrimary {
		j.Retries = new(0)
		j.Fee = 2000
		w.cfg.gas = 7
		w.cfg.dayBudget = 2014
		if f.name == "late_primary_above_cap" {
			w.cfg.dayBudget--
		}
	}
	switch f.name {
	case "interrupted", "late_primary_interrupted":
		j.Interrupted = true
	case "opening_unknown":
		j.OpeningUnknown = true
	case "draw_before_open":
		j.Stages["draw"] = workloadobs.Stage{Height: 18349}
	case "waiting_without_closure":
		j.GatewayReceipt = false
	case "late_primary_stale_head":
		j.Stages["commit"] = workloadobs.Stage{Height: f.head + 1}
	case "different_refusal":
		j.Error = strings.ReplaceAll(missingCommit, "primary commit missing", "invalid signature")
	case "different_transaction":
		j.Error = strings.ReplaceAll(missingCommit, "settle-semantic", "open-job")
	case "head_behind_commit":
		f.head = j.Stages["commit"].Height - 1
	case "at_debit_deadline":
		j.DebitUntil = f.head
	case "late_draw":
		w.cfg.unservedBlocks = f.head - 18350
	case "inside_grace_period":
		w.cfg.unservedBlocks = 1000
	case "unidentified_broadcast":
		j.UnknownBroadcast = true
	case "late_primary_checkpoint_miner":
		j.MinerID = "dm1other"
		f.diagnostic = "checkpoint miner"
	case "late_primary_opening_unspecified":
		j.OpeningRefused = nil
		f.diagnostic = "opening refusal"
	case "late_primary_opening_refused":
		j.OpeningRefused = new(true)
		f.diagnostic = "opening refusal"
	case "late_primary_generation":
		j.GatewayReceipt = false
		f.diagnostic = "journal generation"
	case "late_primary_journal_miner":
		f.diagnostic = "journal miner"
	}
}

func (f *primaryRestart) configureRecovery() {
	w, j := f.w, f.job
	f.feeDisappears = f.name == "late_primary_fee_disappears"
	f.failed = f.name == "late_primary_out_of_gas" || f.feeDisappears
	f.recoverBroadcast = f.failed || f.name == "late_primary_lost" || f.name == "late_primary_hashless" || f.name == "late_primary_legacy_limit"
	f.recoverIntent = f.name == "late_primary_recovered_intent" || f.recoverBroadcast
	f.openingCost = int64(2007)
	f.indexedBefore = 1
	if f.failed {
		f.openingCost += 7
		w.cfg.dayBudget += 7
		f.indexedBefore++
	}
	f.finalCost = f.openingCost + 7
	var reopenings []workloadobs.SettlementReopening
	f.gap = f.name == "late_primary_gap"
	f.fast = f.name == "late_primary_fast" || f.gap
	f.shouldSettle = f.name == "late_primary" || f.fast || f.recoverIntent || f.name == "late_primary_slow_reads"
	f.nextQuestion = make(chan time.Time, 1)
	f.until = int64(19000) + workloadbudget.LateSettlementBlocks
	if f.name == "late_primary_slow_reads" {
		f.until += 6
	}
	if f.recoverIntent {
		j.Interrupted = true
		j.DebitUntil = 18998
		j.Retries = nil
		j.Error = "private gateway interrupted during dispatch"
	}
	if f.recoverBroadcast {
		j.Interrupted = false
		j.Retries = new(1)
		hash := fmt.Sprintf("%064X", 3)
		if f.name == "late_primary_hashless" {
			j.UnknownBroadcast = true
			hash = ""
		} else {
			j.Hashes = append(j.Hashes, hash)
		}
		j.Error = "unconfirmed settlement broadcast: timeout"
		if f.name == "late_primary_legacy_limit" {
			j.Error = "private settlement reopening limit reached"
			j.Reopenings = []workloadobs.SettlementReopening{
				{Hash: fmt.Sprintf("%064X", 4), Until: 18990, Head: 18991},
				{Hash: fmt.Sprintf("%064X", 5), Until: 18994, Head: 18995},
			}
		}
		event := workloadobs.SettlementReopening{Hash: hash, Until: j.DebitUntil, Head: f.head}
		if f.failed {
			j.Error = "included settlement failed: out of gas"
			event.Code = new(uint32(11))
		}
		reopenings = append(reopenings, event)
	}
	f.proof, _ = json.Marshal(reopenings)
}

func (f *primaryRestart) saveCheckpoint(t *testing.T) {
	t.Helper()
	w, j := f.w, f.job
	// Persist the production layout before starting the driver, including the retired slot.
	s := state{Version: 5, Address: testAddress, Day: "2026-12-01", Questions: 1, Gross: 107, DayGross: 107, Spent: 107, DaySpent: 107,
		Use:   map[string]usage{restartModel: {Turns: 1, Reserved: 128}},
		Slots: map[int]jobSlot{3: {Pending: restartJobID, Active: j, Reservation: 128, Journal: "0123456789abcdef0123456789abcdef"}},
	}
	if strings.HasPrefix(f.name, "detached_then_") {
		// Replay a detached checkpoint from the previous release.
		j.Escrow = new(int64(100))
		j.Debits = []workloadobs.Debit{{Amount: 107}}
		j.Stages["unserved_observed"] = workloadobs.Stage{Height: f.head}
		s.Detached = map[string]*workloadobs.Job{restartJobID: j}
		delete(s.Slots, 3)
		s.Use[restartModel] = usage{Turns: 1, Reserved: 107}
	}
	if f.latePrimary {
		s.Gross, s.DayGross, s.Spent, s.DaySpent = 2007, 2007, 2007, 2007
		slot := s.Slots[3]
		if f.name == "late_primary_legacy_limit" {
			slot.SettlementHold = j.Error
		}
		slot.Reservation = 2024 // The old signer reserved six per transaction.
		if f.name == "late_primary_during_declaration" {
			slot.Declaration = new((workloadbudget.DeclarationAttempt{}).Start(f.head - workloadbudget.DeclarationWindow))
			slot.DeclarationGas = w.cfg.gas
			w.cfg.dayBudget += slot.DeclarationGas
		}
		if f.recoverIntent {
			slot.SettlementGas = 7
			slot.Reservation = 2014
		}
		s.Slots[3] = slot
		s.Use[restartModel] = usage{Turns: 1, Reserved: slot.Reservation}
	}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
}

func (f *primaryRestart) respond(t *testing.T, r *http.Request) (*http.Response, error) {
	j := f.job
	out := httptest.NewRecorder()
	at := r.Header.Get("x-cosmos-block-height")
	out.Header().Set("x-cosmos-block-height", at)
	switch {
	case strings.HasSuffix(r.URL.Path, "/reconcile") && r.Header.Get("X-Dendra-Settlement-Until") != "":
		t.Error("late settlement sent to reconciliation")
		out.WriteHeader(http.StatusBadRequest)
	case strings.HasSuffix(r.URL.Path, "/reconcile") && f.name == "waiting_without_closure":
		out.WriteHeader(202)
		fmt.Fprint(out, `{"status":"waiting for primary answer"}`)
	case strings.HasSuffix(r.URL.Path, "/reconcile") && f.recoverIntent:
		fmt.Fprintf(out, `{"model":%q,"choices":[{"message":{"content":"[3,1,2]"}}],"dendra":{"job_id":%q},"workload":{"settlement_reopenings":%s,"job_id":%q,"miner_id":%q,"open_until_height":18350,"debit_until_height":18565,"debit_hashes":["%064X"],"settlement_retries":0,"message":%q}}`, restartModel, restartJobID, f.proof, restartJobID, restartMiner, 1, workloadbudget.DeferredSettlement+"signed window expired without an indexed settlement")
	case strings.HasSuffix(r.URL.Path, "/reconcile") && f.name == "late_primary_generation":
		out.WriteHeader(412)
	case strings.HasSuffix(r.URL.Path, "/settle") && f.name == "late_primary_journal_miner":
		out.WriteHeader(422)
		fmt.Fprint(out, `{"error":"journal miner differs from the first committee seat"}`)
	case strings.HasSuffix(r.URL.Path, "/settle"):

		if err := f.settle(t, r, out); err != nil {
			return nil, err
		}
	case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
		fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, f.head)
	case strings.Contains(r.URL.Path, "/account_info/"):
		fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, f.indexedBefore+f.retries, f.key)
	case strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):

		f.writeDebits(t, r, out)
	case f.fast && strings.HasSuffix(r.URL.Path, "/txs") && strings.Contains(r.URL.Query().Get("query"), "message.action='/dendra.jobs.v1.MsgCreateCommit'"):
		if f.gap {
			t.Fatal("commit poll searched across a gap")
		}
		if !strings.HasSuffix(r.URL.Query().Get("query"), "tx.height = 19000") {
			fmt.Fprint(out, `{"total":"0","tx_responses":[]}`)
			break
		}
		fmt.Fprintf(out, `{"total":"1","tx_responses":[{"code":0,"height":"19000","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateCommit","job_id":%q}]}}}]}`, restartJobID+"__"+restartMiner)
	case strings.HasSuffix(r.URL.Path, "/job/"+restartJobID):
		if f.name == "unconfirmed_opening" {
			out.WriteHeader(503)
			break
		}
		f.jobReads++
		fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"%d","state":%q}}`, restartJobID, testAddress, j.Fee, f.chainState)
	case strings.HasSuffix(r.URL.Path, "/assigned_committee/"+restartJobID):
		if at != fmt.Sprint(f.head) || f.name == "draw_unavailable" {
			out.WriteHeader(503)
			break
		}
		if f.name == "wrong_draw_height" {
			out.Header().Set("x-cosmos-block-height", "18351")
		}
		if f.latePrimary {
			fmt.Fprintf(out, `{"members":[%q,"dm1sqgee0sd6782e8cpjkf9k3","dm1jaf5atrt3jajzgvjluz67j"]}`, restartMiner)
			break
		}
		first := restartPrimary
		if f.name == "empty_primary" {
			first = ""
		}
		fmt.Fprintf(out, `{"members":[%q,%q]}`, first, restartMiner)
	case strings.HasSuffix(r.URL.Path, "/commit"):

		f.writeCommit(t, r, out, at)
	default:
		return f.base.RoundTrip(r)
	}
	return out.Result(), nil
}

func (f *primaryRestart) settle(t *testing.T, r *http.Request, out http.ResponseWriter) error {
	t.Helper()
	if !f.shouldSettle {
		t.Error("attempted settlement before its prerequisites were met")
		out.WriteHeader(http.StatusServiceUnavailable)
		return nil
	}
	if !f.driver.mu.TryLock() {
		t.Error("settlement transport holds the shared worker checkpoint lock")
	} else {
		if f.name == "late_primary" {
			other, err := loadWorker(f.path, 4)
			if err != nil {
				t.Fatal(err)
			}
			other.Use["other-worker"] = usage{Turns: 1, Reserved: 1}
			if err := saveState(f.path, other); err != nil {
				t.Fatal(err)
			}
		}
		f.driver.mu.Unlock()
	}
	if r.Header.Get("X-Dendra-Gas") != "7" || r.Header.Get("X-Dendra-Settlement-Until") != fmt.Sprint(f.until) {
		t.Error("missing bounded gas authorization")
		return fmt.Errorf("missing bounded gas authorization")
	}
	held, err := loadWorker(f.path, 3)
	if err != nil || held.Reservation != f.finalCost || held.Use[restartModel].Reserved != f.finalCost || held.Spent != f.openingCost || held.Active.GatewayReceipt {
		t.Errorf("new settlement gas was not checkpointed before signing: %+v", held)
		return fmt.Errorf("new settlement gas was not checkpointed before signing")
	}
	if held.Active.DebitUntil != f.until {
		t.Error("lost the authorized height before dispatch")
		return fmt.Errorf("lost the authorized height before dispatch")
	}
	f.retries++
	if f.fast {
		f.nextQuestion <- f.w.now()
	}
	fmt.Fprintf(out, `{"model":%q,"choices":[{"message":{"content":"[3,1,2]"}}],"dendra":{"job_id":%q},"workload":{"settlement_reopenings":%s,"job_id":%q,"open_until_height":18350,"debit_until_height":%d,"debit_hashes":["%064X","%064X"],"settlement_retries":1}}`, restartModel, restartJobID, f.proof, restartJobID, f.until, 1, 2)
	f.head = f.until - 1

	return nil
}

func (f *primaryRestart) writeDebits(t *testing.T, r *http.Request, out http.ResponseWriter) {
	t.Helper()
	j := f.job
	if f.gap && !f.gapCommitRead {
		t.Fatal("gap started reconciliation before checking the job's pinned commit")
	}
	row := fmt.Sprintf(`{"txhash":"%064X","height":"18350","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"%dudndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"0"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"%d"}]}}}`, 1, testAddress, j.Fee+7, f.key, testAddress, restartJobID, j.Fee)
	settlementRow := func(hash, code, sequence int, height int64) string {
		return fmt.Sprintf(`,{"txhash":"%064X","height":"%d","timestamp":"2026-12-01T11:59:00Z","code":%d,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"7udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgSettleSemantic","creator":%q,"job_id":%q}]}}}`, hash, height, code, testAddress, f.key, sequence, testAddress, restartJobID)
	}
	if f.failed {
		failure := settlementRow(3, 11, 1, 18997)
		if f.feeDisappears && f.retries > 0 {
			failure = strings.ReplaceAll(failure, restartJobID, "different-job")
		}
		row += failure
	}
	if f.retries == 1 {
		row += settlementRow(2, 0, f.indexedBefore, f.until-1)
	}
	fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"%d","tx_responses":[%s]}`, f.indexedBefore+f.retries, row)))
}

func (f *primaryRestart) writeCommit(t *testing.T, r *http.Request, out http.ResponseWriter, at string) {
	t.Helper()
	pageKey, err := base64.StdEncoding.DecodeString(r.URL.Query().Get("pagination.key"))
	if f.latePrimary && at == fmt.Sprint(f.head) && string(pageKey) == restartJobID+"__"+restartMiner {
		f.gapCommitRead = true
		if f.name == "late_primary_slow_reads" {
			f.head = f.until - workloadbudget.LateSettlementBlocks
		}
		if f.name == "late_primary_unreadable" {
			out.Header().Set("x-cosmos-block-height", "18351")
		}
		fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, string(pageKey))
		return
	}
	if err != nil || at != fmt.Sprint(f.head) || string(pageKey) != restartJobID+"__"+restartPrimary || r.URL.Query().Get("pagination.limit") != "1" {
		t.Fatalf("unexpected commit lookup %q at %s: %s", pageKey, at, r.URL)
	}
	switch f.name {
	case "store_unavailable":
		out.WriteHeader(503)
	case "wrong_store_height":
		out.Header().Set("x-cosmos-block-height", "18351")
		fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
	case "malformed_page":
		fmt.Fprint(out, `{"pagination":{}}`)
	case "primary_present":
		fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, restartJobID+"__"+restartPrimary)
	case "end_of_store":
		fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
	default:
		fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, restartJobID+"__"+restartMiner)
	}
}

func (f *primaryRestart) check(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	w := f.w
	if f.fast {
		ticks := make(chan time.Time, 1)
		ticks <- w.now()
		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := f.driver.waitWorker(waitCtx, 3, f.nextQuestion, ticks); err != nil {
			t.Fatalf("commit did not wake the worker before its next question: %v", err)
		}
		if len(f.nextQuestion) != 0 {
			t.Fatal("recovery skipped the wait for the next question")
		}
	} else if sent, err := f.driver.stepLocked(ctx, 3); sent || err != nil {
		t.Fatalf("retired worker sent=%v: %v", sent, err)
	}
	s, err := loadWorker(f.path, 3)
	if err != nil {
		t.Fatal(err)
	}
	if f.diagnostic != "" {
		raw, err := os.ReadFile(filepath.Join(f.dir, "status.json"))
		if err != nil || !strings.Contains(string(raw), f.diagnostic) || !strings.Contains(f.logs.String(), f.diagnostic) || s.Pending != restartJobID {
			t.Fatalf("missing settlement diagnostic %q in status or log: %s %s", f.diagnostic, raw, f.logs.String())
		}
		return
	}

	if f.recoverIntent {
		s = f.checkRecoveredIntent(t, ctx, s)
		if f.feeDisappears {
			return
		}
	}
	if f.latePrimary && !f.shouldSettle {
		if s.Pending != restartJobID || s.Reservation != 2024 || len(s.Detached) != 0 || s.Spent != 2007 || f.retries != 0 {
			t.Fatal("unproven late settlement released its worker")
		}
		return
	}
	if f.shouldSettle {
		f.checkSettlement(t, ctx, s)
		return
	}
	if f.name == "paid_by_other_signer" {
		if s.Pending != "" || len(s.Detached) != 0 || s.Spent != 107 || s.Use[restartModel].Reserved != 107 {
			t.Fatalf("externally settled worker still open: %+v", s)
		}
		return
	}
	if !f.release {
		if s.Pending != restartJobID || s.Reservation != 128 || len(s.Detached) != 0 {
			t.Fatalf("released worker with incomplete proof: pending=%q reserved=%d", s.Pending, s.Reservation)
		}
		return
	}

	f.checkDetached(t, ctx, s)
}

func (f *primaryRestart) checkRecoveredIntent(t *testing.T, ctx context.Context, s state) state {
	t.Helper()
	if f.recoverBroadcast {
		raw, err := os.ReadFile(filepath.Join(f.dir, "status.json"))
		var status runStatus
		if err != nil || json.Unmarshal(raw, &status) != nil || len(status.SettlementReopenings[restartJobID]) != 1 || status.SettlementReopenings[restartJobID][0].Head != f.head || !strings.Contains(f.logs.String(), "settlement reopened") {
			t.Fatalf("missing reopening in status or log: %s %s", raw, f.logs.String())
		}
	}
	if s.Active == nil || s.Active.Interrupted || s.Active.UnknownBroadcast || s.SettlementHold != "" || f.retries != 0 {
		t.Fatal("checkpoint did not reconcile the expired intent before retry")
	}
	again := restartDriver(f.w)
	_, err := again.stepLocked(ctx, 3)
	if f.feeDisappears {
		if err == nil || !strings.Contains(err.Error(), "historical workload page changed") {
			t.Fatal("accepted a receipt that changed after the settlement", err)
		}
		// The complete read that follows finds no settlement gas for this job.
		_, err = again.stepLocked(ctx, 3)
		if err == nil || !strings.Contains(err.Error(), "signer history does not confirm") {
			t.Fatal("released a payment with missing settlement gas", err)
		}
		held, readErr := loadWorker(f.path, 3)
		if readErr != nil || held.Pending != restartJobID || held.Reservation != f.finalCost {
			t.Fatal("lost the reservation after signer sequence changed", held, readErr)
		}
		return s
	}
	if err != nil {
		t.Fatal(err)
	}
	s, err = loadWorker(f.path, 3)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func (f *primaryRestart) checkSettlement(t *testing.T, ctx context.Context, s state) {
	t.Helper()
	var err error
	if f.name == "late_primary" && s.Use["other-worker"] != (usage{Turns: 1, Reserved: 1}) {
		t.Fatal("settlement overwrote the other worker's checkpoint")
	}
	if s.Pending != "" {
		t.Fatal("worker still held after indexed first-turn settlement")
	}
	if f.retries != 1 {
		t.Fatalf("first turn sent %d settlements", f.retries)
	}
	for range 2 {
		if _, err := restartDriver(f.w).stepLocked(ctx, 3); err != nil {
			t.Fatal(err)
		}
		s, err = loadWorker(f.path, 3)
		if err != nil || f.retries != 1 || s.Pending != "" || s.Spent != f.finalCost || s.DaySpent != f.finalCost || s.Use[restartModel] != (usage{Turns: 1, Reserved: f.finalCost}) {
			t.Fatalf("settled checkpoint: %+v %v", s, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.dir, "fixture-observation.json"))
	var observed workloadobs.Job
	if err != nil || json.Unmarshal(raw, &observed) != nil || observed.Cost == nil || *observed.Cost != f.finalCost || observed.Stages["settle"].Height != f.until-1 {
		t.Fatalf("missing final settlement cost: %s", raw)
	}
}

func (f *primaryRestart) checkDetached(t *testing.T, ctx context.Context, s state) {
	t.Helper()
	var err error
	if s.Pending != "" || s.Reservation != 0 || s.Detached[restartJobID] == nil || s.Detached[restartJobID].Stages["unserved_observed"].Height != f.head {
		t.Fatalf("worker 3 still holds the opening or lost the refund record: pending=%q reserved=%d", s.Pending, s.Reservation)
	}
	if s.Spent != 107 || s.DaySpent != 107 || s.Use[restartModel] != (usage{Turns: 1, Reserved: 107}) || s.Questions != 1 {
		t.Fatalf("detachment changed indexed spend or quota: %+v", s)
	}
	detached := s.Detached[restartJobID]
	if detached.Cost != nil || len(detached.Debits) != 1 || detached.Debits[0].Amount != 107 || detached.Escrow == nil || *detached.Escrow != 100 {
		t.Fatalf("lost the indexed debit or finalized cost before refund: %+v", detached)
	}
	if f.name == "detached_then_indexed" {
		// The indexed settlement row lands at until-1; the head must have reached it.
		f.head, f.retries = f.until-1, 1
		for range 2 {
			if _, err := restartDriver(f.w).stepLocked(ctx, 3); err != nil {
				t.Fatal(err)
			}
			s, err = loadWorker(f.path, 3)
			if err != nil || len(s.Detached) != 0 || s.Spent != 114 || s.Use[restartModel].Reserved != 114 {
				t.Fatal("incorrect detached settlement charge", s)
			}
		}
		raw, err := os.ReadFile(filepath.Join(f.dir, "fixture-observation.json"))
		var job workloadobs.Job
		if err != nil || json.Unmarshal(raw, &job) != nil || job.Cost == nil || *job.Cost != 114 || len(job.Debits) != 2 || job.Stages["settle"].Height != f.until-1 {
			t.Fatal("detached observation lost the indexed gas receipt")
		}
		return
	}
	if f.name == "detached_then_paid" {
		f.chainState = "open+paid+optimistic"
		readsBeforePayment := f.jobReads
		for range 2 {
			if _, err := restartDriver(f.w).stepLocked(ctx, 3); err != nil {
				t.Fatal(err)
			}
			s, err = loadWorker(f.path, 3)
			if err != nil || len(s.Detached) != 0 || s.Spent != 107 || s.Use[restartModel].Reserved != 107 {
				t.Fatalf("paid detached job retained or credited: %+v", s)
			}
		}
		if f.jobReads != readsBeforePayment+1 {
			t.Fatal("paid opening still polled for refunds")
		}
		return
	}
	f.head, f.chainState = 118350, "open+expired+refunded"
	for range 2 {
		if _, err := restartDriver(f.w).stepLocked(ctx, 3); err != nil {
			t.Fatal(err)
		}
		s, err = loadWorker(f.path, 3)
		if err != nil || s.Spent != 7 || s.DaySpent != 7 || s.Use[restartModel] != (usage{Turns: 1, Reserved: 7}) || len(s.Detached) != 0 {
			t.Fatalf("refund or opening gas counted incorrectly: %+v %v", s, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.dir, "fixture-observation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var observed workloadobs.Job
	if err := json.Unmarshal(raw, &observed); err != nil || observed.JobID != restartJobID || observed.Cost == nil || *observed.Cost != 7 || observed.Stages["refund_observed"].Height != f.head {
		t.Fatalf("incorrect final observation: %+v %v", observed, err)
	}
}

// Each gate that keeps a late settlement unsent names the value it read, the
// value it requires and the next step, once per gate, without touching the
// checkpoint. A job the late path cannot settle stays silent.
func TestRetryPrimaryNamesEveryGate(t *testing.T) {
	until := int64(19000) + workloadbudget.LateSettlementBlocks
	refusal := fmt.Sprintf("settlement: late settlement authorization has expired or exceeds the signing window: until %d, indexed head %d", until, until)
	for _, tc := range []struct {
		name string
		want []string // nil: not a late settlement candidate, so no line
	}{
		{"at_debit_deadline", []string{"head 19000 <= debit_until 19000", "retry after block 19000"}},
		{"head_behind_commit", []string{"head 18690", "commit stage height 18691"}},
		{"different_refusal", nil},
		{"opening_after_window", []string{"height 18350", "<= 18349"}},
		{"draw_unavailable", []string{"work committee", "head 19000"}},
		{"late_primary_unreadable", []string{restartJobID + "__" + restartMiner, "head 19000"}},
		{"late_primary_above_cap", []string{"the day's budget cannot cover the escrow and gas", "gas 7"}},
		{"debits_moved", []string{"debits moved during the turn", "total 2007 -> "}},
		{"failed_broadcast", []string{workloadbudget.FailedSettlement + "out of gas", "reconcile after block 19000"}},
		{"waiting_answer", []string{"HTTP 202", "reconcile reads the relay"}},
		{"settle_503", []string{"gateway HTTP 503", refusal, fmt.Sprintf("retry after block %d", until)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, head := retryWorkload(t, tc.name)
			var logs strings.Builder
			w.logf = func(f string, a ...any) { fmt.Fprintf(&logs, f+"\n", a...) }

			settles := installRetryNetwork(t, w, head, tc.name, refusal)
			checkRetryWaits(t, w, &logs, settles, tc.name, tc.want, until)
		})
	}
}

func retryWorkload(t *testing.T, name string) (*workload, int64) {
	t.Helper()
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	head := int64(19000)

	j := primaryJob(w)
	j.Fee, j.Retries = 2000, new(0)
	w.cfg.gas, w.cfg.dayBudget = 7, 2014
	switch name {
	case "at_debit_deadline":
		j.DebitUntil = head
	case "head_behind_commit":
		head = j.Stages["commit"].Height - 1
	case "different_refusal":
		j.Error, j.Retries = strings.ReplaceAll(missingCommit, "primary commit missing", "invalid signature"), nil
	case "opening_after_window":
		j.OpenUntil = 18349
	case "late_primary_above_cap":
		w.cfg.dayBudget--
	case "debits_moved":
		w.cfg.dayBudget += 100
	case "failed_broadcast":
		j.Error, j.Retries, j.DebitUntil = workloadbudget.FailedSettlement+"out of gas", new(1), head
	case "waiting_answer":
		j.HTTPStatus, j.Answer, j.GatewayReceipt, j.Error, j.Retries = 202, nil, false, "HTTP 202: waiting for primary answer", nil
	}
	s := state{Version: 5, Address: testAddress, Day: "2026-12-01", Questions: 1, Gross: 2007, DayGross: 2007, Spent: 2007, DaySpent: 2007,
		Use:   map[string]usage{restartModel: {Turns: 1, Reserved: 2024}},
		Slots: map[int]jobSlot{3: {Pending: restartJobID, Active: j, Reservation: 2024, Journal: "0123456789abcdef0123456789abcdef"}},
	}
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}

	return w, head
}

func installRetryNetwork(t *testing.T, w *workload, head int64, name, refusal string) *int {
	t.Helper()
	key, err := json.Marshal(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	foreign, settles := 0, 0
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		at := r.Header.Get("x-cosmos-block-height")
		out.Header().Set("x-cosmos-block-height", at)
		switch {
		case strings.HasSuffix(r.URL.Path, "/reconcile") && name == "waiting_answer":
			out.WriteHeader(202)
			fmt.Fprint(out, `{"status":"waiting for primary answer"}`)
		case strings.HasSuffix(r.URL.Path, "/reconcile"):
			fmt.Fprintf(out, `{"model":%q,"choices":[{"message":{"content":"[3,1,2]"}}],"dendra":{"job_id":%q},"workload":{"job_id":%q,"miner_id":%q,"open_until_height":18350,"debit_until_height":18565,"debit_hashes":["%064X"],"settlement_retries":0,"message":%q}}`, restartModel, restartJobID, restartJobID, restartMiner, 1, missingCommit)
		case strings.HasSuffix(r.URL.Path, "/settle"):
			settles++
			if name != "settle_503" {
				t.Errorf("settlement sent past the %s gate", name)
			}
			out.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(out).Encode(map[string]string{"error": "workload receipt unavailable", "reason": refusal})
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, head)
		case strings.Contains(r.URL.Path, "/account_info/"):
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, 1+foreign, key)
		case strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
			rows := fmt.Sprintf(`{"txhash":"%064X","height":"18350","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"%dudndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"0"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"%d"}]}}}`, 1, testAddress, 2000+7, key, testAddress, restartJobID, 2000)
			// Another job of the same signer spends between this turn's two debit reads,
			// each time in a block of its own: a block does not gain a receipt.
			for i := range foreign {
				rows += fmt.Sprintf(`,{"txhash":"%064X","height":"%d","timestamp":"2026-12-01T11:59:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"1udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgSettleSemantic","creator":%q,"job_id":"w00000000000000000000000000000000"}]}}}`, 100+i, 18990+i, testAddress, key, i+1, testAddress)
			}
			fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"%d","tx_responses":[%s]}`, 1+foreign, rows)))
		case strings.HasSuffix(r.URL.Path, "/job/"+restartJobID):
			fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"%d","state":"open"}}`, restartJobID, testAddress, 2000)
		case strings.HasSuffix(r.URL.Path, "/assigned_committee/"+restartJobID):
			if at != fmt.Sprint(head) || name == "draw_unavailable" {
				out.WriteHeader(503)
				break
			}
			fmt.Fprintf(out, `{"members":[%q,"dm1sqgee0sd6782e8cpjkf9k3","dm1jaf5atrt3jajzgvjluz67j"]}`, restartMiner)
		case strings.HasSuffix(r.URL.Path, "/commit"):
			pageKey, _ := base64.StdEncoding.DecodeString(r.URL.Query().Get("pagination.key"))
			if name == "debits_moved" {
				foreign++
			}
			if name == "late_primary_unreadable" {
				out.Header().Set("x-cosmos-block-height", "18351")
			}
			fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, string(pageKey))
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})

	return &settles
}

func checkRetryWaits(t *testing.T, w *workload, logs *strings.Builder, settles *int, name string, wantMessages []string, until int64) {
	t.Helper()
	ctx := context.Background()
	dir := w.cfg.dataDir
	path := filepath.Join(dir, "state.json")
	driver := restartDriver(w)
	mark := "job " + restartJobID + ": late settlement not sent: "
	turn := func() (lines []string, waits map[string]string, slot state) {
		t.Helper()
		if sent, err := driver.stepLocked(ctx, 3); sent || err != nil {
			t.Fatalf("retired worker sent=%v: %v", sent, err)
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.HasPrefix(line, mark) {
				lines = append(lines, line)
			}
		}
		raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
		var status map[string]json.RawMessage
		if err != nil || json.Unmarshal(raw, &status) != nil {
			t.Fatalf("unreadable status: %s %v", raw, err)
		}
		if status["settlement_holds"] != nil {
			t.Fatalf("a settlement wait became a hold: %s", raw)
		}
		if raw := status["settlement_waits"]; raw != nil && json.Unmarshal(raw, &waits) != nil {
			t.Fatalf("unreadable settlement waits: %s", raw)
		}
		if slot, err = loadWorker(path, 3); err != nil {
			t.Fatal(err)
		}
		if slot.SettlementHold != "" || slot.Pending != restartJobID {
			t.Fatalf("gate changed the slot: pending %q, hold %q", slot.Pending, slot.SettlementHold)
		}
		return lines, waits, slot
	}
	money := func(s state) string {
		retries := "none"
		if s.Active.Retries != nil {
			retries = fmt.Sprint(*s.Active.Retries)
		}
		return fmt.Sprintf("reservation %d, settlement gas %d, debit until %d, retries %s, receipt %t, message %q", s.Reservation, s.SettlementGas, s.Active.DebitUntil, retries, s.Active.GatewayReceipt, s.Active.Error)
	}
	lines, waits, first := turn()
	t.Logf("turn 1: lines %q, waits %q", lines, waits)
	if wantMessages == nil {
		if len(lines) != 0 || waits[restartJobID] != "" {
			t.Fatalf("a job the late path cannot settle logged a wait: %q %q", lines, waits)
		}
		return
	}
	if len(lines) != 1 {
		t.Fatalf("turn logged %d late settlement lines, want 1: %q", len(lines), logs.String())
	}
	for _, want := range wantMessages {
		if !strings.Contains(lines[0], want) || !strings.Contains(waits[restartJobID], want) {
			t.Fatalf("missing %q in the log line %q or the status wait %q", want, lines[0], waits[restartJobID])
		}
	}
	if name == "settle_503" {
		// The refused authorization holds until its height, then the window gate names it.
		var second state
		lines, _, second = turn()
		if len(lines) != 2 || !strings.Contains(lines[1], fmt.Sprintf("head 19000 <= debit_until %d", until)) {
			t.Fatalf("turn after the refusal: %q", lines)
		}
		first = second
	}
	before := len(lines)
	lines, waits, again := turn()
	if len(lines) != before {
		t.Fatalf("an identical turn logged again: %q", lines[before:])
	}
	if waits[restartJobID] == "" {
		t.Fatalf("the status lost the wait of job %s: %q", restartJobID, waits)
	}
	if money(again) != money(first) {
		t.Fatalf("a gate changed the checkpoint: %s -> %s", money(first), money(again))
	}
	if want := map[bool]int{true: 1, false: 0}[name == "settle_503"]; *settles != want {
		t.Fatalf("sent %d settlements, want %d", *settles, want)
	}
}

// Recovery can see the old completed reply while a retry is still in transit.
func TestRetryKeepsAuthorizedHeight(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	job := workloadobs.Job{JobID: "work", Model: "m", DebitUntil: 19002, Stages: map[string]workloadobs.Stage{}}
	reply := httptest.NewRecorder()
	fmt.Fprint(reply, `{"model":"m","dendra":{"job_id":"work"},"choices":[{"message":{"content":"42"}}],"workload":{"job_id":"work","debit_until_height":18565,"open_until_height":18350}}`)
	w.decodeReply(&job, reply.Result())
	if job.DebitUntil != 19002 {
		t.Fatal("stale receipt shortened the late debit window")
	}
}

func TestExternalPaymentCache(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	s := state{Address: testAddress}
	job := &workloadobs.Job{Stages: map[string]workloadobs.Stage{}}
	for i := int64(1); i <= 256; i++ {
		s.rememberPayment(job, workloadbudget.Opening{Hash: fmt.Sprintf("%064X", i)}, history{head: i})
	}
	if len(s.PaidElsewhere) > 128 || s.PaidElsewhere[fmt.Sprintf("%064X", 256)] != 256 {
		t.Fatal("external payment cache exceeded its bound or evicted the newest proof")
	}
	h := history{head: 255}
	if err := w.reconcileRefunds(context.Background(), &s, &h); err == nil {
		t.Fatal("payment checkpoint accepted an older head")
	}
}
