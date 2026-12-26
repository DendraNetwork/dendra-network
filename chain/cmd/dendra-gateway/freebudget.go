package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The free budget's configuration, startup guards and credential routes.

// loadFreeBudget reads the free budget's variables. DENDRA_FREE_UDNDR_DAY arms it; the two caps
// on money have no default, and a value that is set and unreadable is a refusal.
func loadFreeBudget(c *config, env func(string) string) error {
	var err error
	c.gasPriceRaw = strings.TrimSpace(env(gasPriceEnv))
	c.freeBudget = strings.TrimSpace(env("DENDRA_FREE_UDNDR_DAY")) != ""
	if c.freeUdndrDay, err = envInt(env, "DENDRA_FREE_UDNDR_DAY", 0); err != nil {
		return err
	}
	if c.freeMaxFee, err = envInt(env, "DENDRA_FREE_MAX_FEE_UDNDR", 0); err != nil {
		return err
	}
	if !c.freeBudget && strings.TrimSpace(env("DENDRA_FREE_MAX_FEE_UDNDR")) != "" {
		return fmt.Errorf("DENDRA_FREE_MAX_FEE_UDNDR is set without DENDRA_FREE_UDNDR_DAY: a cap on a budget that is off")
	}
	if c.freeMaxInflight, err = intFromEnv(env, "DENDRA_FREE_MAX_INFLIGHT", 8); err != nil {
		return err
	}
	if c.freeMaxInflightIP, err = intFromEnv(env, "DENDRA_FREE_MAX_INFLIGHT_IP", 2); err != nil {
		return err
	}
	if c.gasReserve, err = envInt(env, "DENDRA_GAS_RESERVE_UDNDR", -1); err != nil {
		return err
	}
	if c.powBits, err = intFromEnv(env, "DENDRA_FREE_POW_BITS", 20); err != nil {
		return err
	}
	if c.trialPerBucket, err = envInt(env, "DENDRA_FREE_TOKENS_IP", 20); err != nil {
		return err
	}
	if c.trialPerNet48, err = envInt(env, "DENDRA_FREE_TOKENS_NET48", 100); err != nil {
		return err
	}
	if c.freeBudget {
		for _, cap := range []struct {
			name  string
			value *int64
		}{{"DENDRA_FREE_KEYS_IP", &c.keysPerBucket}, {"DENDRA_FREE_KEYS_NET48", &c.keysPerNet48}} {
			if strings.TrimSpace(env(cap.name)) == "" {
				continue
			}
			*cap.value, err = envInt(env, cap.name, 0)
			if err != nil {
				return err
			}
			if *cap.value < 1 {
				return fmt.Errorf("%s must be a positive whole number", cap.name)
			}
		}
	}
	// docs/ECONOMIE-MAINNET.md section 10: 100 000 tokens a day per account on the free chat.
	if c.freeBudget && strings.TrimSpace(env("DENDRA_FREE_TOK_IP")) == "" {
		c.freeTokIP = 100_000
	}
	if raw := strings.TrimSpace(env("DENDRA_TRUSTED_PROXY")); raw != "" {
		if !strings.Contains(raw, "/") {
			if ip := net.ParseIP(raw); ip != nil && ip.To4() != nil {
				raw += "/32"
			} else {
				raw += "/128"
			}
		}
		_, cidr, perr := net.ParseCIDR(raw)
		if perr != nil {
			return fmt.Errorf("DENDRA_TRUSTED_PROXY=%q is not an address or a network prefix", raw)
		}
		c.trustedProxy = cidr
	}
	return nil
}

// freePublic says whether the free tier is public: declared so (DENDRA_PUBLIC, an unreadable value
// counting as public), or an armed budget on a non-local bind, which spends the network's money
// for whoever reaches it, declared or not (security review S7).
func freePublic(c *config) bool {
	public, err := securityFlag(c.publicEnv, "DENDRA_PUBLIC")
	return err != nil || public || (c.freeBudget && !listensLocally(c.host))
}

// singleAddress says whether a parsed DENDRA_TRUSTED_PROXY is one address (a /32 or a /128).
func singleAddress(n *net.IPNet) bool {
	ones, bits := n.Mask.Size()
	return bits > 0 && ones == bits
}

