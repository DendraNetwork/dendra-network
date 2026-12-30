package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type inspectingRegistry struct {
	*freeStub
	check func()
}

func (s inspectingRegistry) registryEnforced() (bool, error) {
	s.check()
	return s.freeStub.registryEnforced()
}

func TestPrivateWorkloadEscrow(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{"DENDRA_WORKLOAD_GATE": "1", "DENDRA_WORKLOAD_FLOOR_UDNDR": "100000", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "50000000", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000", "DENDRA_FREE_TIER": "0", "DENDRA_DYN_PRICING": "0", "DENDRA_FEE": "2000", "DENDRA_GAS_RESERVE_UDNDR": "10", "DENDRA_MIN_GAS_PRICES": "0.001udndr", "DENDRA_API_KEY": "a-long-secret-for-private-work"}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.homeDir = t.TempDir()
	g := newGateway(cfg, t.Logf)
	installSignerIndex(t, g.payer)
	s := &freeStub{enforced: true, infos: stubModels(), answer: "42"}
	for i := range s.infos {
		s.infos[i].quoteHeight = 41
	}
	var currentID string
	var checked bool
	g.jobs = inspectingRegistry{s, func() {
		if checked {
			return
		}
		checked = true
		body, _ := os.ReadFile(filepath.Join(cfg.homeDir, "workload-receipts", currentID, "reply"))
		if !strings.Contains(string(body), `"not_broadcast":true`) {
			t.Error("new claim has no durable preflight receipt")
		}
	}}
	for i, tc := range []struct {
		path          string
		fee           int
		status, calls int
	}{
		{"/v1/chat/completions", 1000, 404, 0},
		{"/internal/workload/chat/completions", 2001, 409, 0},
		{"/internal/workload/chat/completions", 999, 409, 0},
		{"/internal/workload/chat/completions", 1500, 200, 1},
		{"/internal/workload/chat/completions", 1500, 200, 1},
		{"/internal/workload/reconcile", 1000, 409, 1},
		{"/internal/workload/chat/completions", 1000, 409, 1},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"model":"text-8gb","messages":[{"role":"user","content":"Six times seven?"}],"max_tokens":64}`))
		gen, err := journalGeneration(filepath.Join(cfg.homeDir, "workload-receipts"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dendra-Journal", gen)
		id := []string{"0", "1", "2", "3", "3", "4", "4"}[i]
		req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cfg.apiKey)
		currentID = "w0123456789abcdef0123456789abcde" + id
		req.Header.Set("X-Dendra-Job", currentID)
		req.Header.Set("X-Dendra-Fee", strconv.Itoa(tc.fee))
		req.Header.Set("X-Dendra-Gas", "10")
		res := httptest.NewRecorder()
		checked = false
		g.ServeHTTP(res, req)
		if res.Code != tc.status || s.calls != tc.calls {
			t.Errorf("%s fee %d: status %d paid calls %d; want %d/%d", tc.path, tc.fee, res.Code, s.calls, tc.status, tc.calls)
		}
	}
}

func privateOpeningFixture(t *testing.T, mode string) *chainClient {
	t.Helper()
	c := privateOpeningCLI(t, mode)
	installSignerIndex(t, c)
	return c
}

func privateOpeningCLI(t *testing.T, mode string) *chainClient {
	t.Helper()
	c := verdictFixture(t, mode)
	c.cfg.workloadGate = true
	c.cfg.homeDir = t.TempDir()
	path := filepath.Join(filepath.Dir(os.Getenv("GW_LOG")), "dendrad")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(string(raw), `"enforce_model_registry":false`, `"enforce_model_registry":true`, 1)
	script = strings.Replace(script, `if [ "$1 $2" = "keys show" ]; then`, `if [ "$1 $2 $3" = "query modelregistry current-models" ]; then echo '{"height":"41","work":[{"model":{"id":"bench-text","kind":"MODEL_KIND_TEXT","min_job_fee_udndr":"100","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1"}}]}'; exit 0; fi
if [ "$1 $2" = "keys show" ]; then`, 1)
	if err = os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPrivateSimulationRefusalCannotBroadcast(t *testing.T) {
	chain := privateOpeningFixture(t, "simrefused")
	t.Setenv("GW_SIM_REFUSAL", "gas estimate: 100\ncode 23: fee too high for the optimistic Nash equilibrium")
	m := reserveFixture(t, chain, "w0123456789abcdef0123456789abcdef")
	err := chain.openJobMetered(m.workloadID, 100, "payer", "bench-text", m)
	if err == nil || !strings.Contains(err.Error(), "Nash equilibrium") {
		t.Fatalf("missing simulation refusal: %v", err)
	}
	lines, _ := os.ReadFile(os.Getenv("GW_LOG"))
	for _, line := range strings.Split(string(lines), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job") && !strings.Contains(line, "--dry-run") {
			t.Fatal("broadcast after a refused simulation", line)
		}
	}
}

func TestReconcileAnInterruptedGateway(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{"DENDRA_WORKLOAD_GATE": "1", "DENDRA_WORKLOAD_FLOOR_UDNDR": "100000", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "50000000", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000", "DENDRA_FREE_TIER": "0", "DENDRA_DYN_PRICING": "0", "DENDRA_GAS_RESERVE_UDNDR": "10", "DENDRA_MIN_GAS_PRICES": "0.001udndr", "DENDRA_API_KEY": "private-gateway-bench"}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.homeDir = t.TempDir()
	g := newGateway(cfg, t.Logf)
	root := filepath.Join(cfg.homeDir, "workload-receipts")
	gen, err := journalGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	id := "w0123456789abcdef0123456789abcdef"
	if err = os.Mkdir(filepath.Join(root, id), 0700); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/internal/workload/reconcile", nil)
	r.Header.Set("Authorization", "Bearer "+cfg.apiKey)
	r.Header.Set("X-Dendra-Job", id)
	r.Header.Set("X-Dendra-Journal", gen)
	lock, busy, err := lockWorkloadJournal(root)
	if err != nil || busy {
		t.Fatal("could not claim the test signer", err)
	}
	active := httptest.NewRecorder()
	g.ServeHTTP(active, r)
	lock.Close()
	if active.Code != 202 {
		t.Fatalf("reconciliation overtook an active signer: %d", active.Code)
	}
	out := httptest.NewRecorder()
	g.ServeHTTP(out, r)
	if out.Code != 410 || !strings.Contains(out.Body.String(), "interrupted") || strings.Contains(out.Body.String(), "not_broadcast") || strings.Contains(out.Body.String(), "settlement_retries") {
		t.Fatalf("quiet signer did not identify an interrupted claim: %d %s", out.Code, out.Body.String())
	}
}

func TestPrivateOpeningUsesSignedPriceExpiry(t *testing.T) {
	chain := privateOpeningFixture(t, "ok")
	id := "w0123456789abcdef0123456789abcdef"
	models, err := chain.workModelInfo()
	if err != nil || len(models) != 1 || models[0].quoteHeight != 41 {
		t.Fatal("missing registry quote", models, err)
	}
	m := reserveFixture(t, chain, id)
	if err := chain.openJobMetered(id, 100, "payer", "bench-text", m); err != nil {
		t.Fatalf("opening outlives its floor quote or failed: %v", err)
	}
	log, _ := os.ReadFile(os.Getenv("GW_LOG"))
	var found int
	for _, line := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job") {
			found++
			if !strings.Contains(line, "--timeout-height 42") {
				t.Fatal("opening outlives its floor quote", line)
			}
		}
	}
	if found != 2 {
		t.Fatal("missing dry run or signed opening", found)
	}
}

func TestPrivateSettlementPersistsSignedDeadline(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	c.cfg.homeDir = t.TempDir()
	id := "w0123456789abcdef0123456789abcdef"
	dir := filepath.Join(c.cfg.homeDir, "workload-receipts", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m := reserveFixture(t, c, id)
	if err := c.openJobMetered(id, 100, "payer", "bench-text", m); err != nil {
		t.Fatal(err)
	}
	m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
	if settled, err := c.settleMetered(id, 100, "payer", 8000, m); err != nil || !settled.Settled {
		t.Fatalf("settlement outlives its durable deadline or failed: %v %v", settled, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "reply"))
	if !strings.Contains(string(raw), `"debit_until_height":43`) {
		t.Fatal("settlement has no durable signing deadline", string(raw))
	}
	log, _ := os.ReadFile(os.Getenv("GW_LOG"))
	var found int
	for _, line := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(line, "tx jobs settle-semantic") {
			found++
			if !strings.Contains(line, "--timeout-height 43") {
				t.Fatal("settlement outlives its durable deadline", line)
			}
		}
	}
	if found != 2 {
		t.Fatal("missing dry run or signed settlement", found)
	}
}

func TestPrivateOpeningRequiresBudget(t *testing.T) {
	chain := privateOpeningFixture(t, "ok")
	id := "w0123456789abcdef0123456789abcdef"
	meter := &txMeter{workloadID: id, openUntil: 42}
	err := chain.openJobMetered(id, 100, "payer", "bench-text", meter)
	log, _ := os.ReadFile(os.Getenv("GW_LOG"))
	if err == nil || strings.Contains(string(log), "tx jobs open-job") {
		t.Fatalf("opening reached the payer without a budget reservation: %v", err)
	}
}

func TestParallelPrivateHandlers(t *testing.T) {
	g := deliveryGateway(t, t.TempDir())
	installSignerIndex(t, g.payer)
	stub := &freeStub{enforced: true, infos: stubModels(), answer: "42", entered: make(chan struct{}, 6), release: make(chan struct{})}
	for i := range stub.infos {
		stub.infos[i].quoteHeight = 41
	}
	g.jobs = stub
	g.cfg.dayBudget = 3 * (1000 + 4*g.cfg.gasReserve)
	generation, err := journalGeneration(filepath.Join(g.cfg.homeDir, "workload-receipts"))
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan int, 6)
	for i := range 6 {
		go func() {
			req := httptest.NewRequest("POST", workloadPath, strings.NewReader(`{"model":"text-8gb","messages":[{"role":"user","content":"Hello"}],"max_tokens":64}`))
			req.Header.Set("X-Dendra-Journal", generation)
			req.Header.Set("X-Dendra-Job", fmt.Sprintf("w%032x", i))
			req.Header.Set("X-Dendra-Fee", "1000")
			req.Header.Set("X-Dendra-Gas", fmt.Sprint(g.cfg.gasReserve))
			req.Header.Set("Content-Length", fmt.Sprint(req.ContentLength))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
			w := httptest.NewRecorder()
			<-start
			g.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	close(start)
	entered, refused := 0, 0
	deadline := time.After(30 * time.Second)
	for range 6 {
		select {
		case <-stub.entered:
			entered++
		case code := <-done:
			refused++
			if code != 409 {
				t.Errorf("unexpected refusal %d", code)
			}
		case <-deadline:
			close(stub.release)
			t.Fatal("worker did not enter private engine")
		}
	}
	close(stub.release)
	for range entered {
		if code := <-done; code != 200 {
			t.Errorf("dispatched job failed: %d", code)
		}
	}
	if entered != 3 || refused != 3 {
		t.Fatalf("jobs concurrently inside the private engine: %d, refused %d", entered, refused)
	}
}

// Hold the account lock while a private request enters. Change the registry before allowing its dry run.
func TestQueuedOpeningRequotesAtSigner(t *testing.T) {
	for _, floor := range []string{"100", "101"} {
		t.Run(floor, func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			deliveryNetwork(t, g, dir, true)
			idx := installSignerIndex(t, g.payer)
			path := filepath.Join(dir, "dendrad")
			script := strings.Replace(deliveryCLI, "h=41; echo", `read h f < "$DENDRA_TEST_QUOTE"; echo`, 1)
			script = strings.Replace(script, `"min_job_fee_udndr":"100"`, `"min_job_fee_udndr":"'"$f"'"`, 1)
			script = strings.Replace(script, `case " $* " in *" --dry-run "*`, `echo "$*" >> "$DENDRA_TEST_FLAGS"; case " $* " in *" --dry-run "*`, 1)
			quote, flags := filepath.Join(dir, "quote"), filepath.Join(dir, "flags")
			t.Setenv("DENDRA_TEST_QUOTE", quote)
			t.Setenv("DENDRA_TEST_FLAGS", flags)
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(quote, []byte("41 100\n"), 0600); err != nil {
				t.Fatal(err)
			}
			lock := signLock(g.cfg.paidClient)
			lock.Lock()
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { result <- deliveryPost(t, g, workloadPath) }()
			// A durable preflight reservation means this request has already seen the old quote.
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := readJobReservation(filepath.Join(dir, "workload-receipts"), deliveryID); err == nil {
					break
				}
				if time.Now().After(deadline) {
					lock.Unlock()
					t.Fatal("request did not reach admission")
				}
				time.Sleep(time.Millisecond)
			}
			idx.height = 46
			if err := os.WriteFile(quote, []byte("46 "+floor+"\n"), 0600); err != nil {
				lock.Unlock()
				t.Fatal(err)
			}
			lock.Unlock()
			out := <-result
			raw, _ := os.ReadFile(flags)
			if floor == "101" {
				if out.Code != 409 || strings.Contains(string(raw), "open-job") {
					t.Fatal("changed quote reached the signer", out.Code, string(raw))
				}
				return
			}
			if out.Code != 200 || len(regexp.MustCompile(`(?m)^tx jobs open-job .* --timeout-height 48 `).FindAll(raw, -1)) != 2 || !strings.Contains(out.Body.String(), `"open_until_height":48`) {
				t.Fatalf("queued opening used an old price deadline: HTTP %d %s %s", out.Code, raw, out.Body)
			}
		})
	}
}

func TestCertifiedRefusalFreesSignerAtSameHeight(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	path := filepath.Join(dir, "dendrad")
	script := strings.Replace(deliveryCLI, "echo 'gas estimate: 1000'; exit 0", "echo 'simulation refused'; exit 1", 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	g.cfg.dayBudget = 100 + 4*g.cfg.gasReserve
	out := deliveryPost(t, g, workloadPath)
	if out.Code != 409 || !strings.Contains(out.Body.String(), `"not_broadcast":true`) {
		t.Fatal(out.Code, out.Body)
	}
	second := "w1123456789abcdef0123456789abcdef"
	if err := g.payer.reserveWorkload(&txMeter{workloadID: second, openUntil: 42}, 100); err != nil {
		t.Fatal("certified refusal still occupies signer allowance", err)
	}
}
