package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

const signerAddress = "dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"

type signerIndex struct {
	laterSettlementHeights     []int64
	declaration                bool
	settlementJob              string
	settlementCode             uint32
	lagging                    bool
	balance                    string
	height                     int64
	headTime                   time.Time
	refund                     bool
	auditRefund                int64
	debit                      int64
	previousDay, unavailable   bool
	missingPrimary, settlement bool
}

func installSignerIndex(t *testing.T, c *chainClient) *signerIndex {
	t.Helper()
	idx, handler := signerIndexFixture(t, c)
	c.http.Transport = fixtureTransport(handler)
	return idx
}

func fixtureTransport(handler http.Handler) http.RoundTripper {
	return signerTransport(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, r)
		return out.Result(), nil
	})
}

func signerIndexFixture(t *testing.T, c *chainClient) (*signerIndex, http.Handler) {
	t.Helper()
	clock := time.Now().UTC()
	idx := &signerIndex{height: 41, headTime: clock, balance: "20000000000"}
	c.chainIDv = "workload-test"
	c.stopping = t.Context() // A daily comparison ends with the test.
	c.cfg.paidClient = signerAddress
	c.cfg.dayBudget, c.cfg.totalBudget = workloadbudget.DailyLimit, workloadbudget.LifetimeLimit
	key := map[string]string{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": "fixture"}
	return idx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		height := idx.height
		if _, err := os.Stat(os.Getenv("DENDRA_TEST_TX_LOG") + ".advanced"); err == nil {
			height = 44
		}
		opened := false
		if ledger := os.Getenv("DENDRA_TEST_TX_LOG"); ledger != "" {
			raw, _ := os.ReadFile(ledger)
			opened = strings.HasPrefix(string(raw), "open-job\n")
		} else if log := os.Getenv("GW_LOG"); log != "" {
			raw, _ := os.ReadFile(log)
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "tx jobs open-job") && !strings.Contains(line, "--dry-run") {
					opened = true
				}
			}
		}
		sequence := "0"
		if idx.debit != 0 || opened {
			sequence = "1"
		}
		if idx.settlement {
			sequence = fmt.Sprint(2 + len(idx.laterSettlementHeights))
		}
		if idx.declaration {
			sequence = fmt.Sprint(3 + len(idx.laterSettlementHeights))
		}
		switch {
		case r.URL.Path == verdictTxPath:
			writeVerdictTx(w)
		case idx.auditRefund > 0 && r.URL.Path == "/block_search" && strings.Contains(r.URL.Query().Get("query"), "audit_retention_unwound"):
			fmt.Fprint(w, `{"result":{"total_count":"1","blocks":[{"block":{"header":{"height":"44","chain_id":"workload-test"}}}]}}`)
		case idx.auditRefund > 0 && r.URL.Path == "/block_results" && r.URL.Query().Get("height") == "44":
			fmt.Fprintf(w, `{"result":{"height":"44","finalize_block_events":[{"type":"audit_retention_unwound","attributes":[{"key":"job_id","value":%q},{"key":"refunded","value":"%d"}]}]}}`, deliveryID, idx.auditRefund)
		case r.URL.Path == "/dendra/jobs/v1/assigned_committee/"+deliveryID:
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			fmt.Fprint(w, `{"members":["dm1","dm2"]}`)
		case r.URL.Path == "/dendra/jobs/v1/commit/"+deliveryID+"__dm2":
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			fmt.Fprintf(w, `{"commit":{"job_id":%q,"kind":"infer","result_commit":%q}}`, deliveryID+"__dm2", strings.Repeat("b", 64))
		case r.URL.Path == "/dendra/jobs/v1/commit/"+deliveryID+"__dm1":
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			if idx.missingPrimary {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"commit":{"job_id":%q,"kind":"infer","result_commit":%q}}`, deliveryID+"__dm1", strings.Repeat("a", 64))
		case r.URL.Path == "/dendra/jobs/v1/job/"+deliveryID && !idx.refund:
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			fmt.Fprintf(w, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":"open"}}`, deliveryID, signerAddress)
		case r.URL.Path == "/dendra/jobs/v1/job/"+deliveryID && idx.refund:
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			fmt.Fprintf(w, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":"open+expired+refunded"}}`, deliveryID, signerAddress)
		case strings.Contains(r.URL.Path, "/balances/"):
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			fmt.Fprintf(w, `{"balance":{"denom":"udndr","amount":%q}}`, idx.balance)
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(w, `{"block":{"header":{"height":"%d","time":%q,"chain_id":"workload-test"}}}`, height, idx.headTime.Format(time.RFC3339Nano))
		case strings.HasSuffix(r.URL.Path, "/account_info/"+signerAddress):
			h := fmt.Sprint(height)
			if r.Header.Get("x-cosmos-block-height") != h {
				t.Error("account snapshot is not pinned")
			}
			w.Header().Set("x-cosmos-block-height", h)
			json.NewEncoder(w).Encode(map[string]any{"info": map[string]any{"address": signerAddress, "sequence": sequence, "pub_key": key}})
		case strings.HasSuffix(r.URL.Path, "/txs"):
			w.Header().Set("x-cosmos-block-height", fmt.Sprint(height))
			_, offline := os.Stat(os.Getenv("DENDRA_TEST_TX_LOG") + ".unreadable")
			if idx.unavailable || offline == nil {
				w.WriteHeader(503)
				return
			}
			rows := []any{}
			if idx.debit != 0 || opened {
				when := clock.Truncate(time.Second)
				if idx.previousDay {
					when = when.AddDate(0, 0, -1)
				}
				amount := idx.debit
				messages := []any{}
				if opened {
					amount += 101
					messages = append(messages, map[string]string{"@type": "/dendra.jobs.v1.MsgOpenJob", "creator": signerAddress, "job_id": deliveryID, "fee": "100"})
				}
				signer := map[string]any{"public_key": key, "sequence": "0"}
				event := map[string]any{"type": "coin_spent", "attributes": []any{
					map[string]string{"key": "spender", "value": signerAddress},
					map[string]string{"key": "amount", "value": fmt.Sprint(amount) + "udndr"},
				}}
				rows = append(rows, map[string]any{
					"code": 0, "timestamp": when, "txhash": strings.Repeat("A", 64), "height": "40",
					"events": []any{event},
					"tx":     map[string]any{"body": map[string]any{"messages": messages}, "auth_info": map[string]any{"signer_infos": []any{signer}}},
				})
			}
			if idx.settlement && !idx.lagging {
				job := idx.settlementJob
				if job == "" {
					job = deliveryID
				}
				for i, at := range append([]int64{43}, idx.laterSettlementHeights...) {
					hash := strings.Repeat(string(rune('B'+i)), 64)
					rows = append(rows, map[string]any{
						"code": idx.settlementCode, "timestamp": clock.Truncate(time.Second), "txhash": hash, "height": fmt.Sprint(at),
						"events": []any{map[string]any{"type": "coin_spent", "attributes": []any{map[string]string{"key": "spender", "value": signerAddress}, map[string]string{"key": "amount", "value": "7udndr"}}}},
						"tx":     map[string]any{"auth_info": map[string]any{"signer_infos": []any{map[string]any{"public_key": key, "sequence": fmt.Sprint(i + 1)}}}, "body": map[string]any{"messages": []any{map[string]string{"@type": "/dendra.jobs.v1.MsgSettleSemantic", "creator": signerAddress, "job_id": job}}}},
					})
				}
			}
			if idx.declaration {
				raw, _ := json.Marshal(rows[len(rows)-1])
				row := strings.NewReplacer(
					"MsgSettleSemantic", "MsgDeclareUnserved",
					strings.Repeat("C", 64), strings.Repeat("D", 64),
					`"sequence":"2"`, `"sequence":"3"`,
				).Replace(string(raw))
				rows = append(rows, json.RawMessage(row))
			}
			var first, last int64
			query, signer := r.URL.Query().Get("query"), "coin_spent.spender='"+signerAddress+"' AND "
			_, err := fmt.Sscanf(query, signer+"tx.height = %d", &first)
			if last = first; err != nil {
				_, err = fmt.Sscanf(query, signer+"tx.height >= %d AND tx.height <= %d", &first, &last)
			}
			if err != nil {
				t.Error("unbound history query", err)
			}
			total, _ := strconv.Atoi(sequence)
			found := []any{}
			for _, row := range rows {
				raw, _ := json.Marshal(row)
				var receipt struct{ Height json.Number }
				_ = json.Unmarshal(raw, &receipt)
				if at, _ := receipt.Height.Int64(); at < first || at > last {
					total--
				} else {
					found = append(found, row)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"total": strconv.Itoa(total), "tx_responses": found})
		default:
			http.NotFound(w, r)
		}
	})
}

