package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Bench of the free budget through the gateway's HTTP surface (freebudget.go, handler.go,
// job.go::runFree): a client asks a challenge, solves it, takes a token, and asks a question on a
// registered model; every refusal code of conception.md section 7 is produced by its cause. The
// engine is a stub of pricedRunner: the chain's side is benched in gas_test.go and ledger_test.go.

const stubGatewayAddr = "dendra1gatewaykey"

type freeStub struct {
	mu       sync.Mutex
	enforced bool
	regErr   error
	infos    []modelInfo
	infoErr  error
	balance  int64
	balErr   error
	recs     []txRecord
	err      error
	answer   string
	calls    int
	fees     []int64
	models   []string
	entered  chan struct{}
	release  chan struct{}
}

func (s *freeStub) quick(string, int64, int64, string, string, int) (*jobResult, error) {
	return nil, errors.New("the free budget never takes the flat path")
}

func (s *freeStub) quickMetered(string, int64, int64, int64, string, string, int) (*jobResult, error) {
	return nil, errors.New("the free budget never takes the metered path")
}

func (s *freeStub) advertisedModels() ([]string, bool, error) {
	return infoIDs(s.infos), s.enforced, s.regErr
}

func (s *freeStub) registryEnforced() (bool, error)     { return s.enforced, s.regErr }
func (s *freeStub) workModelInfo() ([]modelInfo, error) { return s.infos, s.infoErr }

func (s *freeStub) balanceUdndr(addr string) (int64, error) {
	if addr != stubGatewayAddr {
		return 0, errors.New("the balance of another address was read")
	}
	return s.balance, s.balErr
}

func (s *freeStub) quickPriced(prompt string, fee, outAllow int64, client, model string, timeoutS int, meter *txMeter) (*jobResult, error) {
	s.mu.Lock()
	s.calls++
	s.fees, s.models = append(s.fees, fee), append(s.models, model)
	recs, err, answer, entered, release := s.recs, s.err, s.answer, s.entered, s.release
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
		<-release
	}
	for _, r := range recs {
		meter.add(r)
	}
	if err != nil {
		return nil, err
	}
	escrow, actual := fee, fee
	served := modelID
	if s.enforced {
		served = model
	}
	return &jobResult{ServedModel: served, JID: "job-free", Committee: []string{"m1"}, Answer: &answer, InTok: promptTokens(prompt), OutTok: 2,
		FeeEscrow: &escrow, FeeActual: &actual}, nil
}

func (s *freeStub) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// The genesis's two text models, a text model the free tier cannot afford, and an image model.
func stubModels() []modelInfo {
	return []modelInfo{
		{id: "text-8gb", kind: "MODEL_KIND_TEXT", minFee: 1_000, priceIn: 250_000, priceOut: 1_000_000, priced: true, license: "apache-2.0"},
		{id: "text-48gb", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 750_000, priceOut: 3_000_000, priced: true},
		{id: "text-dear", kind: "MODEL_KIND_TEXT", minFee: 1_000, priceIn: 1, priceOut: 1_000_000_000, priced: true},
		{id: "image-x", kind: "MODEL_KIND_IMAGE", minFee: 1_000, priceIn: 1, priceOut: 1},
	}
}

// freeGateway is a gateway with the free budget armed, on the stub, with the env overrides.
func freeGateway(t *testing.T, over map[string]string) (*gateway, *freeStub) {
	t.Helper()
	env := map[string]string{
		"DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32", "DENDRA_CHAIN_READ": "cli",
		"DENDRA_FREE_UDNDR_DAY": "100000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000",
		"DENDRA_QUOTA_FILE":    filepath.Join(t.TempDir(), "quota.json"),
		"DENDRA_FREE_POW_BITS": "8", "DENDRA_GAS_RESERVE_UDNDR": "600",
		"DENDRA_FREE_KEYS_IP": "3", "DENDRA_FREE_KEYS_NET48": "15",
	}
	for k, v := range over {
		env[k] = v
	}
	cfg, err := loadConfig(envReader(env))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	stub := &freeStub{enforced: true, infos: stubModels(), balance: 10_000_000, answer: "hello there",
		recs: []txRecord{{sub: "open-job", class: txIncludedOK, fee: 612}, {sub: "settle-semantic", class: txIncludedOK, fee: 400}}}
	g.jobs, g.filter, g.gwAddr = stub, nil, stubGatewayAddr
	return g, stub
}

func serveFree(g *gateway, method, path, body, remote string, headers map[string]string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.RemoteAddr = remote
	response := httptest.NewRecorder()
	g.ServeHTTP(response, req)
	var doc map[string]any
	json.Unmarshal(response.Body.Bytes(), &doc)
	return response.Code, doc
}

