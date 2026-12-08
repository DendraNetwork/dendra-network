package main

// Translated from test_relay_access.py: the write policy of the relay, who may write, and what may
// be destroyed. Part 1 calls the policy table itself; part 2 runs a real relay on loopback with
// real signatures and an injected registry; part 3 holds the re-read on an unknown miner, the kit
// floor over HTTP, and the price of a signed request (C37). The plaintext section (S6) belongs to
// the client's sealing code, which is outside this command; the mutant section tests the bench.
// The equivalence runner's README records that boundary.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// accessKeySet is the cast of the bench: the victim's operator, a stranger, another miner, and a
// client with its own wallet.
type accessKeySet struct {
	victim, stranger, miner, client testKey
}

func newAccessKeys(t *testing.T) accessKeySet {
	return accessKeySet{victim: newTestKey(t), stranger: newTestKey(t),
		miner: newTestKey(t), client: newTestKey(t)}
}

func TestAccessPolicyTable(t *testing.T) {
	// test_relay_access.py part 1: the policy is the server's own function, not a copy of it.
	r := newTestRelay(t, nil)
	J := "job1785643115494__dm1teqlpyx9sctv4d954eejvz"
	for _, c := range []struct {
		parts  []string
		method string
		want   string
	}{
		{[]string{"req", J}, "GET", policyOpen},
		{[]string{"res", J}, "GET", policyOpen},
		{[]string{"reveal", J}, "GET", policyOpen},
		{[]string{"pub", "dm1teq"}, "GET", policyOpen},
		{[]string{"pub", J}, "POST", policySignedOrToken},
		{[]string{"res", J}, "POST", policySignedOrToken},
		{[]string{"reveal", J}, "POST", policySignedOrToken},
		{[]string{"attest", J}, "POST", policySignedOrToken},
		{[]string{"req", J}, "POST", policySignedOrToken},
		{[]string{"req"}, "POST", policyToken},
		{[]string{"req", "a", "b"}, "POST", policyToken},
		{[]string{"list"}, "GET", policyOpen},
		{[]string{"list"}, "POST", policyToken},
		{[]string{"stats"}, "GET", policyToken},
		{[]string{"admin"}, "GET", policyToken},
		{[]string{"pub"}, "POST", policyToken},
		{[]string{"req", "a", "b"}, "GET", policyToken},
	} {
		if got := r.policy(c.parts, c.method); got != c.want {
			t.Fatalf("policy(%v, %s) = %s, want %s", c.parts, c.method, got, c.want)
		}
	}
	// The filtered queue is the same route under the same policy: the query is set aside before
	// the policy is decided.
	parts, query := routeParts("/list?suffix=__dm1teqlpyx9sctv4d954eejvz")
	if r.policy(parts, "GET") != policyOpen || r.policy(parts, "POST") != policyToken {
		t.Fatalf("the filtered queue did not inherit the queue's policy")
	}
	if query != "suffix=__dm1teqlpyx9sctv4d954eejvz" {
		t.Fatalf("the query was not set aside: %q", query)
	}
	parts, _ = routeParts("/stats?x=1")
	if r.policy(parts, "GET") != policyToken {
		t.Fatalf("a query opens nothing")
	}
	parts, _ = routeParts("/admin?x=1")
	if r.policy(parts, "GET") != policyToken {
		t.Fatalf("an unknown route stays unknown")
	}
}

// accessRelay boots a real relay in a chosen regime, with the injected registry, jobs, price and
// readers the bench names. The mutator works on the built relay, so it can set config fields and
// inject readers alike.
func accessRelay(t *testing.T, mode string, reg MinerRegistry, token string,
	mutate func(r *relay)) (*relay, *httptest.Server) {
	t.Helper()
	r := newTestRelay(t, func(c *config) {
		c.signMode = mode
		c.token = token
		if reg != nil {
			// The bench registries are injected; the URL only says a registry is wired, which is
			// the deployed relay's state, and is what lets the refresh floor apply.
			c.registryURL = "http://registry.bench.invalid"
		}
	})
	r.registry = reg
	if mutate != nil {
		mutate(r)
	}
	return r, testServer(t, r)
}