func reserveFixture(t *testing.T, c *chainClient, id string) *txMeter {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(c.cfg.homeDir, "workload-receipts", id), 0700); err != nil {
		t.Fatal(err)
	}
	m := &txMeter{workloadID: id, openUntil: 42, debitUntil: 42, openingQuote: func() (int64, error) { return 42, nil }}
	if err := c.reserveWorkload(m, 100); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSignerChecksIndexedBudget(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		debit                        int64
		previous, unavailable, admit bool
	}{
		{"explicit zero", 0, false, false, true},
		{"daily cap", workloadbudget.DailyLimit, false, false, false},
		{"lifetime cap", workloadbudget.LifetimeLimit, true, false, false},
		{"unreadable index", 0, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := deliveryGateway(t, t.TempDir())
			deliveryNetwork(t, g, g.cfg.homeDir, true)
			idx := installSignerIndex(t, g.payer)
			idx.debit, idx.previousDay, idx.unavailable = tc.debit, tc.previous, tc.unavailable
			out := deliveryPost(t, g, workloadPath)
			_, err := os.Stat(filepath.Join(g.cfg.homeDir, "ledger"))
			if tc.admit && (out.Code != 200 || err != nil) {
				t.Fatalf("valid reservation failed: %s", out.Body)
			}
			if !tc.admit && (out.Code != 409 || !os.IsNotExist(err)) {
				t.Fatalf("signer admitted an unproven budget: %d %v", out.Code, err)
			}
		})
	}
}

