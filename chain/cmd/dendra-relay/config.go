package main

// Every environment variable of the relay, read once, in one place, with the startup verdicts.
//
// A guard whose value cannot be read keeps its compiled floor and says so at startup; an
// unexpected value of a security flag is never folded onto the permissive default but held for a
// refusal at start. No environment variable disables a guard: the store location is configurable,
// its existence is not; the budget and the retention can be raised, never lowered.

import (
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// defaultHRP is the account prefix the addresses of this network carry.
const defaultHRP = "dendra"

// Compiled floors and defaults. A budget below the floor would turn away the traffic the relay
// exists to carry; a retention below the floor would forget a digest before its entry is evicted
// and reopen the replay window.
const (
	kindBudgetFloor  = int64(64) << 20
	entryOverhead    = 1024
	fillAlarm        = 0.80
	fillRearm        = 0.75
	memoryMargin     = 0.80
	retentionFloor   = 86400.0
	retentionDefault = 604800.0
	maxBody          = 1 << 20
	timeoutDefault   = 30.0
	registryTimeout  = 3.0
	registryExpiry   = 300.0
	registryRetry    = 30.0
	antireplayWindow = 200
	// maxTokenFile bounds what a token file may hold: a token is a line of `openssl rand -hex 24`, and a file
	// larger than this is not one.
	maxTokenFile = 4096
)

// config is everything the relay read from its environment at start. startErr holds a value the
// reference dies on at import (an unreadable rate or window): held here and refused at startup,
// never folded onto a default that would silently throttle or unthrottle every route.
type config struct {
	token             string
	tokenPrev         string
	rateMax           int
	rateWindow        float64
	retention         float64
	kindBudget        int64
	kindBudgetNote    string
	storeDir          string
	signMode          string
	registryURL       string
	requestPrice      int64
	requestPriceLarge string
	requestPriceErr   string
	kit               kitPolicy
	attestAllow       map[string]bool
	attestRequire     bool
	binary            binaryPolicy
	public            bool
	publicErr         string
	timeout           float64
	trustedProxy      net.IP
	startErr          string
	startErrCode      int
}

// getenv is the reader the config is loaded from; tests inject a map.
type getenv func(string) string

// loadConfig reads the environment once. The values that can arrive broken are held with their
// note, for the startup banner to say, never silently repaired.
func loadConfig(env getenv, exeDir string, lookup ...func(string) (string, bool)) config {
	withDefault := func(name, fallback string) string {
		if len(lookup) > 0 {
			if value, ok := lookup[0](name); ok {
				return value
			}
			return fallback
		}
		return orDefault(env(name), fallback)
	}
	cfg := config{
		token:       env("DENDRA_RELAY_TOKEN"),
		tokenPrev:   env("DENDRA_RELAY_TOKEN_PREV"),
		storeDir:    firstNonEmpty(strings.TrimSpace(env("DENDRA_RELAY_STORE")), exeDir+"/relay-store"),
		signMode:    strings.ToLower(strings.TrimSpace(orDefault(env("DENDRA_RELAY_SIGN"), "off"))),
		attestAllow: map[string]bool{},
	}
	for _, t := range []struct {
		name string
		dst  *string
	}{{"DENDRA_RELAY_TOKEN", &cfg.token}, {"DENDRA_RELAY_TOKEN_PREV", &cfg.tokenPrev}} {
		if msg := tokenFromFile(env, t.name, t.dst); msg != "" {
			cfg.token, cfg.tokenPrev = "", ""
			cfg.startErrCode = 2
			cfg.startErr = msg
			return cfg
		}
	}
	if cfg.signMode != "off" && cfg.signMode != "observe" && cfg.signMode != "enforce" {
		// A typo must not silently mean off: that is a disarmed guard nobody can see.
		cfg.startErrCode = 1
		cfg.startErr = fmt.Sprintf("DENDRA_RELAY_SIGN=%q — expected off | observe | enforce. "+
			"Refusing to start rather than guess.", cfg.signMode)
		return cfg
	}
	rateRaw := withDefault("DENDRA_RELAY_RATE", "120")
	rate, err := strconv.Atoi(rateRaw)
	if err != nil {
		cfg.startErrCode = 1
		cfg.startErr = fmt.Sprintf("DENDRA_RELAY_RATE=%q is not a number of requests per window", rateRaw)
		return cfg
	}
	cfg.rateMax = rate
	windowRaw := withDefault("DENDRA_RELAY_WINDOW", "10")
	windowText := strings.TrimSpace(windowRaw)
	switch strings.ToLower(windowText) {
	case "nan", "+nan", "-nan":
		windowText = "NaN"
	}
	window, err := strconv.ParseFloat(windowText, 64)
	if err != nil {
		cfg.startErrCode = 1
		cfg.startErr = fmt.Sprintf("DENDRA_RELAY_WINDOW=%q is not a number of seconds", windowRaw)
		return cfg
	}
	cfg.rateWindow = window
	ret, retErr := strconv.ParseFloat(strings.TrimSpace(env("DENDRA_RELAY_RETENTION")), 64)
	if retErr != nil {
		ret = retentionDefault
	}
	if math.IsNaN(ret) || math.IsInf(ret, 0) {
		ret = retentionDefault
	}
	if ret < retentionFloor {
		ret = retentionFloor
	}
	cfg.retention = ret
	cfg.kindBudget, cfg.kindBudgetNote = readKindBudget(env("DENDRA_RELAY_KIND_BUDGET_MIB"))
	cfg.registryURL = strings.TrimRight(strings.TrimSpace(env("DENDRA_RELAY_REGISTRY")), "/")
	cfg.binary, err = readBinaryPolicy(env, cfg.registryURL)
	if err != nil {
		cfg.startErr, cfg.startErrCode = err.Error(), 2
		return cfg
	}
	cfg.requestPrice, cfg.requestPriceErr = requestPriceFromEnv(env(requestPriceVar))
	if raw := env(requestPriceVar); cfg.requestPriceErr == "" && len(raw) > 0 {
		if n, ok := new(big.Int).SetString(raw, 10); ok && !n.IsInt64() {
			cfg.requestPriceLarge = raw
		}
	}
	cfg.kit = kitPolicyFromEnv(env(kitMinEnv), env(kitDeadlineEnv))
	for _, h := range strings.Split(env("DENDRA_ATTEST_ALLOW"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.attestAllow[h] = true
		}
	}
	cfg.attestRequire = env("DENDRA_ATTEST_REQUIRE") == "1"
	cfg.public, cfg.publicErr = publicEnabled(env("DENDRA_PUBLIC"))
	cfg.timeout = readTimeout(env("DENDRA_RELAY_TIMEOUT"))
	// The one peer whose X-Forwarded-For the rate limit reads (clientIP): one address, never a range, or every peer
	// in the range would choose its own count by writing the header. Unset: the socket address, always.
	if raw := strings.TrimSpace(env("DENDRA_TRUSTED_PROXY")); raw != "" {
		ip := net.ParseIP(raw)
		if ip == nil {
			cfg.startErrCode = 1
			cfg.startErr = fmt.Sprintf("DENDRA_TRUSTED_PROXY=%q is not one address: the relay reads X-Forwarded-For "+
				"from that one peer only. Refusing to start rather than guess.", raw)
			return cfg
		}
		cfg.trustedProxy = ip
	}
	return cfg
}

// tokenFromFile reads the token that <name>_FILE names into dst, when that variable is set. The file holds one
// token, printable ASCII without a space, and at most its final line break; anything else refuses the start. A refusal
// names the variable, never its value nor what the file holds: an operator who writes the token where its path belongs
// would see it printed otherwise. Naming the token twice, by value and by file, refuses too: one of the two would be
// ignored without a word.
func tokenFromFile(env getenv, name string, dst *string) string {
	fileVar := name + "_FILE"
	path := env(fileVar)
	if path == "" {
		return ""
	}
	if env(name) != "" {
		return fmt.Sprintf("%s and %s are both set: name the token once, by its file", name, fileVar)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Sprintf("the file %s names cannot be read (%s)", fileVar, errTypeName(err))
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return fmt.Sprintf("the file %s names cannot be read (%s)", fileVar, errTypeName(err))
	}
	if len(raw) > maxTokenFile {
		return fmt.Sprintf("the file %s names is larger than %d bytes: it holds more than a token", fileVar, maxTokenFile)
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if token == "" {
		return fmt.Sprintf("the file %s names is empty: write the token in it (openssl rand -hex 24)", fileVar)
	}
	// Byte by byte: a token is what a client sends back in a header, so a byte order mark, a no-break space or any
	// byte outside printable ASCII is a token nobody types, and a client would be refused with no word as to why.
	for i := 0; i < len(token); i++ {
		if c := token[i]; c < '!' || c > '~' {
			return fmt.Sprintf("the file %s names holds more than one token, or a byte outside printable ASCII (a "+
				"space, a line break, a control character, a byte order mark): write one token on one line", fileVar)
		}
	}
	*dst = token
	return ""
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// readKindBudget is the budget in bytes, never below the floor, never a guess. The raw value is
// MiB. Empty is the floor, silently: that is the default. Anything else that would not raise the
// budget keeps the floor, and the note names the value set aside and why.
func readKindBudget(raw string) (int64, string) {
	if strings.TrimSpace(raw) == "" {
		return kindBudgetFloor, ""
	}
	mib, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return kindBudgetFloor, fmt.Sprintf("DENDRA_RELAY_KIND_BUDGET_MIB=%.40q is not a number -> the floor applies", raw)
	}
	if math.IsInf(mib, 0) || math.IsNaN(mib) || mib <= 0 {
		return kindBudgetFloor, fmt.Sprintf("DENDRA_RELAY_KIND_BUDGET_MIB=%.40q is not a positive size -> the floor applies", raw)
	}
	want := int64(mib * (1 << 20))
	if want < kindBudgetFloor {
		return kindBudgetFloor, fmt.Sprintf("DENDRA_RELAY_KIND_BUDGET_MIB=%.40q is below the compiled floor (%d MiB): "+
			"the budget can be raised, never lowered -> the floor applies", raw, kindBudgetFloor>>20)
	}
	return want, ""
}

// readTimeout is how long a connection may stay silent before the server drops it. A zero or an
// unreadable value falls back to the default: an operator who writes one means to relax the
// bound, never to remove it.
func readTimeout(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return timeoutDefault
	}
	if v <= 0 {
		return timeoutDefault
	}
	return v
}

// verdict is one startup decision: the decision and what it says.
type verdict struct {
	outcome string // "REFUSE" or "OK"
	message string
}

// listensLocally answers whether the bind address keeps the relay on this machine. The empty
// address binds every interface, so it is a network listen.
func listensLocally(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// errInvalidFlag marks an unexpected value of a public-exposure flag.
var errInvalidFlag = fmt.Errorf("invalid flag")

// publicEnabled reads DENDRA_PUBLIC. The vocabulary is closed: an unexpected value is an error the
// startup refuses on, since falling back to the permissive default would turn a typo into a
// silent exposure with its guards disarmed.
func publicEnabled(raw string) (bool, string) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return false, ""
	case "0", "no", "false", "off":
		return false, ""
	case "1", "true", "yes", "on":
		return true, ""
	}
	return false, fmt.Sprintf("DENDRA_PUBLIC=%v: %q — expected 1, true, yes or on (or unset)", errInvalidFlag, raw)
}