// checkFreeBudget is the guard of an armed budget, on the configuration alone: "" when it holds.
func checkFreeBudget(c *config) string {
	switch {
	case !c.freeTier:
		return "DENDRA_FREE_UDNDR_DAY is set but the free tier is off (DENDRA_FREE_TIER=0)."
	case c.freeUdndrDay <= 0:
		return "DENDRA_FREE_UDNDR_DAY must be a whole number of udndr above zero."
	case c.freeMaxFee <= 0:
		return "DENDRA_FREE_MAX_FEE_UDNDR (the most one free question may escrow) is required, above zero, with the free budget."
	case c.freeMaxFee > c.freeUdndrDay:
		return "DENDRA_FREE_MAX_FEE_UDNDR is above DENDRA_FREE_UDNDR_DAY: one question would outspend the day."
	case c.quotaFile == "":
		return "the free budget needs DENDRA_QUOTA_FILE: a ledger held in memory would reopen the day's budget at every restart."
	case c.freeTokIP <= 0:
		return "DENDRA_FREE_TOK_IP must be above zero with the free budget."
	case c.outAllow <= 0:
		return "DENDRA_OUT_ALLOW must be above zero with the free budget."
	case c.freeMaxInflight < 1 || c.freeMaxInflightIP < 1 || c.freeMaxInflightIP > c.freeMaxInflight:
		return "DENDRA_FREE_MAX_INFLIGHT and DENDRA_FREE_MAX_INFLIGHT_IP must be at least 1, the second at most the first."
	case c.gasReserve < -1:
		return "DENDRA_GAS_RESERVE_UDNDR must be a whole number of udndr."
	case c.trustProxy && c.trustedProxy == nil:
		// Behind DENDRA_TRUST_PROXY=1 the client's address is the last X-Forwarded-For entry: without
		// the proxy named, any peer that reaches the port writes it and picks its own quota bucket
		// (G156 s2; the second review measured 5 tokens for a cap of 1).
		return "DENDRA_TRUST_PROXY=1 with the free budget needs DENDRA_TRUSTED_PROXY (the address of the proxy " +
			"in front): without it any peer that reaches the port chooses its own quota bucket by writing X-Forwarded-For."
	case c.trustProxy && !singleAddress(c.trustedProxy):
		// A range trusts every peer in it (security review S-1): 0.0.0.0/0 reopens the hole whole,
		// a docker network's /16 lets every container on it choose its bucket.
		return "DENDRA_TRUSTED_PROXY=" + c.trustedProxy.String() + " is a range: with the free budget it names one " +
			"address, the proxy's, or every peer in the range chooses its own quota bucket by writing X-Forwarded-For."
	case c.powBits < 8 || c.powBits > 32:
		return "DENDRA_FREE_POW_BITS must be between 8 and 32."
	case freePublic(c) && c.powBits < 16:
		return "a public free tier needs DENDRA_FREE_POW_BITS of 16 or more."
	case c.trialPerBucket < 1 || c.trialPerNet48 < c.trialPerBucket:
		return "DENDRA_FREE_TOKENS_IP must be at least 1 and DENDRA_FREE_TOKENS_NET48 at least DENDRA_FREE_TOKENS_IP."
	case c.keysPerBucket < 0 || c.keysPerNet48 < 0:
		return "DENDRA_FREE_KEYS_IP and DENDRA_FREE_KEYS_NET48 must be positive when set."
	}
	return ""
}

