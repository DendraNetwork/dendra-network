// Command dendra-gateway routes chat completions to a committee of miners.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/contentfloor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/credfile"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

const modelID = "dendra-network"

// The host Compose files allow an extra ten seconds before Docker sends SIGKILL.
const shutdownGrace = 180 * time.Second

// config is the whole configuration, read once. A value the process cannot read (a port that
// is not a number) is a start-up refusal, never a silent default.
type config struct {
	sealedMode             string
	sealed                 *sealedChat
	dayBudget, totalBudget int64

	workloadFloor  int64
	workloadGate   bool
	ipSalt         []byte
	relay          string
	port           int
	host           string
	fee            int64
	reward         int64
	timeout        int
	timeoutSet     bool // the operator set DENDRA_TIMEOUT: nothing waits longer for an answer
	apiKey         string
	maxBody        int64
	maxMessages    int
	maxPromptChars int
	quotaFile      string
	trustProxy     bool
	sealPad        bool // pad each sealed prompt to the fixed ladder of sizes (DENDRA_SEAL_PAD)

	dynPricing   bool
	baseFee      int64
	perToken     int64
	outAllow     int64
	paidOutAllow int64

	freeTier      bool
	subsidyClient string
	paidClient    string
	freeTokDay    int64
	freeTokIP     int64

	corsOrigin string
	exposeMeta bool
	proofURL   string

	publicEnv         string
	chainIDEnv        string
	node              string
	keyringDir        string
	homeDir           string
	chainRead         string // "rest" or "cli"
	requireOnchainPub bool
	signKey           string
	relayToken        string

	guardModel        string
	guardEndpoint     string
	guardTimeoutS     float64
	guardFail         bool
	guardMaxChars     int
	screenOutput      bool
	refusalLog        string
	filterUnavailable bool

	committeeK int

	// The free budget (ledger.go), armed by DENDRA_FREE_UDNDR_DAY. No cap on money has a default.
	gasPriceRaw       string
	freeBudget        bool
	freeUdndrDay      int64
	freeMaxFee        int64
	freeMaxInflight   int
	freeMaxInflightIP int
	gasReserve        int64
	powBits           int
	trialPerBucket    int64
	trialPerNet48     int64
	keysPerBucket     int64
	keysPerNet48      int64
	trustedProxy      *net.IPNet

	webSearch        string // DENDRA_WEB_SEARCH: webSearchAny, webSearchSources, or "" for off
	webSearchUnknown string // its value when it is none of the three
	webSearchModels  string // DENDRA_WEB_SEARCH_MODELS, the models that may search (search_share.go::searchModels)
	networkInfoURL   string // DENDRA_CONFIG_URL, the network file the miners read too
	webSearchCounts  string // DENDRA_WEB_SEARCH_COUNTS, the folder where the workload gateway counts its miners for the public one

	// env is the reader the overrides and the keyring path come from, so a test can name
	// its own environment.
	env func(string) string
}

// envInt reads one integer variable: def when absent or empty, an error naming the variable
// when it is set and unreadable.
func envInt(env func(string) string, name string, def int64) (int64, error) {
	raw := env(name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a whole number", name, raw)
	}
	return v, nil
}