func errCode(doc map[string]any) string {
	if e, ok := doc["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

// takeToken runs the client's side: a challenge, its proof, a token.
func takeToken(t *testing.T, g *gateway, remote string) string {
	t.Helper()
	code, doc := serveFree(g, "GET", "/v1/free/challenge", "", remote, nil)
	if code != 200 {
		t.Fatalf("challenge: %d %v", code, doc)
	}
	ch, _ := doc["challenge"].(string)
	bits, _ := doc["bits"].(float64)
	nonce := solve(t, ch, int(bits))
	code, doc = serveFree(g, "POST", "/v1/free/token", `{"challenge":"`+ch+`","nonce":"`+nonce+`"}`, remote, nil)
	if code != 200 {
		t.Fatalf("token: %d %v", code, doc)
	}
	tok, _ := doc["token"].(string)
	return tok
}

func askFree(g *gateway, tok, model, remote string) (int, map[string]any) {
	return serveFree(g, "POST", "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`,
		remote, map[string]string{"X-Dendra-Trial": tok})
}

func TestFreeChatEndToEnd(t *testing.T) {
	g, stub := freeGateway(t, nil)
	const ip = "203.0.113.7:4000"

	// The models are public, with the registry's prices and whether a full question is free.
	code, doc := serveFree(g, "GET", "/v1/models", "", ip, nil)
	if code != 200 {
		t.Fatalf("models without a key: %d %v", code, doc)
	}
	entries := map[string]map[string]any{}
	for _, row := range doc["data"].([]any) {
		e := row.(map[string]any)
		entries[e["id"].(string)] = e
	}
	if len(entries) != 4 || entries[modelID] != nil {
		t.Fatalf("the list is %v", entries)
	}
	full, _ := questionFee(int64(g.cfg.maxPromptChars)/4, 32, stubModels()[0])
	e8 := entries["text-8gb"]
	if e8["free"] != true || e8["free_question_max_udndr"] != float64(full) || e8["min_job_fee_udndr"] != float64(1_000) ||
		e8["price_in_per_mtok_udndr"] != float64(250_000) || e8["kind"] != "MODEL_KIND_TEXT" || e8["license"] != "apache-2.0" {
		t.Errorf("text-8gb = %v", e8)
	}
	if entries["text-dear"]["free"] != false || entries["image-x"]["free"] != false || entries["image-x"]["min_job_fee_udndr"] != nil {
		t.Errorf("text-dear = %v, image-x = %v", entries["text-dear"], entries["image-x"])
	}

	// No token, a forged one: refused before anything runs.
	for _, tok := range []string{"", "dft1.00.1.00"} {
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 401 || errCode(doc) != "trial_token_required" {
			t.Errorf("token %q: %d %v", tok, code, doc)
		}
	}
	if stub.callCount() != 0 {
		t.Fatal("a question ran without a token")
	}

	tok := takeToken(t, g, ip)
	code, doc = askFree(g, tok, "text-8gb", ip)
	if code != 200 || doc["model"] != "text-8gb" {
		t.Fatalf("a free question: %d %v", code, doc)
	}
	fee, _ := questionFee(promptTokens("user: hi"), 32, stubModels()[0])
	if len(stub.fees) != 1 || stub.models[0] != "text-8gb" {
		t.Fatalf("the engine ran %v on %v", stub.fees, stub.models)
	}
	if stub.fees[0] != fee && stub.fees[0] != 1_000 {
		t.Errorf("the escrow is %d", stub.fees[0])
	}
	meta, _ := doc["dendra"].(map[string]any)
	if meta["cost_udndr"] != float64(stub.fees[0]) || meta["gas_udndr"] != float64(1012) {
		t.Errorf("the dendra block is %v", meta)
	}
	spent, todayHeld, held, _ := g.quota.budgetState()
	if spent != stub.fees[0]+1012 || todayHeld != 0 || held != 0 {
		t.Errorf("the ledger holds spent=%d todayHeld=%d held=%d, want %d 0 0", spent, todayHeld, held, stub.fees[0]+1012)
	}

	// The same token as a bearer (the API trial, G94).
	if code, doc := serveFree(g, "POST", "/v1/chat/completions", `{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`,
		ip, map[string]string{"Authorization": "Bearer " + tok}); code != 200 {
		t.Errorf("the bearer token: %d %v", code, doc)
	}

	// The model refusals cost nothing.
	before := stub.callCount()
	for model, want := range map[string]string{modelID: "model_not_accepted", "text-z": "model_not_accepted",
		"text-dear": "model_not_free", "image-x": "model_not_free"} {
		if code, doc := askFree(g, tok, model, ip); code != 400 || errCode(doc) != want {
			t.Errorf("model %q: %d %v, want 400 %s", model, code, doc, want)
		}
	}
	if stub.callCount() != before {
		t.Error("a refused model reached the engine")
	}
	if code, doc := serveFree(g, "GET", "/v1/free/status", "", ip, nil); code != 200 || doc["open"] != true || doc["reason"] != "" {
		t.Errorf("status: %d %v", code, doc)
	}
}

// TestFreeRefusalCodes produces each refusal of the free budget from its cause.
func TestFreeRefusalCodes(t *testing.T) {
	const ip, ip2 = "203.0.113.7:4000", "198.51.100.9:4000"

	t.Run("free_budget_daily", func(t *testing.T) {
		// "hi" costs the minimum fee 1000; the reservation is 1000 + 4 x 600 = 3400; the first
		// question spends 1000 + 1012, the second would pass 5000.
		g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_UDNDR_DAY": "5000", "DENDRA_FREE_MAX_FEE_UDNDR": "2000"})
		tok := takeToken(t, g, ip)
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 200 {
			t.Fatalf("first: %d %v", code, doc)
		}
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 429 || errCode(doc) != "free_budget_daily" {
			t.Errorf("second: %d %v", code, doc)
		}
	})
	t.Run("the status closes on a spent day", func(t *testing.T) {
		g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_UDNDR_DAY": "2012", "DENDRA_FREE_MAX_FEE_UDNDR": "1000",
			"DENDRA_GAS_RESERVE_UDNDR": "253"})
		// The reservation is 1000 + 4 x 253 = 2012, the whole day; the question spends 1000 + 1012.
		if code, doc := askFree(g, takeToken(t, g, ip), "text-8gb", ip); code != 200 {
			t.Fatalf("%d %v", code, doc)
		}
		if _, doc := serveFree(g, "GET", "/v1/free/status", "", ip, nil); doc["open"] != false || doc["reason"] != "free_budget_daily" {
			t.Errorf("status: %v", doc)
		}
	})
	t.Run("free_budget_empty", func(t *testing.T) {
		g, stub := freeGateway(t, nil)
		stub.balance = 3_399
		tok := takeToken(t, g, ip)
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 503 || errCode(doc) != "free_budget_empty" || stub.callCount() != 0 {
			t.Errorf("%d %v calls=%d", code, doc, stub.callCount())
		}
		stub.balErr = errors.New("node down")
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 503 || errCode(doc) == "" || stub.callCount() != 0 {
			t.Errorf("an unreadable balance: %d %v", code, doc)
		}
	})
	t.Run("models_unavailable", func(t *testing.T) {
		g, stub := freeGateway(t, nil)
		tok := takeToken(t, g, ip)
		stub.regErr = errors.New("node down")
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 503 || errCode(doc) != "models_unavailable" {
			t.Errorf("%d %v", code, doc)
		}
	})
	t.Run("quota_exhausted, and one token from two addresses", func(t *testing.T) {
		// A question of "hi" counts 1 + 32 tokens; the bucket holds 40.
		g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_TOK_IP": "40"})
		tok := takeToken(t, g, ip)
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 200 {
			t.Fatalf("first: %d %v", code, doc)
		}
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 429 || errCode(doc) != "quota_exhausted" {
			t.Errorf("the same address: %d %v", code, doc)
		}
		if code, doc := askFree(g, tok, "text-8gb", ip2); code != 429 || errCode(doc) != "quota_exhausted" {
			t.Errorf("the same token from another address: %d %v", code, doc)
		}
		if code, doc := askFree(g, takeToken(t, g, ip2), "text-8gb", ip2); code != 200 {
			t.Errorf("another address with its own token: %d %v", code, doc)
		}
	})
	t.Run("free_busy", func(t *testing.T) {
		g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_MAX_INFLIGHT": "1", "DENDRA_FREE_MAX_INFLIGHT_IP": "1"})
		stub.entered, stub.release = make(chan struct{}), make(chan struct{})
		tok := takeToken(t, g, ip)
		done := make(chan int)
		go func() { code, _ := askFree(g, tok, "text-8gb", ip); done <- code }()
		<-stub.entered
		if code, doc := askFree(g, takeToken(t, g, ip2), "text-8gb", ip2); code != 503 || errCode(doc) != "free_busy" {
			t.Errorf("a second question while one runs: %d %v", code, doc)
		}
		close(stub.release)
		if code := <-done; code != 200 {
			t.Errorf("the first question: %d", code)
		}
	})
	t.Run("trial_tokens_exhausted", func(t *testing.T) {
		g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_TOKENS_IP": "1"})
		takeToken(t, g, ip)
		code, doc := serveFree(g, "GET", "/v1/free/challenge", "", ip, nil)
		if code != 200 {
			t.Fatalf("the challenge: %d %v", code, doc)
		}
		ch := doc["challenge"].(string)
		code, doc = serveFree(g, "POST", "/v1/free/token", `{"challenge":"`+ch+`","nonce":"`+solve(t, ch, 8)+`"}`, ip, nil)
		if code != 429 || errCode(doc) != "trial_tokens_exhausted" {
			t.Errorf("%d %v", code, doc)
		}
	})
	t.Run("invalid_proof", func(t *testing.T) {
		g, _ := freeGateway(t, nil)
		_, doc := serveFree(g, "GET", "/v1/free/challenge", "", ip, nil)
		ch := doc["challenge"].(string)
		for _, body := range []string{`{"challenge":"` + ch + `","nonce":"` + unsolve(ch, 8) + `"}`, `{"challenge":"` + ch + `"}`, `[]`,
			`{"challenge":"` + ch + `","nonce":"` + strings.Repeat("1", 5000) + `"}`} {
			if code, doc := serveFree(g, "POST", "/v1/free/token", body, ip, nil); code != 400 || errCode(doc) != "invalid_proof" {
				t.Errorf("%.60s: %d %v", body, code, doc)
			}
		}
	})
	t.Run("challenge_expired", func(t *testing.T) {
		g, _ := freeGateway(t, nil)
		_, doc := serveFree(g, "GET", "/v1/free/challenge", "", ip, nil)
		ch := doc["challenge"].(string)
		nonce := solve(t, ch, 8)
		later := time.Now().Add(challengeTTL + time.Minute)
		g.trial.now = func() time.Time { return later }
		if code, doc := serveFree(g, "POST", "/v1/free/token", `{"challenge":"`+ch+`","nonce":"`+nonce+`"}`, ip, nil); code != 400 ||
			errCode(doc) != "challenge_expired" {
			t.Errorf("%d %v", code, doc)
		}
	})
	t.Run("upstream_error spends what was broadcast", func(t *testing.T) {
		g, stub := freeGateway(t, nil)
		stub.err = errors.New("settle failed")
		stub.recs = []txRecord{{sub: "open-job", class: txIncludedOK, fee: 612}, {sub: "settle-semantic", class: txUnknown, fee: -1}}
		tok := takeToken(t, g, ip)
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 502 || errCode(doc) != "upstream_error" {
			t.Errorf("%d %v", code, doc)
		}
		spent, _, held, _ := g.quota.budgetState()
		if spent != 1_000+600*4 || held != 0 {
			t.Errorf("an unknown settlement spent %d (held %d), want the reservation 3400", spent, held)
		}
	})
	t.Run("quota_unavailable", func(t *testing.T) {
		g, _ := freeGateway(t, nil)
		tok := takeToken(t, g, ip)
		g.quota.file = filepath.Join(t.TempDir(), "missing-dir", "quota.json")
		if code, doc := askFree(g, tok, "text-8gb", ip); code != 503 || errCode(doc) != "quota_unavailable" {
			t.Errorf("%d %v", code, doc)
		}
	})
}