// bootFreeBudget runs the start-up checks that read the chain or the disk. A free tier that a
// non-local client reaches is a budget off the running testnet: without the budget it refuses to
// start. With the budget: the chain id is known, the gas price holds for it, the paying key's
// address is read, and the quota file is held by this process alone.
func bootFreeBudget(c *config, g *gateway, logf func(string, ...any)) (int, string) {
	if c.gasReserve < 0 {
		c.gasReserve = 0
	}
	jobs, isNet := g.jobs.(*networkJobs)
	nonlocal := !listensLocally(c.host)
	if !c.freeBudget {
		// The quota file is held whenever the free tier keeps one, armed or not: an unarmed
		// gateway on the budget's file would otherwise write its own empty ledger over it
		// (money review A3).
		if c.freeTier && c.quotaFile != "" {
			if err := holdQuotaFile(c.quotaFile); err != nil {
				return 2, "[gateway] refused: " + err.Error()
			}
		}
		if !nonlocal || !c.freeTier || !isNet {
			return 0, ""
		}
		chainID, err := jobs.chain.chainID()
		if err != nil {
			return 2, "[gateway] refused: a free tier on a non-local bind needs the chain id: " + err.Error()
		}
		if chainID != gasTestnetChainID {
			return 2, fmt.Sprintf("[gateway] refused: a free tier on a non-local bind of chain %q needs the free budget "+
				"(DENDRA_FREE_UDNDR_DAY and DENDRA_FREE_MAX_FEE_UDNDR): without it nothing bounds what it spends.", chainID)
		}
		return 0, ""
	}
	if !isNet {
		return 2, "[gateway] refused: the free budget needs the network engine."
	}
	chainID, err := jobs.chain.chainID()
	if err != nil {
		return 2, "[gateway] refused: the free budget needs the chain id: " + err.Error()
	}
	if _, err := gasPrice(chainID, c.gasPriceRaw); err != nil {
		return 2, "[gateway] refused: " + err.Error()
	}
	addr, err := keyAddress(c, c.subsidyClient)
	if err != nil {
		return 2, "[gateway] refused: the free budget needs the paying key's address: " + err.Error()
	}
	g.gwAddr = addr
	if err := holdQuotaFile(c.quotaFile); err != nil {
		return 2, "[gateway] refused: " + err.Error()
	}
	if g.trial == nil {
		return 2, "[gateway] refused: the trial tokens cannot be sealed."
	}
	logf("free budget: %d udndr a day, at most %d udndr a question, %d paid tokens a day per bucket, key %s (%s), gas %q, "+
		"gas reserve %d udndr per transaction", c.freeUdndrDay, c.freeMaxFee, c.freeTokIP, c.subsidyClient, addr,
		c.gasPriceRaw, c.gasReserve)
	return 0, ""
}

// trialToken is the trial token a request carries: the bearer when it is one, else the
// X-Dendra-Trial header.
func trialToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer "+trialTokenPrefix) {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return strings.TrimSpace(r.Header.Get("X-Dendra-Trial"))
}

// freeError writes one refusal of the free routes in the gateway's error shape.
func (g *gateway) freeError(w http.ResponseWriter, status int, code, msg string) {
	g.writeJSON(w, status, map[string]any{"error": freeErrorDetails(status, code, msg)})
}

func freeErrorDetails(status int, code, msg string) map[string]any {
	typ := "invalid_request_error"
	switch status {
	case 429:
		typ = "insufficient_quota"
	case 503:
		typ = "upstream_unavailable"
	case 401:
		typ = "authentication_error"
	}
	return map[string]any{"message": msg, "type": typ, "code": code, "param": nil}
}

// handleFree reports whether it served a route of the free budget.
func (g *gateway) handleFree(w http.ResponseWriter, r *http.Request, p string) bool {
	if !g.cfg.freeBudget {
		return false
	}
	switch {
	case r.Method == "GET" && p == "/v1/free/challenge":
		if g.trial == nil {
			g.freeError(w, 503, "free_budget_empty", "[Free tier] the free tier is not available now.")
			return true
		}
		ch, err := g.trial.challenge()
		if err != nil {
			g.freeError(w, 503, "free_busy", "[Free tier] no challenge can be drawn now (please retry).")
			return true
		}
		g.writeJSON(w, 200, map[string]any{"challenge": ch, "bits": g.trial.bits, "algorithm": "sha256-leading-zero-bits",
			"expires_in": int(challengeTTL / time.Second)})
		return true
	case r.Method == "POST" && (p == "/v1/free/token" || p == "/v1/free/key"):
		g.handleFreeCredential(w, r, p == "/v1/free/key")
		return true
	case r.Method == "POST" && p == resumePath:
		g.handleResume(w, r)
		return true
	case r.Method == "GET" && p == "/v1/free/status":
		g.writeJSON(w, 200, g.freeStatus())
		return true
	}
	return false
}