// verdictExposure: is the relay allowed to start, as far as who can reach it goes? A non-local
// bind without a token means anonymous writes could overwrite sealed reveals, and the fact decides
// whatever the declaration says. A declared public relay needs a token of a length worth having,
// for the current token and for the previous one, since both are accepted during a rotation.
func verdictExposure(token, tokenPrev, host string, public bool) verdict {
	if public {
		if token == "" {
			return verdict{"REFUSE", "[relay] refused: DENDRA_PUBLIC=1 without DENDRA_RELAY_TOKEN " +
				"(auth required in public)."}
		}
		if len(token) < 16 {
			return verdict{"REFUSE", "[relay] refused: DENDRA_PUBLIC=1 with a DENDRA_RELAY_TOKEN that is too " +
				"short (<16 chars). Generate `openssl rand -hex 24`."}
		}
		if tokenPrev != "" && len(tokenPrev) < 16 {
			return verdict{"REFUSE", "[relay] refused: DENDRA_PUBLIC=1 with a DENDRA_RELAY_TOKEN_PREV that is " +
				"too short (<16 chars). The previous token is accepted by the auth check: a weak one is a " +
				"public back door for the whole rotation window."}
		}
		return verdict{"OK", ""}
	}
	if !listensLocally(host) && token == "" {
		return verdict{"REFUSE", fmt.Sprintf("[relay] refused: non-local bind (%s) without "+
			"DENDRA_RELAY_TOKEN -> anonymous writes could overwrite sealed reveals. "+
			"Set DENDRA_RELAY_TOKEN=`openssl rand -hex 24` (and the same value on the "+
			"gateway/miners), or bind DENDRA_RELAY_HOST=127.0.0.1.", orDefault(host, "0.0.0.0"))}
	}
	return verdict{"OK", ""}
}