func TestSignerRechecksBeforeSigning(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	m := reserveFixture(t, c, deliveryID)
	idx.debit = workloadbudget.DailyLimit
	err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m)
	calls, readErr := os.ReadFile(os.Getenv("GW_LOG"))
	if readErr != nil || !strings.Contains(string(calls), "--dry-run") {
		t.Fatal("missing local simulation", readErr)
	}
	if err == nil {
		t.Fatal("signed after the reservation ceased to fit")
	}
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job") && !strings.Contains(line, "--dry-run") {
			t.Fatal("signed after the reservation ceased to fit")
		}
	}
}

func TestSignerKeepsOpeningAcrossMidnight(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	m := reserveFixture(t, c, deliveryID)
	if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	prior, err := readJobReservation(root, deliveryID)
	if err != nil || prior.Calls != 1 {
		t.Fatal(prior, err)
	}
	// Restore the reservation and its indexed opening as they would be seen the next day.
	prior.Day = time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	if err = storeJournalJSON(root, "budget", prior); err != nil {
		t.Fatal(err)
	}
	idx.previousDay = true
	c.cfg.dayBudget = c.cfg.gasReserve
	recovered, err := readJobReservation(root, deliveryID)
	if err != nil {
		t.Fatal(err)
	}
	m.reservation = &recovered
	m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
	if err = c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err == nil {
		t.Fatal("reused an opening reservation")
	}
	result, err := c.settleMetered(deliveryID, 100, "payer", 8000, m)
	if err != nil || !result.Settled {
		t.Fatal("same-job settlement lost its reserved gas", result, err)
	}
	r, err := readJobReservation(root, deliveryID)
	if err != nil || r.Job != deliveryID || r.Calls != 2 || r.Day == prior.Day || r.Spent != 101 || r.Today != 0 {
		t.Fatal("lost prior-day debit or signing slot", r, err)
	}
	next := &txMeter{workloadID: "w0123456789abcdef0123456789abcdee", openUntil: 42, debitUntil: 42}
	if err = c.reserveWorkload(next, 100); err == nil {
		t.Fatal("replaced a live signer reservation", err)
	}
}