func (g *gateway) handleFreeCredential(w http.ResponseWriter, r *http.Request, longKey bool) {
	var seal []byte
	if longKey {
		var err error
		seal, err = readFreeKeySeal(g.freeKeySeal)
		if err != nil || g.cfg.keysPerBucket < 1 || g.cfg.keysPerNet48 < 1 {
			g.freeError(w, 503, "free_key_unavailable", "[Free tier] free API keys are unavailable right now.")
			return
		}
	}
	if g.trial == nil {
		g.freeError(w, 503, "free_budget_empty", "[Free tier] the free tier is not available now.")
		return
	}
	if !isJSONBody(r.Header.Get("Content-Type")) {
		g.writeJSON(w, 415, map[string]any{"error": "unsupported media type: send Content-Type: application/json"})
		return
	}
	// Under guardBody's deadline (handler.go): a proof never ended is answered, and closed.
	body, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(body) > 4096 {
		g.freeError(w, 400, "invalid_proof", "the proof is not well formed")
		return
	}
	if r.ContentLength >= 0 && int64(len(body)) == r.ContentLength {
		bodyRead(w)
	}
	var req struct {
		Challenge *string `json:"challenge"`
		Nonce     *string `json:"nonce"`
	}
	if json.Unmarshal(body, &req) != nil || req.Challenge == nil || req.Nonce == nil {
		g.freeError(w, 400, "invalid_proof", "the proof is not well formed")
		return
	}
	bucket, net48 := addressBucket(g.clientIP(r))
	bucketPrefix, networkPrefix := "b:", "n:"
	bucketCap, networkCap := g.cfg.trialPerBucket, g.cfg.trialPerNet48
	exhausted, exhaustMessage := "trial_tokens_exhausted",
		"[Free tier] this address has asked for all its trial tokens of the day; they reopen at 00:00 UTC."
	if longKey {
		bucketPrefix, networkPrefix = "kb:", "kn:"
		bucketCap, networkCap = g.cfg.keysPerBucket, g.cfg.keysPerNet48
		exhausted, exhaustMessage = "free_keys_exhausted",
			"[Free tier] this address has asked for all its free API keys of the day. The limit resets at 00:00 UTC."
	}
	keys, caps := []string{bucketPrefix + g.quota.privateKey(bucket)}, []int64{bucketCap}
	if net48 != "" {
		keys, caps = append(keys, networkPrefix+g.quota.privateKey(net48)), append(caps, networkCap)
	}
	// An address at the end of its tokens spends no challenge: otherwise its refused proofs
	// would fill the set of spent challenges for everyone (security review S1).
	if !g.quota.canIssue(keys, caps) {
		g.freeError(w, 429, exhausted, exhaustMessage)
		return
	}
	if err := g.trial.redeem(*req.Challenge, *req.Nonce); err != nil {
		pe, _ := err.(*proofError)
		status := 400
		if pe != nil && pe.code == "free_busy" {
			status = 503
		}
		code := "invalid_proof"
		if pe != nil {
			code = pe.code
		}
		g.freeError(w, status, code, err.Error())
		return
	}
	if !g.quota.issue(keys, caps) {
		g.freeError(w, 429, exhausted, exhaustMessage)
		return
	}
	if longKey {
		key, exp, err := mintFreeKey(seal, g.trial.now())
		if err != nil {
			g.freeError(w, 503, "free_key_unavailable", "[Free tier] no free API key can be sealed now (please retry).")
			return
		}
		g.writeJSON(w, 200, map[string]any{"key": key, "expires_at": exp.Format(time.RFC3339)})
		return
	}
	tok, exp, err := g.trial.token()
	if err != nil {
		g.freeError(w, 503, "free_busy", "[Free tier] no token can be sealed now (please retry).")
		return
	}
	g.writeJSON(w, 200, map[string]any{"token": tok, "expires_at": exp.Format(time.RFC3339)})
}

// bodySlots bounds the free requests whose body is being read, per key (address bucket, /48,
// token) and in all: a trial token is not tied to an address, so without the bound one token
// would make the gateway hold a body per connection opened (security review S3), and without the
// token's and the /48's own bounds one token from many buckets held them all (security review R1).
type bodySlots struct {
	mu    sync.Mutex
	total int
	held  map[string]int
}

// take holds one slot under every key, keys[i] at most caps[i], or none.
func (s *bodySlots) take(keys []string, caps []int, all int) bool {
	if s == nil || len(keys) != len(caps) {
		return false // a gateway not built by newGateway reads no free body
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[string]int{}
	}
	if s.total >= all {
		return false
	}
	for i, k := range keys {
		if s.held[k] >= caps[i] {
			return false
		}
	}
	s.total++
	for _, k := range keys {
		s.held[k]++
	}
	return true
}