// verdictAttestation: is the attestation gate usable? Asking for the gate with nothing to check
// against refuses every miner, which would assign no job at all, so the start fails where it can
// be read. Serving publicly without the gate is a state the operator must see stated, since no
// public text may describe attestation as active while this is off.
func verdictAttestation(public, require bool, allowList map[string]bool) verdict {
	if require && len(allowList) == 0 {
		return verdict{"REFUSE", "[relay] refused: DENDRA_ATTEST_REQUIRE=1 with an empty DENDRA_ATTEST_ALLOW. " +
			"The gate refuses every miner without an allow-list, which would assign no " +
			"job at all. Set DENDRA_ATTEST_ALLOW=<sha256[,sha256...]> (see " +
			"modea_attest.py), or leave DENDRA_ATTEST_REQUIRE unset."}
	}
	if public && !require {
		return verdict{"OK", "[relay] NOTICE: serving publicly with attestation not enforced " +
			"(DENDRA_ATTEST_REQUIRE unset). Miners are not required to present a signed " +
			"measured client. Do not describe attestation as active anywhere public while " +
			"this is the case."}
	}
	return verdict{"OK", ""}
}

// verdictSignature: can a signed write ever be attributed here? Under enforce a deposit passes on
// an attributed signature or on the token, and on nothing else; without a registry no signature
// can be attributed, and without a token there is no fallback, so every write would be refused
// while the relay looked like a quiet network.
func verdictSignature(signMode, registryURL, token string) verdict {
	if signMode == "off" {
		return verdict{"OK", ""}
	}
	if registryURL == "" {
		if signMode == "enforce" && token == "" {
			return verdict{"REFUSE",
				"[relay] refused: DENDRA_RELAY_SIGN=enforce without DENDRA_RELAY_REGISTRY and " +
					"without DENDRA_RELAY_TOKEN. A signature can only be attributed against the " +
					"registry, and there is no token to fall back on: every write would be refused. " +
					"Set DENDRA_RELAY_REGISTRY=http://<node>:1317, or keep DENDRA_RELAY_TOKEN."}
		}
		return verdict{"OK",
			"[relay] NOTICE: DENDRA_RELAY_REGISTRY is unset -> a signature is verified but " +
				"attributed to nobody, so it authorises no write on its own and every deposit falls " +
				"back to DENDRA_RELAY_TOKEN. A joiner that holds no token cannot write, however " +
				"correctly it signs. Set DENDRA_RELAY_REGISTRY=http://<node>:1317 to let a signed " +
				"deposit stand alone."}
	}
	return verdict{"OK", ""}
}