func loadConfig(env func(string) string, lookup ...func(string) (string, bool)) (*config, error) {
	if len(lookup) != 0 {
		for _, name := range []string{"DENDRA_GW_PORT", "DENDRA_FEE", "DENDRA_REWARD", "DENDRA_TIMEOUT",
			"DENDRA_MAX_BODY", "DENDRA_MAX_MESSAGES", "DENDRA_MAX_PROMPT_CHARS", "DENDRA_BASE_FEE",
			"DENDRA_PER_TOKEN", "DENDRA_OUT_ALLOW", "DENDRA_PAID_OUT_ALLOW", "DENDRA_FREE_TOK_DAY",
			"DENDRA_FREE_TOK_IP", "DENDRA_COMMITTEE_K", "DENDRA_GUARD_TIMEOUT", "DENDRA_GUARD_MAX_CHARS"} {
			if value, ok := lookup[0](name); ok && strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("%s is empty", name)
			}
		}
	}
	withDefault := func(name, fallback string) string {
		if len(lookup) != 0 {
			if value, ok := lookup[0](name); ok {
				return value
			}
			return fallback
		}
		return orDefault(env(name), fallback)
	}
	mode := withDefault("DENDRA_SEALED_CHAT", "off")
	if mode == "" {
		return nil, fmt.Errorf("DENDRA_SEALED_CHAT is empty: unset it or use off")
	}
	c := &config{
		sealedMode:        mode,
		relay:             withDefault("DENDRA_RELAY", "http://127.0.0.1:8645"),
		host:              withDefault("DENDRA_GW_HOST", "127.0.0.1"),
		quotaFile:         env("DENDRA_QUOTA_FILE"),
		trustProxy:        env("DENDRA_TRUST_PROXY") == "1",
		sealPad:           env("DENDRA_SEAL_PAD") == "1",
		dynPricing:        withDefault("DENDRA_DYN_PRICING", "1") == "1",
		freeTier:          withDefault("DENDRA_FREE_TIER", "1") == "1",
		subsidyClient:     withDefault("DENDRA_SUBSIDY_CLIENT", "bob"),
		paidClient:        withDefault("DENDRA_CLIENT", "alice"),
		corsOrigin:        env("DENDRA_CORS_ORIGIN"),
		exposeMeta:        withDefault("DENDRA_EXPOSE_META", "1") != "0",
		proofURL:          withDefault("DENDRA_PROOF_URL", "/proof"),
		publicEnv:         env("DENDRA_PUBLIC"),
		chainIDEnv:        env("DENDRA_CHAIN_ID"),
		node:              env("DENDRA_NODE"),
		keyringDir:        env("DENDRA_KEYRING_DIR"),
		homeDir:           env("DENDRA_HOME"),
		requireOnchainPub: env("DENDRA_REQUIRE_ONCHAIN_PUB") != "0",
		signKey:           strings.TrimSpace(env("DENDRA_SIGN_KEY")),
		guardModel:        env("DENDRA_GUARD_MODEL"),
		guardEndpoint:     withDefault("OLLAMA_ENDPOINT", "http://localhost:11434"),
		guardFail:         env("DENDRA_GUARD_FAILCLOSED") == "1",
		refusalLog:        env("DENDRA_REFUSAL_LOG"),
		networkInfoURL:    strings.TrimSpace(env("DENDRA_CONFIG_URL")),
		webSearchModels:   env("DENDRA_WEB_SEARCH_MODELS"),
		webSearchCounts:   env("DENDRA_WEB_SEARCH_COUNTS"),
		env:               env,
	}
	switch raw := env("DENDRA_WEB_SEARCH"); strings.ToLower(strings.TrimSpace(raw)) {
	case webSearchAny:
		c.webSearch = webSearchAny
	case webSearchSources:
		c.webSearch = webSearchSources
	case "", "off":
	default:
		c.webSearchUnknown = raw
	}
	if err := c.loadSecrets(); err != nil {
		return nil, err
	}
	if err := c.loadLimits(); err != nil {
		return nil, err
	}
	if err := loadFreeBudget(c, env); err != nil {
		return nil, err
	}
	if err := c.loadWorkload(); err != nil {
		return nil, err
	}
	var err error
	if c.guardTimeoutS, err = floatFromEnv(env, "DENDRA_GUARD_TIMEOUT", 8); err != nil {
		return nil, err
	}
	if c.guardMaxChars, err = intFromEnv(env, "DENDRA_GUARD_MAX_CHARS", 8000); err != nil {
		return nil, err
	}
	switch mode := strings.ToLower(strings.TrimSpace(env("DENDRA_CHAIN_READ"))); mode {
	case "", "rest":
		c.chainRead = "rest"
	case "cli":
		c.chainRead = "cli"
	default:
		return nil, fmt.Errorf("DENDRA_CHAIN_READ=%q is not empty, `rest` or `cli`", mode)
	}
	// Output screening arms as soon as public exposure is declared; an unreadable flag arms
	// too: doubt arms a filter, it never disarms one.
	for _, name := range []string{"DENDRA_PUBLIC", "DENDRA_SCREEN_OUTPUT"} {
		armed, err := securityFlag(env(name), name)
		if err != nil || armed {
			c.screenOutput = true
			break
		}
	}
	if path := env("DENDRA_BLOCKLIST_FILE"); path != "" {
		_, err := os.ReadFile(path)
		c.filterUnavailable = err != nil
	}
	return c, nil
}