func TestAccessGreenPathAndAttacks(t *testing.T) {
	// test_relay_access.py part 2: the joiner's path and the legitimate deposit keep working; a
	// stranger signing over someone else's reveal is refused; a replay changes nothing; a second,
	// different content on a sealed artifact is refused whoever writes; an identical retry passes.
	keys := newAccessKeys(t)
	seaLED := []byte(`{"nonce":"aa","ct":"the sealed reveal of the honest miner"}`)
	forged := []byte(`{"nonce":"bb","ct":"overwritten by a stranger"}`)
	key := "job42__dm1victim"
	_, srv := accessRelay(t, "enforce", newFakeRegistry(map[string]string{
		"dm1victim": keys.victim.address, "dm1honest": keys.miner.address}), "", nil)
	h := func(k testKey, kind, key string, body []byte, miner string, height uint64) map[string]string {
		return swHeaders(t, k, kind, key, body, miner, height)
	}
	// Green: the registered operator deposits its own reveal; a joiner reads it with no secret.
	code, _, _ := postBody(t, srv.URL, "reveal/"+key, seaLED,
		h(keys.victim, "reveal", key, seaLED, "dm1victim", 100))
	if code != http.StatusOK {
		t.Fatalf("the honest deposit: %d", code)
	}
	code, body, _ := getBody(t, srv.URL, "reveal/"+key, nil)
	if code != http.StatusOK || string(body) != string(seaLED) {
		t.Fatalf("a joiner reads with no secret: %d %s", code, body)
	}
	// (a) A stranger signs its own deposit over someone else's reveal key.
	code, _, _ = postBody(t, srv.URL, "reveal/"+key, forged,
		h(keys.stranger, "reveal", key, forged, "dm1victim", 101))
	if code != http.StatusUnauthorized {
		t.Fatalf("a foreign key signing for the victim: %d", code)
	}
	if _, body, _ := getBody(t, srv.URL, "reveal/"+key, nil); string(body) != string(seaLED) {
		t.Fatalf("the sealed reveal was overwritten")
	}
	// A registered miner under another miner's key: correctly attributed to itself, refused on the
	// key naming another miner.
	code, _, _ = postBody(t, srv.URL, "reveal/"+key, forged,
		h(keys.miner, "reveal", key, forged, "dm1honest", 101))
	if code != http.StatusUnauthorized {
		t.Fatalf("a registered miner under another miner's key: %d", code)
	}
	// (b) A replay of a valid signed deposit.
	k3 := "job43__dm1victim"
	body3 := []byte(`{"nonce":"cc","ct":"second job"}`)
	h3 := h(keys.victim, "reveal", k3, body3, "dm1victim", 102)
	if code, _, _ := postBody(t, srv.URL, "reveal/"+k3, body3, h3); code != http.StatusOK {
		t.Fatalf("the honest second deposit: %d", code)
	}
	if code, _, _ := postBody(t, srv.URL, "reveal/"+k3, body3, h3); code != http.StatusOK {
		t.Fatalf("the exact replay of a held reveal: %d", code)
	}
	// (c) A second, different content on an existing sealed artifact: every authorisation question
	// answers yes, and it is still refused. Write-once is not an authorisation question.
	other := []byte(`{"nonce":"dd","ct":"a second answer for the same job"}`)
	code, _, _ = postBody(t, srv.URL, "reveal/"+key, other,
		h(keys.victim, "reveal", key, other, "dm1victim", 103))
	if code != http.StatusConflict {
		t.Fatalf("replacing a sealed artifact: %d, want 409", code)
	}
	if _, body, _ := getBody(t, srv.URL, "reveal/"+key, nil); string(body) != string(seaLED) {
		t.Fatalf("the first artifact is no longer the one stored")
	}
	if code, _, _ := postBody(t, srv.URL, "reveal/"+key, seaLED,
		h(keys.victim, "reveal", key, seaLED, "dm1victim", 104)); code != http.StatusOK {
		t.Fatalf("re-sending the identical bytes: %d, want 200", code)
	}
}

func TestAccessMuteRegistryAndTokenFallback(t *testing.T) {
	// test_relay_access.py part 2 (d) and the token blocks: a signature that names nobody
	// authorises nobody; the token remains the fallback, and the only one while the registry is
	// silent; enforce does not cut off the gateway; identity kinds stay replaceable.
	keys := newAccessKeys(t)
	seaLED := []byte(`{"nonce":"aa","ct":"the sealed reveal"}`)
	key := "job42__dm1victim"
	_, srv := accessRelay(t, "enforce", muteRegistry(), "", nil)
	code, _, _ := postBody(t, srv.URL, "reveal/"+key, seaLED,
		swHeaders(t, keys.victim, "reveal", key, seaLED, "dm1victim", 100))
	if code != http.StatusUnauthorized {
		t.Fatalf("a valid signature over a silent registry: %d", code)
	}
	// With a token: the unattributable signature passes on the token, and is refused without it.
	r2, srv2 := accessRelay(t, "enforce", muteRegistry(), strings.Repeat("t", 32), nil)
	code, _, _ = postBody(t, srv2.URL, "reveal/"+key, seaLED,
		swHeaders(t, keys.victim, "reveal", key, seaLED, "dm1victim", 100))
	tokenHeaders := map[string]string{"X-Dendra-Token": strings.Repeat("t", 32)}
	_ = r2
	if code != http.StatusUnauthorized {
		t.Fatalf("an unattributable signature without the token: %d", code)
	}
	code, _, _ = postBody(t, srv2.URL, "reveal/"+key, seaLED, tokenHeaders)
	if code != http.StatusOK {
		t.Fatalf("unattributable signature plus token: %d", code)
	}
	if code, _, _ := getBody(t, srv2.URL, "reveal/"+key, nil); code != http.StatusOK {
		t.Fatalf("a joiner still reads with no secret: %d", code)
	}
	// enforce does not cut off the gateway: unsigned req with the token passes, without it does
	// not, and a second different sealed request on the same key is a conflict.
	rj := "job77__dm1honest"
	_, srv3 := accessRelay(t, "enforce", newFakeRegistry(map[string]string{
		"dm1victim": keys.victim.address, "dm1honest": keys.miner.address}), strings.Repeat("t", 32), nil)
	code, _, _ = postBody(t, srv3.URL, "req/"+rj, []byte(`{"ct":"x"}`), tokenHeaders)
	if code != http.StatusOK {
		t.Fatalf("POST req with the token: %d", code)
	}
	code, _, _ = postBody(t, srv3.URL, "req/"+rj, []byte(`{"ct":"x"}`), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("POST req without the token: %d", code)
	}
	code, _, _ = postBody(t, srv3.URL, "req/"+rj, []byte(`{"ct":"y"}`), tokenHeaders)
	if code != http.StatusConflict {
		t.Fatalf("a second different sealed request: %d, want 409", code)
	}
	// Identity kinds stay replaceable: a rotated key and a re-measured client are not frozen.
	if code, _, _ = postBody(t, srv3.URL, "pub/dm1honest", []byte(`{"pub":"01"}`), tokenHeaders); code != http.StatusOK {
		t.Fatalf("POST pub once: %d", code)
	}
	if code, _, _ = postBody(t, srv3.URL, "pub/dm1honest", []byte(`{"pub":"02"}`), tokenHeaders); code != http.StatusOK {
		t.Fatalf("POST pub again with a new key: %d", code)
	}
	if code, _, _ = postBody(t, srv3.URL, "attest/dm1honest", []byte(`{"measured_hash":"02"}`), tokenHeaders); code != http.StatusOK {
		t.Fatalf("POST attest again: %d", code)
	}
}