func TestFreeBudgetTrustedProxy(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "192.0.2.1"})
	for _, c := range []struct{ remote, xff, want string }{
		{"192.0.2.1:5000", "198.51.100.1, 203.0.113.9", "203.0.113.9"},
		{"192.0.2.2:5000", "203.0.113.9", "192.0.2.2"},
		{"192.0.2.1:5000", "", "192.0.2.1"},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.remote
		if c.xff != "" {
			req.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := g.clientIP(req); got != c.want {
			t.Errorf("peer %s with X-Forwarded-For %q counts as %q, want %q", c.remote, c.xff, got, c.want)
		}
	}
	if _, err := loadConfig(envReader(map[string]string{"DENDRA_TRUSTED_PROXY": "proxy.example"})); err == nil {
		t.Error("a trusted proxy that is not an address is accepted")
	}
}

func TestCheckFreeBudget(t *testing.T) {
	base := func() *config {
		return &config{freeTier: true, freeBudget: true, freeUdndrDay: 100_000, freeMaxFee: 20_000, quotaFile: "/q.json",
			freeTokIP: 100_000, outAllow: 32, freeMaxInflight: 8, freeMaxInflightIP: 2, gasReserve: 600,
			gasPriceRaw: "0.0025udndr", powBits: 20, trialPerBucket: 20, trialPerNet48: 100,
			keysPerBucket: 3, keysPerNet48: 15, publicEnv: "1"}
	}
	if msg := checkFreeBudget(base()); msg != "" {
		t.Fatalf("a sound configuration is refused: %s", msg)
	}
	for name, change := range map[string]func(*config){
		"the free tier off":               func(c *config) { c.freeTier = false },
		"no day budget":                   func(c *config) { c.freeUdndrDay = 0 },
		"no cap on a question":            func(c *config) { c.freeMaxFee = 0 },
		"a question above the day":        func(c *config) { c.freeMaxFee = 100_001 },
		"no quota file":                   func(c *config) { c.quotaFile = "" },
		"no token quota":                  func(c *config) { c.freeTokIP = 0 },
		"no output allowance":             func(c *config) { c.outAllow = 0 },
		"no in-flight cap":                func(c *config) { c.freeMaxInflight = 0 },
		"a per-address cap above the cap": func(c *config) { c.freeMaxInflightIP = 9 },
		// A gas price without a reserve is refused in every mode, by checkBoot itself
		// (opening_test.go::TestOpeningReserveRequiredWithAPrice).
		"a reserve below -1":                func(c *config) { c.gasReserve = -2 },
		"too few bits":                      func(c *config) { c.powBits = 7 },
		"too many bits":                     func(c *config) { c.powBits = 33 },
		"a public tier under 16 bits":       func(c *config) { c.powBits = 15 },
		"an unreadable public flag, 8 bits": func(c *config) { c.publicEnv, c.powBits = "maybe", 8 },
		"no trial token per address":        func(c *config) { c.trialPerBucket = 0 },
		"a /48 under one address":           func(c *config) { c.trialPerNet48 = 19 },
		"negative API key cap per address":  func(c *config) { c.keysPerBucket = -1 },
		"negative API key cap per /48":      func(c *config) { c.keysPerNet48 = -1 },
	} {
		c := base()
		change(c)
		if checkFreeBudget(c) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
	c := base()
	c.publicEnv, c.powBits, c.host = "0", 8, "127.0.0.1"
	if msg := checkFreeBudget(c); msg != "" {
		t.Errorf("a private tier at 8 bits is refused: %s", msg)
	}
	// An armed budget on a non-local bind is public, declared or not (security review S7).
	c.host = "0.0.0.0"
	if checkFreeBudget(c) == "" {
		t.Error("a non-local budget not declared public is accepted at 8 bits")
	}
	if _, err := loadConfig(envReader(map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": "10"})); err == nil {
		t.Error("a cap on a budget that is off is accepted")
	}
}

// TestBootFreeBudgetRefusals: a free tier a non-local client reaches on a chain other than the
// testnet refuses to start without the budget; with it, a chain without a gas price refuses.
func TestBootFreeBudgetRefusals(t *testing.T) {
	boot := func(env map[string]string, chainID string) (int, string) {
		env["DENDRA_FREE_TIER"], env["DENDRA_CHAIN_READ"], env["DENDRA_GW_HOST"] = "1", "cli", "0.0.0.0"
		cfg, err := loadConfig(envReader(env))
		if err != nil {
			t.Fatal(err)
		}
		g := newGateway(cfg, func(string, ...any) {})
		g.jobs.(*networkJobs).chain.chainIDv = chainID
		return bootFreeBudget(cfg, g, func(string, ...any) {})
	}
	if code, msg := boot(map[string]string{}, "dendra-mainnet"); code != 2 || !strings.Contains(msg, "needs the free budget") {
		t.Errorf("no budget on the mainnet: %d %s", code, msg)
	}
	if code, msg := boot(map[string]string{}, gasTestnetChainID); code != 0 {
		t.Errorf("no budget on the testnet: %d %s", code, msg)
	}
	armed := func() map[string]string {
		return map[string]string{"DENDRA_FREE_UDNDR_DAY": "100000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000",
			"DENDRA_QUOTA_FILE": filepath.Join(t.TempDir(), "q.json")}
	}
	if code, msg := boot(armed(), "dendra-mainnet"); code != 2 || !strings.Contains(msg, gasPriceEnv) {
		t.Errorf("the budget on the mainnet without a gas price: %d %s", code, msg)
	}
}

func TestQuotaFileHeldOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.json")
	if err := holdQuotaFile(path); err != nil {
		t.Fatal(err)
	}
	if err := holdQuotaFile(path); err == nil {
		t.Error("a second gateway holds the same ledger")
	}
}