func TestSimultaneousSignerReservations(t *testing.T) {
	for _, cap := range []string{"day", "total"} {
		t.Run(cap, func(t *testing.T) {
			c := privateOpeningFixture(t, "ok")
			installSignerIndex(t, c)
			cost := int64(100) + 4*c.cfg.gasReserve
			if cap == "day" {
				c.cfg.dayBudget = 3 * cost
			} else {
				c.cfg.totalBudget = 3 * cost
			}
			start := make(chan struct{})
			results := make(chan error, 12)
			for i := 0; i < 12; i++ {
				id := fmt.Sprintf("w%032x", i)
				dir := filepath.Join(c.cfg.homeDir, "workload-receipts", id)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := storeReply(dir, unsentReply(id)); err != nil {
					t.Fatal(err)
				}
				go func() {
					<-start
					results <- c.reserveWorkload(&txMeter{workloadID: id, openUntil: 42, debitUntil: 42}, 100)
				}()
			}
			close(start)
			n := 0
			for i := 0; i < 12; i++ {
				if <-results == nil {
					n++
				}
			}
			if n != 3 {
				t.Fatalf("reserved %d jobs at one indexed height, want exactly 3", n)
			}
		})
	}
}

func TestParallelSettlementUsesRemainingReserve(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	cost := 100 + 4*c.cfg.gasReserve
	c.cfg.dayBudget = 2 * cost
	other := reserveFixture(t, c, deliveryID)
	own := reserveFixture(t, c, "w1123456789abcdef0123456789abcdef")
	if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", other); err != nil {
		t.Fatal(err)
	}
	// The confirmed opening of the first job already contributes to the day's debits.
	if err := c.openJobMetered(own.workloadID, 100, "payer", "bench-text", own); err != nil {
		t.Fatal("counted an indexed opening twice", idx, err)
	}
}

func TestUnreadableSignerBalanceAndFloor(t *testing.T) {
	for _, amount := range []string{"unknown", "100139", "100140"} {
		t.Run(amount, func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			deliveryNetwork(t, g, dir, true)
			idx := installSignerIndex(t, g.payer)
			idx.balance = amount
			out := deliveryPost(t, g, workloadPath)
			_, err := os.Stat(filepath.Join(dir, "ledger"))
			if amount == "100140" {
				if out.Code != 200 || err != nil {
					t.Fatalf("covered job refused: %d %v", out.Code, err)
				}
			} else if out.Code != 409 || !os.IsNotExist(err) {
				t.Fatalf("uncovered job signed: %d %v", out.Code, err)
			}
		})
	}
}

// A signed but not yet indexed opening of another job must keep its escrow held.
func TestSignerUnindexedOpeningHoldsEscrow(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	installSignerIndex(t, c) // index shows no debit and no opening
	g := c.cfg.gasReserve
	cost := 100 + 4*g
	c.cfg.dayBudget = 2*cost - 1
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	a := "w0123456789abcdef0123456789abcd0a"
	if err := os.MkdirAll(filepath.Join(root, a), 0700); err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Format(time.DateOnly)
	book := reservationBook{Version: 4, Jobs: map[string]signerReservation{a: {Address: signerAddress, Job: a, Day: day, Fee: 100, Gas: g, Head: 41, Spent: 0, Today: 0, Until: 42, Calls: 1}}}
	if err := storeJournalJSON(root, "budget", book); err != nil {
		t.Fatal(err)
	}
	b := "w0123456789abcdef0123456789abcd0b"
	if err := os.MkdirAll(filepath.Join(root, b), 0700); err != nil {
		t.Fatal(err)
	}
	err := c.reserveWorkload(&txMeter{workloadID: b, openUntil: 42, debitUntil: 42}, 100)
	if err == nil {
		t.Fatalf("admitted a second job: day budget %d < 2 x %d with an unindexed signed opening", c.cfg.dayBudget, cost)
	}
	if !strings.Contains(err.Error(), "signer budget") {
		t.Fatal(err)
	}
	// A gas-only recovery also needs its formerly indexed opening in the current snapshot.
	entry := book.Jobs[a]
	entry.SettlementOnly = true
	if err := book.save(root, entry); err != nil {
		t.Fatal(err)
	}
	if err := c.reserveWorkload(&txMeter{workloadID: b, openUntil: 42, debitUntil: 42}, 100); err == nil {
		t.Fatal("gas-only entry concealed a missing indexed opening")
	}

}