// verdictKitPolicy: is the relay allowed to start, as far as the kit floor goes?
func verdictKitPolicy(policy kitPolicy, now float64) verdict {
	if policy.err != "" {
		return verdict{"REFUSE", fmt.Sprintf("[relay] refused: %s.", policy.err)}
	}
	if policy.floor == 0 {
		return verdict{"OK", "[relay] kit floor dormant: DENDRA_KIT_MIN and DENDRA_KIT_DEADLINE unset, every kit " +
			"version is served (the kit floor is not armed on this relay)"}
	}
	when := secondsToDeadlineString(policy.deadlineTS)
	armed, _ := floorInForce(policy.floor, policy.deadlineTS, now)
	state := "announced"
	if armed != 0 {
		state = "armed"
	}
	return verdict{"OK", fmt.Sprintf("[relay] kit floor %s: from %s a signed deposit whose body declares kit_version "+
		"below %d, or none, is refused STALE_KIT; reads stay open", state, when, policy.floor)}
}

// verdictRequestPrice: is the relay allowed to start, as far as the request price goes?
func verdictRequestPrice(price int64, priceErr string) verdict {
	if priceErr != "" {
		return verdict{"REFUSE", fmt.Sprintf("[relay] refused: %s.", priceErr)}
	}
	if price == 0 {
		return verdict{"OK", fmt.Sprintf("[relay] signed requests closed: %s unset, a `req` deposit is accepted "+
			"on the token only", requestPriceVar)}
	}
	return verdict{"OK", fmt.Sprintf("[relay] signed requests open: a `req` deposit signed by the job's paying client is "+
		"accepted when the job is open, escrowed at least %d udndr, and the key names a miner "+
		"of its assigned committee", price)}
}

// verdictBudgetMemory: does every kind full fit the memory limit? A warning and not a refusal:
// the worst case is a store full in every kind, which is not the state a relay boots in. The
// limit of "" (unreadable) is not "no limit": it is reported as such, since a relay that dies at
// every reload names nothing by itself.
func verdictBudgetMemory(budget int64, kinds int, limit float64, limitKnown bool, limitSet bool) verdict {
	worst := budget * int64(kinds)
	if !limitKnown {
		return verdict{"OK", fmt.Sprintf("[relay] NOTICE: the memory limit of this process could not be read; the store's "+
			"worst case (%d kinds x %d MiB) is compared with nothing.", kinds, budget>>20)}
	}
	if !limitSet || float64(worst) <= memoryMargin*limit {
		return verdict{"OK", ""}
	}
	return verdict{"WARNING", fmt.Sprintf("[relay] WARNING: every kind full is %d MiB (%d kinds x %d MiB) "+
		"against a memory limit of %d MiB: the process would be killed before the budget "+
		"refuses a deposit, and killed again at each reload. Raise the container's memory limit "+
		"together with DENDRA_RELAY_KIND_BUDGET_MIB.", worst>>20, kinds, budget>>20, int64(limit)>>20)}
}

// secondsToDeadlineString renders an instant in the deadline form, UTC, the Z included.
func secondsToDeadlineString(ts float64) string {
	sec := int64(ts)
	nanos := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nanos).UTC().Format(kitDeadlineLayout)
}