// bodyKeys are the slots of the address a request comes from: its bucket and its /48.
func (g *gateway) bodyKeys(r *http.Request) (keys []string, caps []int) {
	bucket, net48 := addressBucket(g.clientIP(r))
	keys, caps = []string{"b:" + bucket}, []int{g.cfg.freeMaxInflightIP}
	if net48 != "" {
		keys, caps = append(keys, "n:"+net48), append(caps, 2*g.cfg.freeMaxInflightIP)
	}
	return keys, caps
}

func (s *bodySlots) give(keys []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total > 0 {
		s.total--
	}
	for _, k := range keys {
		if s.held[k]--; s.held[k] <= 0 {
			delete(s.held, k)
		}
	}
}

// statusCache keeps the balance the public status read, for statusTTL: the route is open to
// anyone, and every call must not become a read of the node.
type statusCache struct {
	mu  sync.Mutex
	at  time.Time
	bal int64
	ok  bool
}

const statusTTL = 30 * time.Second

func (g *gateway) cachedBalance() (int64, bool) {
	g.status.mu.Lock()
	defer g.status.mu.Unlock()
	if !g.status.at.IsZero() && time.Since(g.status.at) < statusTTL {
		return g.status.bal, g.status.ok
	}
	bal, ok := int64(0), false
	if engine, isPriced := g.jobs.(pricedRunner); isPriced && g.gwAddr != "" {
		if b, err := engine.balanceUdndr(g.gwAddr); err == nil {
			bal, ok = b, true
		}
	}
	g.status.at, g.status.bal, g.status.ok = time.Now(), bal, ok
	if ok && bal/3 < g.cfg.freeUdndrDay {
		g.logf("free budget: the balance of %s (%d udndr) is under three days of budget", g.cfg.subsidyClient, bal)
	}
	return bal, ok
}

// minimumFreeReservation prices the smallest request the handler accepts.
func (g *gateway) minimumFreeReservation(engine pricedRunner) (int64, bool) {
	enforced, err := engine.registryEnforced()
	if err != nil {
		return 0, false
	}
	input := promptTokens(messagesToPrompt(nil))
	const output = 1
	if !enforced {
		fee, ok := g.legacyFreeFee(input, output)
		if !ok || fee > g.cfg.freeMaxFee {
			return 0, false
		}
		return g.freeReservation(fee)
	}
	models, err := engine.workModelInfo()
	if err != nil {
		return 0, false
	}
	var least int64
	for _, model := range models {
		if model.id == "" || model.id == modelID {
			continue
		}
		fee, ok := questionFee(input, output, model)
		if ok && fee <= g.cfg.freeMaxFee && (least == 0 || fee < least) {
			least = fee
		}
	}
	if least == 0 {
		return 0, false
	}
	return g.freeReservation(least)
}

// freeStatus reports whether the shared budget can reserve a trial request.
func (g *gateway) freeStatus() map[string]any {
	spent, todayHeld, held, holdUntil := g.quota.budgetState()
	reopensAt := nextUTCMidnight(time.Now())
	bal, readable := g.cachedBalance()
	reason := "free_budget_empty"
	if !holdUntil.IsZero() {
		reason = "quota_exhausted"
		reopensAt = holdUntil
	} else if engine, ok := g.jobs.(pricedRunner); ok && readable && g.trial != nil {
		reservation, priced := g.minimumFreeReservation(engine)
		switch {
		case !priced:
			reason = "models_unavailable"
		case quotaSumExceeds(satAdd(spent, todayHeld), reservation, g.cfg.freeUdndrDay):
			reason = "free_budget_daily"
		case quotaSumExceeds(held, reservation, bal):
			reason = "free_budget_empty"
		case g.trial.spentFull():
			reason = "free_busy"
		default:
			reason = ""
		}
	}
	low := !readable || bal/3 < g.cfg.freeUdndrDay
	return map[string]any{
		"open":       reason == "",
		"reason":     reason,
		"reopens_at": reopensAt.Format(time.RFC3339),
		"budget_low": low,
	}
}

// freeOpeningUnproven says that a free opening may have made its escrow: unlike a refusal at CheckTx,
// it is never sent again, since a later refusal would prove nothing about this one.
func (c *chainClient) freeOpeningUnproven(sub string, doc *txDoc) bool {
	return c.cfg.freeBudget && sub == "open-job" && (doc == nil || doc.code == nil || *doc.code == 0 || doc.height != 0)
}