// A job whose opening and three settlements were signed has no gas slot left.
func TestSignerFourthSettlementRefused(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	installSignerIndex(t, c)
	m := reserveFixture(t, c, deliveryID)
	if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	book, err := readBook(root)
	if err != nil {
		t.Fatal(err)
	}
	r := book.Jobs[deliveryID]
	r.Calls = 1 + workloadbudget.PricedSettlements
	if err = book.save(root, r); err != nil {
		t.Fatal(err)
	}
	m.reservation = &r
	m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
	before, err := os.ReadFile(os.Getenv("GW_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.settleMetered(deliveryID, 100, "payer", 8000, m)
	after, readErr := os.ReadFile(os.Getenv("GW_LOG"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	signed := 0
	for _, line := range strings.Split(string(after[len(before):]), "\n") {
		if strings.Contains(line, "settle-semantic") && !strings.Contains(line, "--dry-run") {
			signed++
		}
	}
	if signed != 0 {
		t.Fatalf("signed a fifth transaction for one job (%d settle broadcasts), err=%v", signed, err)
	}
	if err != nil || result.Settled || !strings.Contains(result.Reason, "gas slot") {
		t.Fatalf("unexpected settlement result: %+v, %v", result, err)
	}
}

func TestSignerSameDayIndexRegression(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	idx.debit = 100
	a := reserveFixture(t, c, deliveryID)
	idx.height++
	idx.previousDay = true // Same lifetime debit, reindexed against yesterday.
	a.openUntil, a.debitUntil = idx.height+1, idx.height+1
	err := c.consumeWorkload(a, signerAddress, "open-job", "100", a.openUntil)
	if err == nil || !strings.Contains(err.Error(), "history went backwards") {
		t.Fatalf("regressing index: %v", err)
	}
}

func TestSignerMissingBookWithUnresolvedJob(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	installSignerIndex(t, c)
	reserveFixture(t, c, deliveryID)
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	body, err := json.Marshal(map[string]any{"workload": workloadReceipt{JobID: deliveryID, Interrupted: true, OpenUntil: 42, DebitUntil: 43}})
	if err != nil {
		t.Fatal(err)
	}
	if err := storeReply(filepath.Join(root, deliveryID), workloadReply{410, body}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "budget")); err != nil {
		t.Fatal(err)
	}
	err = c.reserveWorkload(&txMeter{workloadID: "w0123456789abcdef0123456789abcd0b", openUntil: 42, debitUntil: 42}, 100)
	if err == nil || !strings.Contains(err.Error(), "previous workload debit still unresolved") {
		t.Fatalf("missing budget with live receipt: %v", err)
	}
}

func TestSignerConfigSpendingLimits(t *testing.T) {
	m := map[string]string{
		"DENDRA_WORKLOAD_GATE":               "1",
		"DENDRA_WORKLOAD_DAY_BUDGET_UDNDR":   "200000000",
		"DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000",
		"DENDRA_WORKLOAD_FLOOR_UDNDR":        "100000",
		"DENDRA_FREE_TIER":                   "0",
		"DENDRA_DYN_PRICING":                 "0",
		"DENDRA_FEE":                         "2000",
		"DENDRA_GAS_RESERVE_UDNDR":           "10",
		"DENDRA_MIN_GAS_PRICES":              "0.001udndr",
		"DENDRA_API_KEY":                     "fixture-only-private-key",
	}
	if _, err := loadConfig(envReader(m)); err != nil {
		t.Error(err)
	}
	m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "200000001"
	if _, err := loadConfig(envReader(m)); err == nil {
		t.Error("accepted excess daily limit")
	}
	m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "50000000"
	for _, v := range []string{"", "99999", "1"} {
		m["DENDRA_WORKLOAD_FLOOR_UDNDR"] = v
		if _, err := loadConfig(envReader(m)); err == nil {
			t.Errorf("accepted floor %q", v)
		}
	}
}

func TestSignerCreditsOnlyObservedRefund(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	if err := os.WriteFile(os.Getenv("GW_LOG"), []byte("tx jobs open-job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	id := "w1123456789abcdef0123456789abcdef"
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	if err := os.MkdirAll(filepath.Join(root, id), 0700); err != nil {
		t.Fatal(err)
	}
	reserve := func() error { return c.reserveWorkload(&txMeter{workloadID: id, openUntil: 42}, 100) }
	cost := 100 + 4*c.cfg.gasReserve
	c.cfg.dayBudget = cost + 1
	if err := reserve(); err == nil {
		t.Fatal("credited an open escrow")
	}
	idx.refund = true
	c.cfg.dayBudget = cost
	if err := reserve(); err == nil {
		t.Fatal("credited the opening gas")
	}
	idx.refund = false // Node has since pruned the job. The refusal above still had to checkpoint its proof.
	c.cfg.dayBudget = cost + 1
	if err := reserve(); err != nil {
		t.Fatal("lost the observed refund", err)
	}
}

func TestIndexedSettlementReleasesPendingReserve(t *testing.T) {
	b := newLateBench(t)
	id := "w1123456789abcdef0123456789abcdef"
	b.idx.height = 45
	b.g.cfg.dayBudget = 108 + 100 + 4*b.g.cfg.gasReserve
	book := reservationBook{Version: 5, Jobs: map[string]signerReservation{
		deliveryID: {Address: signerAddress, Job: deliveryID, Day: time.Now().UTC().Format(time.DateOnly), Fee: 100, Gas: b.g.cfg.gasReserve, Head: 42, Until: 44, Calls: 2},
	}}
	if err := storeJournalJSON(b.root, "budget", book); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(b.root, deliveryID)
	if err := storeJournalJSON(dir, "reply", privateJournalEntry{waitingReply(), &pendingResult{Job: deliveryID}}); err != nil {
		t.Fatal(err)
	}
	reserve := func() error {
		return b.g.payer.reserveWorkload(&txMeter{workloadID: id, openUntil: 46}, 100)
	}
	if err := reserve(); err == nil {
		t.Fatal("released an unpaid job's reserve")
	}
	b.idx.settlement = true
	if err := reserve(); err != nil {
		t.Fatal("indexed payment left unused gas reserved", err)
	}
}

func TestSignerAuditRefundRespectsBothCaps(t *testing.T) {
	b := newLateBench(t)
	c := b.g.payer
	b.idx.height, b.idx.settlement = 45, true
	maximum := 108 + 100 + 4*c.cfg.gasReserve - 80
	reserve := func() error {
		return c.reserveWorkload(&txMeter{workloadID: "w1123456789abcdef0123456789abcdef", openUntil: b.idx.height + 1}, 100)
	}
	c.cfg.dayBudget, c.cfg.totalBudget = maximum, maximum
	if err := reserve(); err == nil {
		t.Fatal("credited an escrow without an audit refund")
	}
	b.idx.height, b.idx.auditRefund = 46, 80
	c.cfg.dayBudget--
	if err := reserve(); err == nil {
		t.Fatal("audit refund exceeded daily cap")
	}
	c.cfg.dayBudget++
	c.cfg.totalBudget--
	if err := reserve(); err == nil {
		t.Fatal("audit refund exceeded lifetime cap")
	}
	c.cfg.totalBudget++
	b.idx.auditRefund = 0
	restarted := newChainClient(c.cfg, t.Logf)
	restarted.chainIDv, restarted.http.Transport = c.chainIDv, c.http.Transport
	c = restarted
	if err := reserve(); err != nil {
		t.Fatal("lost the exact audited refund after restart", err)
	}
}