func (c *config) loadSecrets() error {
	env := c.env
	for _, s := range []struct {
		name string
		dst  *string
	}{{"DENDRA_API_KEY", &c.apiKey}, {"DENDRA_RELAY_TOKEN", &c.relayToken}} {
		value, set, err := credfile.Read(env, s.name)
		if err != nil {
			return err
		}
		if !set {
			value = env(s.name)
		}
		*s.dst = value
	}
	c.ipSalt = make([]byte, 32)
	if path := env("DENDRA_IP_SALT_FILE"); path != "" {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("cannot read the quota salt")
		}
		salt, err := io.ReadAll(io.LimitReader(f, 4096))
		f.Close()
		if err != nil || len(salt) < 32 {
			return fmt.Errorf("invalid quota salt")
		}
		c.ipSalt = salt
	} else {
		rand.Read(c.ipSalt)
	}
	return nil
}

func (c *config) loadLimits() error {
	env := c.env
	var err error
	if c.port, err = intFromEnv(env, "DENDRA_GW_PORT", 8651); err != nil {
		return err
	}
	var timeout, maxMessages, maxChars int64
	for _, setting := range []struct {
		name     string
		fallback int64
		dst      *int64
	}{
		{"DENDRA_FEE", 4500, &c.fee},
		{"DENDRA_REWARD", 1500, &c.reward},
		{"DENDRA_TIMEOUT", 240, &timeout},
		{"DENDRA_MAX_BODY", 256 * 1024, &c.maxBody},
		{"DENDRA_MAX_MESSAGES", 64, &maxMessages},
		{"DENDRA_MAX_PROMPT_CHARS", 48000, &maxChars},
		{"DENDRA_BASE_FEE", 500, &c.baseFee},
		{"DENDRA_PER_TOKEN", 10, &c.perToken},
		{"DENDRA_OUT_ALLOW", 2048, &c.outAllow},
		{"DENDRA_PAID_OUT_ALLOW", 8192, &c.paidOutAllow},
		{"DENDRA_FREE_TOK_DAY", 500000, &c.freeTokDay},
		{"DENDRA_FREE_TOK_IP", 50000, &c.freeTokIP},
	} {
		*setting.dst, err = envInt(env, setting.name, setting.fallback)
		if err != nil {
			return err
		}
	}
	c.timeout, c.timeoutSet = int(timeout), env("DENDRA_TIMEOUT") != ""
	c.maxMessages, c.maxPromptChars = int(maxMessages), int(maxChars)
	c.committeeK, err = intFromEnv(env, "DENDRA_COMMITTEE_K", 3)
	return err
}