func TestAccessOffAndObserveLetUnsignedThrough(t *testing.T) {
	// test_relay_access.py part 2: nothing is armed by surprise; a self-signed deposit under
	// observe does not skip the token; an older client without signatures needs the token.
	keys := newAccessKeys(t)
	for _, mode := range []string{"off", "observe"} {
		_, srv := accessRelay(t, mode, muteRegistry(), "", nil)
		code, _, _ := postBody(t, srv.URL, "res/jobA__dm1honest", []byte(`{"ct":"z"}`), nil)
		if code != http.StatusOK {
			t.Fatalf("%s: an unsigned deposit with no token and no registry: %d", mode, code)
		}
	}
	// The deployed shape: observe with a token.
	forged := []byte(`{"nonce":"bb","ct":"overwritten"}`)
	seaLED := []byte(`{"nonce":"aa","ct":"the sealed reveal"}`)
	key := "job42__dm1victim"
	_, srv := accessRelay(t, "observe", newFakeRegistry(map[string]string{
		"dm1victim": keys.victim.address, "dm1honest": keys.miner.address}), strings.Repeat("t", 32), nil)
	tokenHeaders := map[string]string{"X-Dendra-Token": strings.Repeat("t", 32)}
	code, _, _ := postBody(t, srv.URL, "reveal/"+key, forged,
		swHeaders(t, keys.stranger, "reveal", key, forged, "dm1victim", 200))
	if code != http.StatusUnauthorized {
		t.Fatalf("a stranger's self-signed deposit under observe: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "reveal/"+key, seaLED,
		swHeaders(t, keys.victim, "reveal", key, seaLED, "dm1victim", 200))
	if code != http.StatusOK {
		t.Fatalf("the registered operator under observe: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "res/jobB__dm1honest", []byte(`{"ct":"z"}`), tokenHeaders)
	if code != http.StatusOK {
		t.Fatalf("an older client with the token: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "res/jobC__dm1honest", []byte(`{"ct":"z"}`), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("the same client without the token: %d", code)
	}
}

func TestPublicSignedRequestPrice(t *testing.T) {
	for _, tc := range []struct {
		name, mode, price, body string
	}{
		{"active", "enforce", "2000", `{"request_price_udndr":2000}`},
		{"large", "enforce", "10000000000000000001", `{"request_price_udndr":10000000000000000001}`},
		{"unset", "enforce", "", `{"request_price_udndr":null}`},
		{"disabled", "off", "2000", `{"request_price_udndr":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := accessRelay(t, tc.mode, newFakeRegistry(nil), strings.Repeat("t", 32), func(r *relay) {
				r.cfg.requestPrice, _ = requestPriceFromEnv(tc.price)
				if tc.name == "large" {
					r.cfg.requestPriceLarge = tc.price
				}
			})
			code, body, header := getBody(t, srv.URL, "request-price", nil)
			if code != 200 || string(body) != tc.body || header.Get("Cache-Control") != "no-store" {
				t.Fatalf("price: %d %s, cache=%q", code, body, header.Get("Cache-Control"))
			}
			if code, _, _ := postBody(t, srv.URL, "request-price", []byte("{}"), nil); code != 401 {
				t.Fatalf("price write without a token: %d", code)
			}
			if code, _, _ := getBody(t, srv.URL, "request-price/extra", nil); code != 401 {
				t.Fatalf("unknown price subroute without a token: %d", code)
			}
			if code, _, _ := getBody(t, srv.URL, "request-price?extra=1", nil); code != 400 {
				t.Fatalf("price with a query: %d", code)
			}
			if code, _, _ := getBody(t, srv.URL, "stats", nil); code != 401 {
				t.Fatalf("stats without a token: %d", code)
			}
		})
	}
}

func TestSignedRequestGuideUsesLiveRelay(t *testing.T) {
	_, srv := accessRelay(t, "enforce", newFakeRegistry(nil), strings.Repeat("t", 32), func(r *relay) {
		r.cfg.requestPrice = 2000
	})
	guides, err := filepath.Glob("../../../docs/QUICKSTART-*.md")
	if err != nil || len(guides) > 1 {
		t.Fatalf("could not select the integrator quickstart: %v (%v)", guides, err)
	}
	guidePath := "../../../docs/INTEGRATOR-QUICKSTART.md"
	if len(guides) == 1 {
		guidePath = guides[0]
	}
	guide, err := os.ReadFile(guidePath)
	if err != nil {
		t.Fatal(err)
	}
	_, block, found := strings.Cut(string(guide), "```bash\nsigned_request_fee() (")
	block, _, closed := strings.Cut(block, "\n```")
	if !found || !closed {
		t.Fatal("the guide has no signed_request_fee shell block")
	}
	script := `
DENDRA_NODE=http://127.0.0.1:26657
MODEL=text-8gb
curl() {
    if [ "$*" = "-fsS https://api.dendranetwork.com/network-info.txt" ]; then
        printf 'REQUEST_PRICE_UDNDR=%s\n' "$PUBLISHED_PRICE"
    elif [ "$*" = "-fsS $DENDRA_RELAY/request-price" ]; then
        command curl --noproxy '*' "$@"
    else
        return 99
    fi
}
dendrad() {
    printf '%s\n' '{"model":{"id":"text-8gb","min_job_fee_udndr":"1200"}}'
}
signed_request_fee() (` + block + `
FEE=$(signed_request_fee) && printf 'Escrow %s\n' "$FEE"
`
	for _, tc := range []struct {
		name, published, output string
		success                 bool
	}{
		{"matching", "2000", "Escrow 2000", true},
		{"stale", "1000", "The active relay price does not match the published price.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "DENDRA_RELAY="+srv.URL, "PUBLISHED_PRICE="+tc.published)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.success || strings.TrimSpace(string(out)) != tc.output {
				t.Fatalf("guide with the live relay: %v, %s", err, out)
			}
		})
	}
}

func TestAccessJoinerLoop(t *testing.T) {
	// test_relay_access.py part 2, the joiner's actual loop: a token is configured on the relay
	// and never sent by the caller. The queue opens, its write does not, stats does not, the slice
	// opens, and a query opens nothing.
	keys := newAccessKeys(t)
	_, srv := accessRelay(t, "observe", newFakeRegistry(map[string]string{
		"dm1victim": keys.victim.address, "dm1honest": keys.miner.address}), strings.Repeat("t", 32), nil)
	if code, _, _ := getBody(t, srv.URL, "list", nil); code != http.StatusOK {
		t.Fatalf("GET /list with no token: %d", code)
	}
	code, body, _ := getBody(t, srv.URL, "list", nil)
	var queue map[string]json.RawMessage
	if err := json.Unmarshal(body, &queue); err != nil {
		t.Fatalf("the body does not carry the queue: %v", err)
	}
	if _, ok := queue["res"]; !ok {
		t.Fatalf("the queue does not name every kind")
	}
	if code, _, _ = postBody(t, srv.URL, "list", []byte("{}"), nil); code != http.StatusUnauthorized {
		t.Fatalf("POST /list with no token: %d", code)
	}
	if code, _, _ = getBody(t, srv.URL, "stats", nil); code != http.StatusUnauthorized {
		t.Fatalf("GET /stats with no token: %d", code)
	}
	tokenHeaders := map[string]string{"X-Dendra-Token": strings.Repeat("t", 32)}
	postBody(t, srv.URL, "res/jobL__dm1honest", []byte(`{"ct":"l"}`), tokenHeaders)
	postBody(t, srv.URL, "res/jobL__dm1victim", []byte(`{"ct":"v"}`), tokenHeaders)
	if code, _, _ = getBody(t, srv.URL, "list?suffix=__dm1honest", nil); code != http.StatusOK {
		t.Fatalf("GET /list?suffix with no token: %d", code)
	}
	_, body, _ = getBody(t, srv.URL, "list?suffix=__dm1honest", nil)
	var slice map[string][]string
	json.Unmarshal(body, &slice)
	count := 0
	for _, ks := range slice {
		for _, k := range ks {
			count++
			if !strings.HasSuffix(k, "__dm1honest") {
				t.Fatalf("the slice carries another miner's key: %s", k)
			}
		}
	}
	if count == 0 {
		t.Fatalf("the slice is empty: the two keys were not filed")
	}
	if code, _, _ = postBody(t, srv.URL, "list?suffix=__dm1honest", []byte("{}"), nil); code != http.StatusUnauthorized {
		t.Fatalf("POST /list?suffix with no token: %d", code)
	}
	if code, _, _ = getBody(t, srv.URL, "stats?x=1", nil); code != http.StatusUnauthorized {
		t.Fatalf("GET /stats?x=1 with no token: %d", code)
	}
	if code, _, _ = postBody(t, srv.URL, "res/jobQ__dm1honest?x=1", []byte(`{"ct":"q"}`), tokenHeaders); code != http.StatusBadRequest {
		t.Fatalf("a write reads no parameter: %d", code)
	}
	if code, _, _ = getBody(t, srv.URL, "res/jobQ__dm1honest", nil); code != http.StatusNotFound {
		t.Fatalf("nothing was filed under the refused key: %d", code)
	}
}

func TestAccessRegistryRereadOnUnknownMiner(t *testing.T) {
	// test_relay_access.py part 3 (R1): a miner registered after the last read is accepted at its
	// first deposit, one re-read under the retry floor; an identifier the chain does not know stays
	// refused, and the re-read is bounded; without a registry URL nothing is re-read.
	keys := newAccessKeys(t)
	late := newTestKey(t)
	ghost := newTestKey(t)
	// The fresh copy does not know dm1late; its first read learns it.
	live := newFakeRegistry(map[string]string{"dm1victim": keys.victim.address, "dm1honest": keys.miner.address})
	live.pending = map[string]string{"dm1late": late.address}
	r, srv := accessRelay(t, "enforce", live, "", nil)
	code, _, _ := postBody(t, srv.URL, "pub/dm1late", []byte(`{"pub":"01"}`),
		swHeaders(t, late, "pub", "dm1late", []byte(`{"pub":"01"}`), "dm1late", 300))
	if code != http.StatusOK {
		t.Fatalf("the fresh copy did not learn dm1late at its first deposit: %d", code)
	}
	if reads := live.readCount(); reads != 1 {
		t.Fatalf("the registry was read %d times, want 1", reads)
	}
	// An identifier the chain does not know: refused, and the re-read is bounded by the floor that
	// the first re-read just set.
	code, body, _ := postBody(t, srv.URL, "pub/dm1ghost", []byte(`{"pub":"02"}`),
		swHeaders(t, ghost, "pub", "dm1ghost", []byte(`{"pub":"02"}`), "dm1ghost", 300))
	if code != http.StatusUnauthorized || whyOf(t, body) != "UNKNOWN_MINER" {
		t.Fatalf("an unknown identifier: %d %s", code, body)
	}
	if reads := live.readCount(); reads != 1 {
		t.Fatalf("no second read within the retry floor of the first: %d", reads)
	}
	// Past the floor, the unknown identifier earns one re-read and is refused again.
	r.mu.Lock()
	r.regAttempt["miner"] = 0
	r.mu.Unlock()
	code, body, _ = postBody(t, srv.URL, "pub/dm1ghost", []byte(`{"pub":"03"}`),
		swHeaders(t, ghost, "pub", "dm1ghost", []byte(`{"pub":"03"}`), "dm1ghost", 301))
	if code != http.StatusUnauthorized || whyOf(t, body) != "UNKNOWN_MINER" {
		t.Fatalf("after the floor: %d %s", code, body)
	}
	if reads := live.readCount(); reads != 2 {
		t.Fatalf("the unknown identifier earned one re-read: %d", reads)
	}
	// A second unknown identifier right after: no further read.
	if code, _, _ = postBody(t, srv.URL, "pub/dm1ghost2", []byte(`{"pub":"04"}`),
		swHeaders(t, ghost, "pub", "dm1ghost2", []byte(`{"pub":"04"}`), "dm1ghost2", 301)); code != http.StatusUnauthorized {
		t.Fatalf("a second unknown identifier: %d", code)
	}
	if reads := live.readCount(); reads != 2 {
		t.Fatalf("the floor did not bound the reads: %d", reads)
	}
	if r.counters.get("registry_reread_unknown_miner") != 2 {
		t.Fatalf("the counter does not name the re-reads: %d", r.counters.get("registry_reread_unknown_miner"))
	}
	if code, _, _ = getBody(t, srv.URL, "pub/dm1ghost", nil); code != http.StatusNotFound {
		t.Fatalf("nothing was filed under the unknown identifier: %d", code)
	}
	// Without a registry URL nothing is re-read: an unconfigured registry stays what it is.
	cold := newFakeRegistry(map[string]string{"dm1victim": keys.victim.address})
	cold.pending = map[string]string{"dm1late": late.address}
	_, srv2 := accessRelay(t, "enforce", cold, "", func(r *relay) { r.cfg.registryURL = "" })
	if code, _, _ = postBody(t, srv2.URL, "pub/dm1late", []byte(`{"pub":"01"}`),
		swHeaders(t, late, "pub", "dm1late", []byte(`{"pub":"01"}`), "dm1late", 300)); code != http.StatusUnauthorized {
		t.Fatalf("no gateway to ask: %d", code)
	}
	if cold.readCount() != 0 {
		t.Fatalf("the bench registry was read without a gateway")
	}
}

// readCount is the read counter of the fake registry.
func (f *fakeRegistry) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// whyOf reads the relay's stated reason from a refusal body.
func whyOf(t *testing.T, body []byte) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ""
	}
	why, _ := doc["why"].(string)
	if why == "" {
		return ""
	}
	return strings.SplitN(why, " ", 2)[0]
}

func TestAccessKitFloorOverHTTP(t *testing.T) {
	// test_relay_access.py part 3 (D1): dormant before the deadline, armed after it, refused by
	// name, pointing at the update page, counted under its own counter; reads stay open.
	keys := newAccessKeys(t)
	reg := newFakeRegistry(map[string]string{"dm1victim": keys.victim.address})
	bodies := map[string][]byte{
		"mute": []byte(`{"pub":"01"}`),
		"old":  []byte(`{"pub":"01","kit_version":2}`),
		"cur":  []byte(`{"pub":"01","kit_version":3}`),
		"new":  []byte(`{"pub":"01","kit_version":9}`),
	}
	// Before the deadline: everything is served.
	_, srv := accessRelay(t, "enforce", reg, "", func(r *relay) {
		r.cfg.kit = kitPolicyFromEnv("3", "2999-01-01T00:00:00Z")
	})
	for _, name := range []string{"mute", "old"} {
		code, _, _ := postBody(t, srv.URL, "pub/dm1victim", bodies[name],
			swHeaders(t, keys.victim, "pub", "dm1victim", bodies[name], "dm1victim", uint64(500)))
		if code != http.StatusOK {
			t.Fatalf("before the deadline, %s body: %d", name, code)
		}
	}
	// After the deadline: the floor applies, by name, with the update page in help.
	r2, srv2 := accessRelay(t, "enforce", reg, "", func(r *relay) {
		r.cfg.kit = kitPolicyFromEnv("3", "2020-01-01T00:00:00Z")
	})
	code, body, _ := postBody(t, srv2.URL, "pub/dm1victim", bodies["mute"],
		swHeaders(t, keys.victim, "pub", "dm1victim", bodies["mute"], "dm1victim", 600))
	if code != http.StatusUnauthorized || whyOf(t, body) != "STALE_KIT" {
		t.Fatalf("a body without a kit: %d %s", code, body)
	}
	var refusal map[string]string
	json.Unmarshal(body, &refusal)
	if refusal["help"] != helpUpdateKit {
		t.Fatalf("the refusal points at %q, want the update page", refusal["help"])
	}
	if strings.Contains(refusal["why"], "http") {
		t.Fatalf("why carries the link")
	}
	code, body, _ = postBody(t, srv2.URL, "pub/dm1victim", bodies["old"],
		swHeaders(t, keys.victim, "pub", "dm1victim", bodies["old"], "dm1victim", 601))
	if code != http.StatusUnauthorized || whyOf(t, body) != "STALE_KIT" {
		t.Fatalf("kit 2 under a floor of 3: %d %s", code, body)
	}
	// A forged header claiming an old kit changes nothing: the signed body decides.
	forgedHeaders := swHeaders(t, keys.victim, "pub", "dm1victim", bodies["cur"], "dm1victim", 604)
	forgedHeaders["X-Dendra-Kit-Version"] = "0"
	if code, _, _ = postBody(t, srv2.URL, "pub/dm1victim", bodies["cur"], forgedHeaders); code != http.StatusOK {
		t.Fatalf("a forged header over a current body: %d", code)
	}
	// A body rewritten in transit breaks the signature: INVALID_SIGNATURE, and the refusals page.
	code, body, _ = postBody(t, srv2.URL, "pub/dm1victim", bodies["old"],
		swHeaders(t, keys.victim, "pub", "dm1victim", bodies["cur"], "dm1victim", 605))
	if code != http.StatusUnauthorized || whyOf(t, body) != "INVALID_SIGNATURE" {
		t.Fatalf("a rewritten body: %d %s", code, body)
	}
	json.Unmarshal(body, &refusal)
	if refusal["help"] != helpRelayRefusals {
		t.Fatalf("the signature refusal points at %q", refusal["help"])
	}
	// An unsigned write without the token: 'unsigned', with the same section.
	code, body, _ = postBody(t, srv2.URL, "pub/dm1victim", bodies["cur"], nil)
	if code != http.StatusUnauthorized || whyOf(t, body) != "unsigned" {
		t.Fatalf("an unsigned write: %d %s", code, body)
	}
	json.Unmarshal(body, &refusal)
	if refusal["help"] != helpRelayRefusals {
		t.Fatalf("the unsigned refusal points at %q", refusal["help"])
	}
	// Reads stay open under the armed floor.
	if code, _, _ = getBody(t, srv2.URL, "pub/dm1victim", nil); code != http.StatusOK {
		t.Fatalf("GET pub under the armed floor: %d", code)
	}
	if code, _, _ = getBody(t, srv2.URL, "list", nil); code != http.StatusOK {
		t.Fatalf("GET /list under the armed floor: %d", code)
	}
	// The refusals are counted under their own counter, never as unattributed writes.
	st := signatureStatsOf(t, r2)
	if st["stale_kit"] != float64(2) || st["unattributed"] != float64(0) {
		t.Fatalf("stale_kit=%v unattributed=%v", st["stale_kit"], st["unattributed"])
	}
}

// c37Tables is the chain the C37 bench reads: the fees, the states and the committee of its jobs,
// with the shapes proto3 gives the zero values.
type c37Tables struct {
	feeds           map[string]string // job id -> fee, absent for jobZero, "unreadable" a failing read
	states          map[string]string // job id -> state, "" no state field, "unreadable" not a string
	feeAbsent       map[string]bool
	committee       []string
	noMembers       map[string]bool
	memberlessReads map[string]bool // a committee read that fails
	flakyLeft       map[string]int  // reads of the fee that fail before one succeeds
}

func newC37Tables(committee []string) *c37Tables {
	return &c37Tables{
		feeds: map[string]string{
			"jobPaid1": "1000", "jobPaid2": "1000", "jobPaid3": "4000", "jobPaid4": "1000",
			"jobPaid5": "1000", "jobLow": "999", "jobDark": "unreadable", "jobFlaky": "1000",
			"jobNoMembers": "1000", "jobNoSeed": "1000", "jobAttest": "1000",
			"jobSettled": "1000", "jobRefunded": "1000", "jobNoState": "1000", "jobBadState": "1000",
		},
		states: map[string]string{
			"jobSettled": "open+paid+optimistic", "jobRefunded": "open+expired+refunded",
			"jobNoState": "", "jobBadState": "unreadable",
		},
		feeAbsent:       map[string]bool{"jobZero": true},
		committee:       committee,
		noMembers:       map[string]bool{"jobNoMembers": true},
		memberlessReads: map[string]bool{"jobNoSeed": true},
		flakyLeft:       map[string]int{"jobFlaky": 1},
	}
}

// readJob is the job read by id as the chain answers it.
func (c37 *c37Tables) readJob(jid string) ([]byte, error) {
	fee, known := c37.feeds[jid]
	if !known && !c37.feeAbsent[jid] {
		return []byte(`{}`), nil
	}
	if fee == "unreadable" {
		return nil, fmt.Errorf("REST gateway unreachable")
	}
	if c37.flakyLeft[jid] > 0 {
		c37.flakyLeft[jid]--
		return nil, fmt.Errorf("REST gateway unreachable, once")
	}
	job := map[string]any{"job_id": jid, "client": "CLIENT"}
	if !c37.feeAbsent[jid] {
		job["fee"] = fee
	}
	if state, ok := c37.states[jid]; ok {
		if state == "unreadable" {
			job["state"] = 7
		} else if state != "" {
			job["state"] = state
		}
	} else {
		job["state"] = "open"
	}
	return mustJSON(map[string]any{"job": job}), nil
}

// readCommittee is the assigned committee as the chain answers it.
func (c37 *c37Tables) readCommittee(jid string) ([]byte, error) {
	if c37.memberlessReads[jid] {
		return nil, fmt.Errorf("seed not revealed")
	}
	if c37.noMembers[jid] {
		return []byte(`{}`), nil
	}
	return mustJSON(map[string]any{"members": c37.committee}), nil
}

// c37Ask is the answer of one scenario: the status and the relay's stated reason.
type c37Ask struct {
	code int
	why  string
}

func TestAccessRequestPriceC37(t *testing.T) {
	// test_relay_access.py part 4 (C37): the payer's signature alone, the token alone, and nothing
	// else. The price is compared with the fee the chain holds; the job must still wait for its
	// request; the key must name a miner of the assigned committee; a refused deposit records no
	// digest, so the same signed message is accepted once the obstacle is gone.
	keys := newAccessKeys(t)
	c37 := newC37Tables([]string{"dm1honest", "dm1victim", "dm1third"})
	reg := newFakeRegistry(map[string]string{"dm1victim": keys.victim.address, "dm1honest": keys.miner.address})
	jobsTable := map[string]string{}
	for jid := range c37.feeds {
		jobsTable[jid] = keys.client.address
	}
	jobsTable["jobZero"] = keys.client.address
	jobs := newFakeJobs(jobsTable)
	token := strings.Repeat("t", 32)
	body := []byte(`{"client_eph_pk":"aa","nonce":"bb","ct":"p"}`)

	r, srv := accessRelay(t, "enforce", reg, token, func(r *relay) {
		r.cfg.requestPrice = 1000
		r.jobs = jobs
		r.jobDocReader = c37.readJob
		r.committeeReader = c37.readCommittee
	})
	height := uint64(0)
	clientSigned := func(key, miner string) map[string]string {
		height++
		return swHeaders(t, keys.client, "req", key, body, miner, height)
	}
	ask := func(name, key string, hdrs map[string]string, withToken bool) c37Ask {
		h := map[string]string{}
		for k, v := range hdrs {
			h[k] = v
		}
		if withToken {
			h["X-Dendra-Token"] = token
		}
		code, respBody, _ := postBody(t, srv.URL, "req/"+key, body, h)
		return c37Ask{code, whyOf(t, respBody)}
	}
	out := map[string]c37Ask{}
	k1 := "jobPaid1__dm1honest"
	h1 := clientSigned(k1, "dm1honest")
	out["signed"] = ask("signed", k1, h1, false)
	if code, respBody, _ := getBody(t, srv.URL, "req/"+k1, nil); code != http.StatusOK {
		t.Fatalf("the sealed request must read back with no secret: %d %s; deposit: %+v", code, respBody, out["signed"])
	}
	out["exact_replay"] = ask("exact_replay", k1, h1, false)
	for i := 0; i < 3; i++ {
		k := fmt.Sprintf("jobPaid5__dm1invented%d", i)
		out["invented_miner"] = ask("invented_miner", k, clientSigned(k, fmt.Sprintf("dm1invented%d", i)), false)
		if code, _, _ := getBody(t, srv.URL, "req/"+k, nil); code != http.StatusNotFound {
			t.Fatalf("nothing is stored under an invented miner: %d", code)
		}
	}
	out["other_member"] = ask("other_member", "jobPaid5__dm1third", clientSigned("jobPaid5__dm1third", "dm1third"), false)
	out["committee_absent"] = ask("committee_absent", "jobNoMembers__dm1honest", clientSigned("jobNoMembers__dm1honest", "dm1honest"), false)
	out["committee_unreadable"] = ask("committee_unreadable", "jobNoSeed__dm1honest", clientSigned("jobNoSeed__dm1honest", "dm1honest"), false)
	kf := "jobFlaky__dm1honest"
	hf := clientSigned(kf, "dm1honest")
	out["flaky_first"] = ask("flaky_first", kf, hf, false)
	out["flaky_retry_same_message"] = ask("flaky_retry_same_message", kf, hf, false)
	if code, _, _ := getBody(t, srv.URL, "req/"+kf, nil); code != http.StatusOK {
		t.Fatalf("the flaky request was not stored by its retry: %d", code)
	}
	// No attestation was deposited, so requiring it refuses before the digest is recorded.
	// Lifting the requirement lets the same message through.
	r.cfg.attestRequire = true
	ka := "jobAttest__dm1honest"
	ha := clientSigned(ka, "dm1honest")
	out["not_attested"] = ask("not_attested", ka, ha, false)
	r.cfg.attestRequire = false
	out["attest_lifted_same_message"] = ask("attest_lifted_same_message", ka, ha, false)
	out["token"] = ask("token", "jobPaid2__dm1honest", nil, true)
	out["neither"] = ask("neither", "jobPaid3__dm1honest", nil, false)
	out["stranger_key"] = ask("stranger_key", "jobPaid3__dm1honest",
		swHeaders(t, keys.stranger, "req", "jobPaid3__dm1honest", body, "dm1honest", 9000), false)
	out["operator_key"] = ask("operator_key", "jobPaid3__dm1honest",
		swHeaders(t, keys.miner, "req", "jobPaid3__dm1honest", body, "dm1honest", 9001), false)
	out["header_names_another_miner"] = ask("header_names_another_miner", "jobPaid3__dm1honest",
		clientSigned("jobPaid3__dm1honest", "dm1victim"), false)
	out["underpaid"] = ask("underpaid", "jobLow__dm1honest", clientSigned("jobLow__dm1honest", "dm1honest"), false)
	out["fee_absent"] = ask("fee_absent", "jobZero__dm1honest", clientSigned("jobZero__dm1honest", "dm1honest"), false)
	out["fee_unreadable"] = ask("fee_unreadable", "jobDark__dm1honest", clientSigned("jobDark__dm1honest", "dm1honest"), false)
	out["underpaid_with_token"] = ask("underpaid_with_token", "jobLow__dm1victim",
		clientSigned("jobLow__dm1victim", "dm1victim"), true)
	out["settled"] = ask("settled", "jobSettled__dm1honest", clientSigned("jobSettled__dm1honest", "dm1honest"), false)
	out["refunded"] = ask("refunded", "jobRefunded__dm1honest", clientSigned("jobRefunded__dm1honest", "dm1honest"), false)
	out["state_absent"] = ask("state_absent", "jobNoState__dm1honest", clientSigned("jobNoState__dm1honest", "dm1honest"), false)
	out["state_unreadable"] = ask("state_unreadable", "jobBadState__dm1honest", clientSigned("jobBadState__dm1honest", "dm1honest"), false)
	if code, _, _ := getBody(t, srv.URL, "req/jobSettled__dm1honest", nil); code != http.StatusNotFound {
		t.Fatalf("nothing is stored under the settled job: %d", code)
	}
	out["settled_with_token"] = ask("settled_with_token", "jobSettled__dm1victim",
		clientSigned("jobSettled__dm1victim", "dm1victim"), true)
	// An unknown route stays strict, signed or not.
	for name, path := range map[string]string{
		"route_req_one_segment": "req", "route_req_three_segments": "req/jobPaid4/dm1honest/x",
	} {
		if code, _, _ := postBody(t, srv.URL, path, body, clientSigned("jobPaid4__dm1honest", "dm1honest")); code != http.StatusUnauthorized {
			t.Fatalf("%s: %d, want 401 (an unknown route is strict)", name, code)
		}
	}
	if code, _, _ := postBody(t, srv.URL, "admin", body, nil); code != http.StatusUnauthorized {
		t.Fatalf("route_unknown: %d, want 401", code)
	}
	// The refusal codes of the scenarios, sorted, are the reference's table.
	var codes []string
	for code := range r.signRefusalsSnapshot() {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	wantCodes := "COMMITTEE_UNREADABLE,FEE_UNREADABLE,FOREIGN_CLIENT,JOB_NOT_OPEN,JOB_STATE_UNREADABLE," +
		"KEY_MISMATCH,NOT_ATTESTED,REPLAY,UNASSIGNED_MINER,UNDERPAID"
	if strings.Join(codes, ",") != wantCodes {
		t.Fatalf("refusals: %s", strings.Join(codes, ","))
	}
	counts := r.signStatsSnapshot()
	if counts.attributed != 4 || counts.requestRefused != 16 || counts.unattributed != 3 {
		t.Fatalf("C37 counters: attributed=%d request_refused=%d unattributed=%d", counts.attributed, counts.requestRefused, counts.unattributed)
	}

	expected := map[string]c37Ask{
		"signed":                     {http.StatusOK, ""},
		"token":                      {http.StatusOK, ""},
		"neither":                    {http.StatusUnauthorized, "unsigned"},
		"stranger_key":               {http.StatusUnauthorized, "FOREIGN_CLIENT"},
		"operator_key":               {http.StatusUnauthorized, "FOREIGN_CLIENT"},
		"header_names_another_miner": {http.StatusUnauthorized, "KEY_MISMATCH"},
		"underpaid":                  {http.StatusUnauthorized, "UNDERPAID"},
		"fee_absent":                 {http.StatusUnauthorized, "UNDERPAID"},
		"fee_unreadable":             {http.StatusUnauthorized, "FEE_UNREADABLE"},
		"underpaid_with_token":       {http.StatusOK, ""},
		"exact_replay":               {http.StatusUnauthorized, "REPLAY"},
		"invented_miner":             {http.StatusUnauthorized, "UNASSIGNED_MINER"},
		"other_member":               {http.StatusOK, ""},
		"committee_absent":           {http.StatusUnauthorized, "UNASSIGNED_MINER"},
		"committee_unreadable":       {http.StatusUnauthorized, "COMMITTEE_UNREADABLE"},
		"flaky_first":                {http.StatusUnauthorized, "FEE_UNREADABLE"},
		"flaky_retry_same_message":   {http.StatusOK, ""},
		"not_attested":               {http.StatusUnauthorized, "NOT_ATTESTED"},
		"attest_lifted_same_message": {http.StatusOK, ""},
		"settled":                    {http.StatusUnauthorized, "JOB_NOT_OPEN"},
		"refunded":                   {http.StatusUnauthorized, "JOB_NOT_OPEN"},
		"state_absent":               {http.StatusUnauthorized, "JOB_NOT_OPEN"},
		"state_unreadable":           {http.StatusUnauthorized, "JOB_STATE_UNREADABLE"},
		"settled_with_token":         {http.StatusOK, ""},
	}
	for name, want := range expected {
		if got := out[name]; got != want {
			t.Fatalf("%s: got %+v, want %+v", name, got, want)
		}
	}

	// The price unset: the signed path refuses by name, and the token path is what it was.
	_, srv2 := accessRelay(t, "enforce", reg, token, func(r *relay) {
		r.jobs = jobs
		r.jobDocReader = c37.readJob
		r.committeeReader = c37.readCommittee
	})
	h4 := clientSigned("jobPaid4__dm1honest", "dm1honest")
	if code, respBody, _ := postBody(t, srv2.URL, "req/jobPaid4__dm1honest", body, h4); code != http.StatusUnauthorized ||
		whyOf(t, respBody) != "PRICE_UNSET" {
		t.Fatalf("price unset, signed: %d %s", code, respBody)
	}
	if code, _, _ := postBody(t, srv2.URL, "req/jobPaid4__dm1honest", body, map[string]string{"X-Dendra-Token": token}); code != http.StatusOK {
		t.Fatalf("price unset, token: %d", code)
	}
	// enforce on a relay with no token configured: req keeps its old reading, other kinds refuse.
	r3, srv3 := accessRelay(t, "enforce", reg, "", func(r *relay) {
		r.cfg.requestPrice = 1000
		r.jobs = jobs
		r.jobDocReader = c37.readJob
		r.committeeReader = c37.readCommittee
	})
	_ = r3
	if code, _, _ := postBody(t, srv3.URL, "req/jobPaid4__dm1honest", body, nil); code != http.StatusOK {
		t.Fatalf("enforce with no token, unsigned req: %d", code)
	}
	if code, respBody, _ := postBody(t, srv3.URL, "res/jobPaid4__dm1honest", body, nil); code != http.StatusUnauthorized ||
		whyOf(t, respBody) != "unsigned" {
		t.Fatalf("enforce with no token, unsigned res: %d %s", code, respBody)
	}
	// The joiner's path: the relay holds the operator's token, and this loop never sends it.
	_, srv4 := accessRelay(t, "enforce", reg, token, func(r *relay) {
		r.cfg.requestPrice = 1000
		r.jobs = jobs
		r.jobDocReader = c37.readJob
		r.committeeReader = c37.readCommittee
	})
	kj := "jobPaid3__dm1victim"
	if code, _, _ := getBody(t, srv4.URL, "list", nil); code != http.StatusOK {
		t.Fatalf("GET /list: %d", code)
	}
	if code, _, _ := postBody(t, srv4.URL, "req/"+kj, body, clientSigned(kj, "dm1victim")); code != http.StatusOK {
		t.Fatalf("the client deposits its signed request: %d", code)
	}
	_, listBody, _ := getBody(t, srv4.URL, "list?suffix=__dm1victim", nil)
	var slice map[string][]string
	json.Unmarshal(listBody, &slice)
	found := false
	for _, k := range slice["req"] {
		if k == kj {
			found = true
		}
	}
	if !found {
		t.Fatalf("the miner does not see the request in its slice")
	}
	ans := []byte(`{"nonce":"ee","ct":"the sealed answer"}`)
	if code, _, _ := postBody(t, srv4.URL, "res/"+kj, ans,
		swHeaders(t, keys.victim, "res", kj, ans, "dm1victim", 9500)); code != http.StatusOK {
		t.Fatalf("the operator deposits the sealed answer: %d", code)
	}
	if code, got, _ := getBody(t, srv4.URL, "res/"+kj, nil); code != http.StatusOK || string(got) != string(ans) {
		t.Fatalf("the client reads the sealed answer with no secret: %d", code)
	}
}