func (c *config) loadWorkload() error {
	env := c.env
	switch env("DENDRA_WORKLOAD_GATE") {
	case "", "0":
		return nil
	case "1":
	default:
		return fmt.Errorf("invalid DENDRA_WORKLOAD_GATE")
	}
	var err error
	if !net.ParseIP(c.host).IsLoopback() || c.apiKey == "" || c.freeTier || c.freeBudget || c.dynPricing || c.fee <= 0 || c.gasReserve <= 0 {
		return fmt.Errorf("private workload requires authenticated loopback, paid flat pricing and bounded gas")
	}
	if price, err := gasPrice("workload", c.gasPriceRaw); err != nil || price == "" {
		return fmt.Errorf("private workload requires priced gas and opening simulation")
	}
	c.dayBudget, err = envInt(env, "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR", 0)
	if err != nil || c.dayBudget < 1 || c.dayBudget > workloadbudget.DailyLimit {
		return fmt.Errorf("invalid workload daily limit")
	}
	c.totalBudget, err = envInt(env, "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR", 0)
	if err != nil || c.totalBudget < 1 || c.totalBudget > workloadbudget.LifetimeLimit {
		return fmt.Errorf("invalid workload lifetime limit")
	}
	c.workloadFloor, err = envInt(env, "DENDRA_WORKLOAD_FLOOR_UDNDR", 0)
	if err != nil || c.workloadFloor < workloadbudget.MinimumFloor {
		return fmt.Errorf("invalid workload balance floor")
	}
	c.paidOutAllow, err = envInt(env, "DENDRA_WORKLOAD_MAX_TOKENS", 256)
	if err != nil || c.paidOutAllow < workloadbudget.MinOutputTokens || c.paidOutAllow > workloadbudget.MaxOutputTokens {
		return fmt.Errorf("invalid workload output limit")
	}
	c.workloadGate = true
	return nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func intFromEnv(env func(string) string, name string, def int) (int, error) {
	v, err := envInt(env, name, int64(def))
	return int(v), err
}

func floatFromEnv(env func(string) string, name string, def float64) (float64, error) {
	raw := env(name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a number", name, raw)
	}
	return v, nil
}

// weakKeys are the keys a public gateway refuses to boot with: a default or too short a key
// would leave authentication as an unlocked door.
var weakKeys = map[string]bool{
	"dendra": true, "changeme": true, "change-me": true, "test": true, "default": true,
	"password": true, "secret": true, "admin": true, "key": true,
}

// checkBoot runs the start-up guards, in the order the prototype runs them, and returns the
// exit code and the message of the refusal, or 0. The message names what must be set: a
// silent refusal gets worked around by disarming the guard.
func checkBoot(c *config) (int, string) {
	if c.sealedMode != "" && c.sealedMode != "off" {
		if msg := c.checkSealedChat(); msg != "" {
			return 2, msg
		}
	}
	if c.filterUnavailable {
		get := c.env
		if get == nil {
			get = func(string) string { return "" }
		}
		if get("DENDRA_REQUIRE_FILTER") == "1" {
			return 1, "[gateway] refused: DENDRA_REQUIRE_FILTER=1 and content_filter is unavailable."
		}
		if !listensLocally(c.host) && get("DENDRA_ALLOW_NO_FILTER") != "1" {
			return 1, "[gateway] refusing to start: content_filter is unavailable on a non-local bind; DENDRA_ALLOW_NO_FILTER=1 is required."
		}
		// A public free budget pays for every question: no bypass of the filter (security review S7).
		if c.freeBudget && freePublic(c) {
			return 1, "[gateway] refused: the free budget is public (DENDRA_PUBLIC or a non-local bind) and content_filter " +
				"is unavailable; DENDRA_ALLOW_NO_FILTER does not apply to it."
		}
	}
	public, err := securityFlag(c.publicEnv, "DENDRA_PUBLIC")
	if err != nil {
		return 2, "[gateway] refused: " + err.Error()
	}
	nonlocal := !listensLocally(c.host)
	// (1) never a non-local endpoint without a key, even in the closed stack.
	if nonlocal && c.apiKey == "" {
		return 2, fmt.Sprintf("[gateway] refused: non-local bind (%s) without DENDRA_API_KEY. "+
			"Set a key (DENDRA_API_KEY=...) or bind 127.0.0.1.", c.host)
	}
	// (2) an explicit public exposure requires a strong key; this covers the reverse proxy and
	// the port mapping, where the bind inside the container stays on loopback.
	if public {
		if c.apiKey == "" {
			return 2, "[gateway] refused: DENDRA_PUBLIC=1 without DENDRA_API_KEY."
		}
		if weakKeys[strings.ToLower(strings.TrimSpace(c.apiKey))] {
			return 2, "[gateway] refused: DENDRA_PUBLIC=1 with a weak or default key. " +
				"Set a real DENDRA_API_KEY (>=24 chars, e.g. `openssl rand -hex 24`)."
		}
		if runeLen(c.apiKey) < 16 {
			return 2, "[gateway] refused: DENDRA_PUBLIC=1 with a DENDRA_API_KEY that is too short (<16 chars). " +
				"Generate `openssl rand -hex 24`."
		}
		if c.filterUnavailable {
			return 2, "[gateway] refused: DENDRA_PUBLIC=1 but content_filter (the regex floor) is not importable."
		}
	}
	// (3) a free tier reachable from outside needs counters that outlive the process: held in
	// memory only, the daily cap would bound one run, not one day. The trigger is the listen
	// address, a fact rather than a declaration; loopback is left alone.
	if nonlocal && c.freeTier && c.quotaFile == "" {
		return 2, fmt.Sprintf("[gateway] refused: non-local bind (%s) with the free tier on and no "+
			"DENDRA_QUOTA_FILE. The subsidy counters would live in memory only, so every restart "+
			"would reopen the full daily allowance. Set DENDRA_QUOTA_FILE=<path on a volume>, or "+
			"bind 127.0.0.1, or run paid mode (DENDRA_FREE_TIER=0).", c.host)
	}
	// (4) a gas price means a fee, and every fee is bounded by the reserve, in paid mode as in
	// free mode (tx.go::chainClient.txFrom; G156 s12): no reserve, no start.
	if c.gasPriceRaw != "" && c.gasReserve <= 0 {
		return 2, "[gateway] refused: DENDRA_MIN_GAS_PRICES is set: DENDRA_GAS_RESERVE_UDNDR (the most one transaction " +
			"may pay in gas, measured then doubled) is required, above zero, in paid mode as in free mode."
	}
	// (5) the free budget: every cap on money is named, none is defaulted.
	if c.freeBudget {
		if msg := checkFreeBudget(c); msg != "" {
			return 2, "[gateway] refused: " + msg
		}
	}
	return 0, ""
}

// gateway is the served whole: its configuration, its quota counters, its filter, its client
// engine, and the runner the response path calls. The run field exists so a test can replace
// the whole flow, the way a bench of the prototype replaces the handler's dependency.
type gateway struct {
	payer  *chainClient
	cfg    *config
	quota  *quotaState
	filter *contentFilter
	jobs   jobRunner
	logf   func(string, ...any)
	run    func(msgs []chatMessage, model, ip, acct string) (string, outcome)

	// The free budget: the address of the key that pays (read at start), the trial tokens, and
	// the last balance /v1/free/status read (freebudget.go).
	gwAddr      string
	trial       *trialIssuer
	freeKeySeal string
	speed       *freeSpeed
	bodies      *bodySlots
	resumes     *bodySlots   // the requests that take an answer up again (resume.go)
	keeper      *replyKeeper // and the answers they find
	status      *statusCache
	settlements *settleQueue // the payments that follow a free answer (settle_queue.go)

	share  *searchShare // who can search the web (search_share.go), nil while the host lets no model search
	asking *searchAsk   // the search of the one question this gateway was copied for (search_answer.go)
}

func newGateway(c *config, logf func(string, ...any)) *gateway {
	chain := newChainClient(c, logf)
	signer := (*relaySigner)(nil)
	if c.signKey != "" {
		signer = newRelaySigner(c.signKey, c.keyringDir, c.node, c.env, logf)
	}
	g := &gateway{
		payer:  chain,
		cfg:    c,
		logf:   logf,
		bodies: &bodySlots{}, resumes: &bodySlots{}, keeper: newReplyKeeper(),
		quota: newQuotaState(c.quotaFile, c.freeTokDay, c.freeTokIP, logf),
		filter: &contentFilter{
			cfg: filterCfg{
				guardModel:    c.guardModel,
				guardEndpoint: c.guardEndpoint,
				guardTimeoutS: c.guardTimeoutS,
				guardFail:     c.guardFail,
				guardMaxChars: c.guardMaxChars,
				screenOutput:  c.screenOutput,
				refusalLog:    c.refusalLog,
				patterns:      compileBuiltinPatterns(loadBlocklistFile(c.env, logf), logf),
			},
			http: &http.Client{Timeout: time.Duration(c.guardTimeoutS * float64(time.Second))},
			logf: logf,
			env:  c.env,
		},
		jobs: &networkJobs{
			cfg:    c,
			chain:  chain,
			relay:  newRelayClient(c.relay, c.relayToken, readKitVersion(c.env)),
			signer: signer,
			logf:   logf,
		},
	}
	if !c.workloadGate { // the paid mode too: a free run before it may have left payments on disk
		g.settlements = newSettleQueue(chain, c.subsidyClient)
		g.settlements.reserve = g.reserveSettlement
		jobs := g.jobs.(*networkJobs)
		jobs.settlements, jobs.onlyAnswered = g.settlements, settleOnlyAnswered
	}
	if c.webSearchUnknown != "" {
		logf("DENDRA_WEB_SEARCH=%q is not web, sources or off: the web search is off", c.webSearchUnknown)
	}
	if c.webSearch != "" && !c.workloadGate {
		if models, wrong := searchModels(c.webSearchModels); wrong != "" {
			logf("DENDRA_WEB_SEARCH_MODELS %s: no model may search the web", wrong)
		} else {
			g.share = newSearchShare(c.webSearch, models, c.networkInfoURL, chain.webSearchDir(), logf)
			g.share.workloadDir = c.webSearchCounts
		}
	} else if c.webSearchCounts != "" && c.workloadGate { // it offers no search, and its miners say all the same what they can do
		g.share = newSearchShare(webSearchSources, nil, "", c.webSearchCounts, logf)
		g.share.forOthers = true
	}
	if g.share != nil {
		g.share.load()
		g.jobs.(*networkJobs).share = g.share
	}
	g.run = g.runDendra
	g.status = &statusCache{}
	g.quota.salt = c.ipSalt
	g.quota.budgetDay = c.freeUdndrDay
	if c.freeBudget {
		trial, err := newTrialIssuer(c.powBits)
		if err != nil {
			logf("the trial tokens cannot be sealed (%v): the free tier serves nothing", err)
		} else {
			g.trial = trial
		}
		g.speed = newFreeSpeed()
		seal, err := prepareFreeKeySeal(c)
		if err != nil {
			logf("free API key seal unavailable: %v", err)
		} else {
			g.freeKeySeal = seal
		}
		// A public free tier pays for every question: a classifier that cannot answer refuses,
		// whatever DENDRA_GUARD_FAILCLOSED says (conception.md section 6).
		if freePublic(c) {
			g.filter.cfg.guardFail = true
		}
	}
	if c.filterUnavailable {
		g.filter = nil
		logf("WARNING: content_filter unavailable; explicit bypass or loopback bind.")
	}
	return g
}

// Operator patterns keep priority over the shared floor.
func compileBuiltinPatterns(extra []compiledPattern, _ func(string, ...any)) []compiledPattern {
	for _, p := range contentfloor.Builtins {
		extra = append(extra, compiledPattern{cat: p.Category, re: p})
	}
	return extra
}

// banner prints what the operator reads while the gateway comes up: where it listens, which
// relay it hands jobs to, whether a key is required, which pricing and which tier run, and
// whether the free-tier counters survive a restart.
func banner(c *config, logf func(string, ...any), public bool) {
	if public {
		logf("moderation: deterministic regex floor only (incl. CSAM); LLM classifier permanently " +
			"disabled. Do not rely on this for legal-content compliance.")
	}
	auth := "open (local only)"
	if c.apiKey != "" {
		auth = "Bearer required"
	}
	logf("chat-completions API -> Dendra on http://%s:%d/v1   (relay %s; auth %s)", c.host, c.port, c.relay, auth)
	mode := "flat-rate"
	if c.dynPricing {
		mode = "dynamic (per-token, real output)"
	}
	if c.freeTier {
		logf("free tier active: subsidy '%s' (Reserve); pricing %s; quotas %d tokens/day, %d tokens/day/account",
			c.subsidyClient, mode, c.freeTokDay, c.freeTokIP)
		if c.quotaFile != "" {
			logf("free-tier counters persist in %s: a restart resumes today's tally, and an unreadable file "+
				"closes the tap until the daily reset.", c.quotaFile)
		} else {
			logf("free-tier counters are in memory only (no DENDRA_QUOTA_FILE): every restart resets them, so "+
				"those figures bound this run, not this day. Tolerated here because the bind is local (%s); a "+
				"non-local bind refuses to start without a quota file.", c.host)
		}
	} else {
		logf("paid mode: account '%s'; pricing %s", c.paidClient, mode)
	}
}

func main() {
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[gateway] "+format+"\n", args...)
	}
	cfg, err := loadConfig(os.Getenv, os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[gateway] refused: "+err.Error())
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "--migrate-quota" || cfg.quotaFile == "" || cfg.env("DENDRA_IP_SALT_FILE") == "" {
			logf("quota migration requires --migrate-quota, DENDRA_QUOTA_FILE and DENDRA_IP_SALT_FILE")
			os.Exit(2)
		}
		if err := holdQuotaFile(cfg.quotaFile); err != nil {
			logf("%v", err)
			os.Exit(2)
		}
		q := newQuotaState(cfg.quotaFile, cfg.freeTokDay, cfg.freeTokIP, logf)
		q.salt = cfg.ipSalt
		if _, err := q.readDoc(); err != nil {
			logf("quota migration failed: %v", err)
			os.Exit(2)
		}
		return
	}
	public, _ := securityFlag(cfg.publicEnv, "DENDRA_PUBLIC")
	if code, msg := checkBoot(cfg); code != 0 {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(code)
	}
	g := newGateway(cfg, logf)
	if code, msg := bootFreeBudget(cfg, g, logf); code != 0 {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(code)
	}
	if cfg.freeTier && cfg.quotaFile != "" {
		if cfg.env("DENDRA_IP_SALT_FILE") == "" {
			logf("a persistent quota requires DENDRA_IP_SALT_FILE")
			os.Exit(2)
		}
		if err := g.quota.load(); err != nil && !errors.Is(err, errQuotaUnreadable) {
			logf("cannot open the quota: %v", err)
			os.Exit(2)
		}
	}
	banner(cfg, logf, public)
	// The header timeout keeps a client that never finishes its request from holding a
	// connection; the prototype sets none, so every other timeout stays unset.
	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.host, cfg.port),
		ReadHeaderTimeout: 30 * time.Second,
		// The server's own diagnostics name the peer; they are reduced to a fixed class.
		ErrorLog: pseudonym.ServerErrorLog(os.Stderr, "gateway"),
	}
	logf("serving on %s:%d", cfg.host, cfg.port)
	listener, err := net.Listen("tcp", srv.Addr)
	if err == nil {
		err = g.serveGateway(srv, listener)
	}
	if err != nil {
		logf("cannot serve on %s:%d: %v", cfg.host, cfg.port, err)
		os.Exit(1)
	}
}

func (g *gateway) serveGateway(srv *http.Server, listener net.Listener) error {
	stopping, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	g.payer.stopping = stopping
	if !g.cfg.workloadGate && g.cfg.gasReserve > 0 {
		go g.runDeclarations(stopping)
	}
	g.settlements.resume()
	if g.cfg.freeBudget {
		go g.share.follow(stopping)
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stopping.Err() != nil {
			http.Error(w, errGatewayStopping.Error(), http.StatusServiceUnavailable)
			return
		}
		g.ServeHTTP(w, r)
	})
	srv.ConnContext = withConn
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-stopping.Done():
		// Keep admitted handlers alive so broadcasts already underway and relay deposits can finish.
		deadline, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		err := srv.Shutdown(deadline)
		g.settlements.drain(deadline)
		if err != nil {
			return fmt.Errorf("gateway shutdown: %w", err)
		}
		return nil
	}
}

func (c *config) outputLimit() int64 {
	if c.freeTier {
		return c.outAllow
	}
	return c.paidOutAllow
}
