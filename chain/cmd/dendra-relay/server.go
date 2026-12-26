package main

// The HTTP half of the relay: routes, the per-route policy, the token, the rate limit, the signed
// writes, and the answers of the store.
//
// The routes do not share a threat model, so they do not share a policy. Reading ciphertext is
// open: the bodies are sealed to a key anchored on chain, and a substitution at the relay achieves
// nothing. Writing needs a named writer: a signature the registry can attribute, or the shared
// token as the transition path. The work queue stays open to read, since it is how a miner learns
// a job is waiting for it, and the chain already serves its content to anyone; writing it takes
// the token. An unknown route takes the strictest policy, so a path nobody anticipated inherits
// the permissions of nothing.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// Header names of a signed write. The address is never sent: the relay derives it from the key.
const (
	headerMiner  = "X-Dendra-Miner"
	headerHeight = "X-Dendra-Height"
	headerPubkey = "X-Dendra-Pubkey"
	headerSig    = "X-Dendra-Sig"
	headerAcct   = "X-Dendra-Acct"
	headerSeq    = "X-Dendra-Seq"
)

// signedHeaders is every header the relay needs, named once, so a partial set is refused by name.
var signedHeaders = []string{headerMiner, headerHeight, headerPubkey, headerSig, headerAcct, headerSeq}

// listSuffixHeader echoes the suffix the relay applied. A 200 without it means the filter was not
// applied, and the client then filters what it got and says so.
const listSuffixHeader = "X-Dendra-List-Suffix"

// suffixForm is the one parameter /list reads: once, 1 to 128 characters of this class.
var suffixForm = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// The two refusal words of a bad key binding, named like the reasons the write verdict returns,
// since they land in the same counter and the same refusal body.
const (
	reasonKeyMismatch      = "KEY_MISMATCH"
	reasonEmptyAttribution = "EMPTY_ATTRIBUTION"
)

// whyHeld is the word of a replayed write whose bytes the relay already holds.
const whyHeld = "held"

// heldReplayKinds are the kinds whose exact replay is answered as done while the relay holds the
// same bytes. A miner signs them at height 0, so a restart or a lost answer sends the same message
// again, and installed kits retry a 401 without end. req (money) and the attestation kinds keep
// the refusal.
var heldReplayKinds = map[string]bool{"pub": true, "res": true, "reveal": true}

// forgetKinds are the kinds whose digest is forgotten when the store could not take the deposit
// (503, 507): nothing was written, and the miner sends the same message again. Both are write-once,
// so the message can only fill a key that is free. A replaceable kind is not listed: an old pub
// could come back over a newer one. Nor is req (money).
var forgetKinds = map[string]bool{"res": true, "reveal": true}

// The policy classes of the routes.
const (
	policyOpen          = "open"
	policyToken         = "token"
	policySignedOrToken = "signed-or-token"
)

// signStats are the counters of the signed-write path. signed_ok keeps its meaning across modes:
// the signature verified, whatever the attribution and the price said after it.
type signStatSet struct {
	signedOK       int64
	signedKO       int64
	unsigned       int64
	attributed     int64
	unattributed   int64
	staleKit       int64
	requestRefused int64
}

// conflictErr marks a deposit refused by write-once: a different content offered for a key that
// already holds a sealed artifact.
type conflictErr struct{ msg string }

func (e conflictErr) Error() string { return e.msg }

// storeFullErr marks a deposit refused by the byte budget.
type storeFullErr struct{ msg string }

func (e storeFullErr) Error() string { return e.msg }

// relay holds everything the routes touch, so the tests can build one with an injected clock, an
// injected registry and a store in a temporary directory.
type relay struct {
	cfg        config
	store      *storeSet
	disk       *DiskStore
	listCache  *listCache
	counters   *counterSet
	antireplay *Antireplay
	admissions binaryAdmissions
	waits      *waitBook
	live       *liveBook

	registry        MinerRegistry
	jobs            JobRegistry
	jobDocReader    func(jid string) ([]byte, error)
	committeeReader func(jid string) ([]byte, error)

	now func() float64
	t0  float64

	mu         sync.Mutex // guards rate, prevHits, regAttempt, signStats, signRefusals
	rate       map[string][]float64
	prevHits   int64
	regAttempt map[string]float64

	signStats        signStatSet
	signRefusals     map[string]int64
	signRefusalOrder []string
}

// newRelay builds a relay from a loaded config. The caller boots the store separately, so a broken
// store is a startup refusal rather than a silent memory relay.
func newRelay(cfg config) *relay {
	clock := timeNowSeconds
	r := &relay{
		cfg:          cfg,
		admissions:   binaryAdmissions{miners: make(map[string]binarySession)},
		store:        newStoreSet(),
		listCache:    newListCache(),
		counters:     newCounterSet(),
		waits:        newWaitBook(),
		live:         newLiveBook(),
		now:          clock,
		t0:           clock(),
		rate:         map[string][]float64{},
		regAttempt:   map[string]float64{},
		signRefusals: map[string]int64{},
	}
	ar, err := newAntireplay(clock, cfg.retention, antireplayWindow)
	if err != nil {
		// The retention passed the floor in the config, so this construction cannot fail; a broken
		// guard is refused loudly rather than swapped for a permissive one.
		panic(fmt.Sprintf("relay: the replay guard refused its construction: %v", err))
	}
	r.antireplay = ar
	return r
}

// bootStore opens the disk store and reloads the RAM cache from it. FIFO order is rebuilt from
// each record's persisted rank, so eviction stays oldest first after a restart. Nothing is
// discarded for being over the budget; the next deposit is refused instead.
func (s *relay) bootStore() (map[string]int, error) {
	s.disk = nil
	disk, err := openDiskStore(s.cfg.storeDir, storeKinds)
	if err != nil {
		return nil, err
	}
	s.disk = disk
	loaded := disk.load(s.cfg.retention, s.now())
	stats := map[string]int{}
	s.store.mu.Lock()
	s.store.alarmed = map[string]bool{}
	for _, kind := range storeKinds {
		items := loaded[kind]
		ks := newKindStore()
		used := int64(0)
		for _, it := range items {
			ks.set(it.key, it.data, it.ts)
			used += costOf(it.key, it.data)
		}
		s.store.kinds[kind] = ks
		s.store.used[kind] = used
		if fill(used, s.cfg.kindBudget) >= fillAlarm {
			// Said by the startup banner, so the first deposit does not say it a second time.
			s.store.alarmed[kind] = true
		}
		stats[kind] = ks.len()
	}
	// A reload replaces every key: a /list body cached before it is void.
	s.store.bump()
	s.store.mu.Unlock()
	return stats, nil
}

// refusalBody is the bytes of a refusal: error, the extra fields, and help last when a link is
// given. The order is the reference's, so a byte bench reads the same document.
func refusalBody(errorWord string, fields ...string) []byte {
	m := newOrderedMap()
	m.set("error", errorWord)
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i+1] != "" {
			m.set(fields[i], fields[i+1])
		}
	}
	var buf strings.Builder
	m.marshal(&buf)
	return []byte(buf.String())
}

// relayRefusalHelp extends the verdict table with the words this layer adds. A reason that is not
// listed gets no link, and the table test fails on the gap instead of the relay inventing one.
func relayRefusalHelp() map[string]string {
	table := make(map[string]string, len(refusalHelp)+10)
	for k, v := range refusalHelp {
		table[k] = v
	}
	for _, w := range []string{"off", "unsigned", "malformed", reasonKeyMismatch, reasonEmptyAttribution, reasonPriceUnset, reasonUnderpaid,
		reasonFeeUnreadable, reasonUnassignedMiner, reasonCommitteeUnread, reasonNotAttested,
		reasonJobNotOpen, reasonJobStateUnread} {
		table[w] = helpRelayRefusals
	}
	return table
}

// helpForWhy is the address that explains a refusal, from the reason word that starts its why.
func (s *relay) helpForWhy(why string) string {
	word := why
	if i := strings.IndexByte(why, ' '); i >= 0 {
		word = why[:i]
	}
	return helpFor(word, relayRefusalHelp())
}

// send writes one response and counts it. The counting lives here so no branch can forget it:
// every response passes through this one place, except the pieces of an answer (answerLive).
func (s *relay) send(w http.ResponseWriter, code int, body []byte, headers ...string) {
	s.counters.add(fmt.Sprintf("http_%d", code), 1)
	s.reply(w, code, body, headers...)
}

// reply writes one response.
func (s *relay) reply(w http.ResponseWriter, code int, body []byte, headers ...string) {
	h := w.Header()
	if code != http.StatusNotModified {
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	w.WriteHeader(code)
	if len(body) > 0 && code != http.StatusNotModified {
		_, _ = w.Write(body) // #nosec G705 -- the content type above is JSON, never a page
	}
}

// routeParts splits the request target. The query is set aside before the policy is decided, so
// the filtered queue reaches the policy of the queue it filters, and only the query is taken off.
func routeParts(target string) ([]string, string) {
	path, query, _ := strings.Cut(target, "?")
	var parts []string
	for _, p := range strings.Split(strings.Trim(path, "/"), "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts, query
}

// clientIP is the address the rate limit keys on: the socket's, unless the peer is the one trusted proxy
// (DENDRA_TRUSTED_PROXY). From that peer only, the last X-Forwarded-For entry, the one the proxy appended; the
// entries before it are whatever the client wrote. A header from any other peer is ignored.
func (s *relay) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if s.cfg.trustedProxy == nil || !s.cfg.trustedProxy.Equal(net.ParseIP(host)) {
		return host
	}
	// Every line of the header, in order: a proxy that adds its own line appends the last entry too.
	xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	parts := strings.Split(xff, ",")
	if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
		return last
	}
	return host
}

// authed answers whether the request carries a valid token. No token configured: local mode, no
// authentication. Both tokens are always compared, so the response time does not depend on which
// one was presented; every use of the previous token is counted, which tells when the rotation can
// be closed.
func (s *relay) authed(r *http.Request) bool {
	if s.cfg.token == "" {
		return true
	}
	got := r.Header.Get("X-Dendra-Token")
	cur := subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.token)) == 1
	prev := false
	if s.cfg.tokenPrev != "" {
		prev = subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.tokenPrev)) == 1
	}
	if prev && !cur {
		s.mu.Lock()
		s.prevHits++
		n := s.prevHits
		s.mu.Unlock()
		if n == 1 || n == 10 || n == 100 || n%500 == 0 {
			// No peer address here: the relay journals no client address (pseudonymous usage). The
			// counter alone says when the rotation can be closed.
			fmt.Fprintf(os.Stdout, "[relay] previous token still in use (%d requests) - "+
				"a client is not migrated. Do not remove DENDRA_RELAY_TOKEN_PREV while this counter keeps rising.\n",
				n)
		}
	}
	return cur || prev
}

// carriesToken says whether the request shows a valid token. A relay without a token knows none, so
// nobody is favoured there, where authed lets everyone in.
func (s *relay) carriesToken(r *http.Request) bool {
	got := []byte(r.Header.Get("X-Dendra-Token"))
	cur := subtle.ConstantTimeCompare(got, []byte(s.cfg.token)) == 1 && s.cfg.token != ""
	prev := subtle.ConstantTimeCompare(got, []byte(s.cfg.tokenPrev)) == 1 && s.cfg.tokenPrev != ""
	return cur || prev
}

// rateOK is the sliding window per address. It applies to every route but the pieces of an answer,
// which have their own (liveBook.allowed): opening a route removes the need for a secret, never the
// need for a bound. A held request counts once, when it arrives.
func (s *relay) rateOK(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return withinWindow(s.rate, ip, s.now(), s.cfg.rateMax, s.cfg.rateWindow)
}

// withinWindow counts one request of an address in a sliding window, or refuses it. The table
// purges itself, so a stream of addresses cannot grow it without end. The caller holds the lock of
// the table.
func withinWindow(rate map[string][]float64, ip string, now float64, limit int, window float64) bool {
	dq := rate[ip]
	kept := dq[:0]
	for _, t := range dq {
		if !(now-t > window) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		rate[ip] = kept
		return false
	}
	kept = append(kept, now)
	rate[ip] = kept
	if len(rate) > 8192 {
		for k, v := range rate {
			if len(v) == 0 || now-v[len(v)-1] > window {
				delete(rate, k)
			}
			if len(rate) <= 8192-4096 {
				break
			}
		}
	}
	return true
}

// trackedIPs is the size of the rate table, for /stats.
func (s *relay) trackedIPs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rate)
}

// prevUses is the count of previous-token uses, for /stats.
func (s *relay) prevUses() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prevHits
}

// signStatsSnapshot copies the signed-write counters under the lock, for /stats.
func (s *relay) signStatsSnapshot() signStatSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signStats
}

// signRefusalsSnapshot copies the refusal table under the lock, for /stats.
func (s *relay) signRefusalsSnapshot() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int64, len(s.signRefusals))
	for k, v := range s.signRefusals {
		out[k] = v
	}
	return out
}

// policy answers the access class of one route. Unknown routes get the strictest one, and an
// unqualified open would hand POST /list the permission of its GET, so the method answers too.
func (s *relay) policy(parts []string, method string) string {
	if len(parts) == 1 && parts[0] == "request-price" && method == http.MethodGet {
		return policyOpen
	}
	if len(parts) > 0 && parts[0] == "list" {
		if method == http.MethodGet {
			return policyOpen
		}
		return policyToken
	}
	if len(parts) > 0 && parts[0] == "stats" {
		return policyToken
	}
	if len(parts) == 2 && parts[0] == "admission" && (method == http.MethodGet || method == http.MethodPost) {
		// The challenge is public. The proof always needs the registered operator's signature.
		return policyOpen
	}
	if len(parts) == 2 {
		if _, ok := s.store.kinds[parts[0]]; ok {
			if method == http.MethodGet {
				return policyOpen
			}
			if signedKinds[parts[0]] {
				return policySignedOrToken
			}
			return policyToken
		}
	}
	return policyToken
}

// guard applies the rate limit and the authentication. A false answer has already been sent.
func (s *relay) guard(w http.ResponseWriter, r *http.Request, policy string) bool {
	if !s.rateOK(s.clientIP(r)) {
		s.send(w, http.StatusTooManyRequests, refusalBody("rate limited", helpField, helpRelayRefusals))
		return false
	}
	if policy == policyOpen {
		return true
	}
	if !s.authed(r) {
		s.send(w, http.StatusUnauthorized, refusalBody("unauthorized (X-Dendra-Token)", helpField, helpRelayRefusals))
		return false
	}
	return true
}

// refreshCache is the best-effort refresh of one registry copy, with the floor between two
// attempts: a stream of invented identifiers earns one read of the chain gateway per retry
// period, never one per request. A fresh copy is not re-read, except on an unknown miner, whose
// bootstrap deposits were lost until the copy learned it.
func (s *relay) refreshCache(state func() RegState, doRefresh func() bool, name string, unknownMiner bool) bool {
	if state == nil || s.cfg.registryURL == "" {
		return false
	}
	if !unknownMiner && state() == Fees {
		return false
	}
	now := s.now()
	s.mu.Lock()
	if now-s.regAttempt[name] < registryRetry {
		s.mu.Unlock()
		return false
	}
	s.regAttempt[name] = now
	s.mu.Unlock()
	if unknownMiner {
		s.counters.add("registry_reread_unknown_miner", 1)
	}
	doRefresh()
	return true
}

// refreshRegistry and refreshJobs adapt the injected registries to the refresh floor. A registry
// without a refresh method is left alone: the tests inject tables that never change.
func (s *relay) refreshRegistry(unknownMiner bool) bool {
	type refreshable interface {
		refresh() bool
	}
	type statable interface {
		state() RegState
	}
	st, ok1 := s.registry.(statable)
	rf, ok2 := s.registry.(refreshable)
	if !ok1 || !ok2 {
		return false
	}
	return s.refreshCache(st.state, rf.refresh, "miner", unknownMiner)
}

func (s *relay) refreshJobs() bool {
	type refreshable interface {
		refresh() bool
	}
	type statable interface {
		state() RegState
	}
	st, ok1 := s.jobs.(statable)
	rf, ok2 := s.jobs.(refreshable)
	if !ok1 || !ok2 {
		return false
	}
	return s.refreshCache(st.state, rf.refresh, "job", false)
}

// bumpSign applies one counter change under the sign lock.
func (s *relay) bumpSign(f func(*signStatSet)) {
	s.mu.Lock()
	f(&s.signStats)
	s.mu.Unlock()
}

// addRefusal counts one refusal under its reason.
func (s *relay) addRefusal(reason string) {
	s.mu.Lock()
	if _, ok := s.signRefusals[reason]; !ok {
		s.signRefusalOrder = append(s.signRefusalOrder, reason)
	}
	s.signRefusals[reason]++
	s.mu.Unlock()
}

// verifyWriteRequest is the guard of a signed write: the four stages plus the counters and the
// refusal words the route layer adds. The address, when it answers one, is the one the chain names
// for this deposit key. The digest, when it answers one, is the one this very request recorded in
// the replay guard.
func (s *relay) verifyWriteRequest(r *http.Request, kind, key string, body []byte) (string, string, []byte) {
	if s.cfg.signMode == "off" && kind != "admission" {
		return "", "off", nil
	}
	var missing []string
	for _, h := range signedHeaders {
		if r.Header.Get(h) == "" {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 {
		s.bumpSign(func(st *signStatSet) { st.unsigned++ })
		// Named, rather than "invalid signature": an operator whose client is only too old reads
		// which field is absent instead of searching through its key material.
		return "", "unsigned (missing: " + strings.Join(missing, ", ") + ")", nil
	}
	pub, errPub := b64Strict(r.Header.Get(headerPubkey))
	sig, errSig := b64Strict(r.Header.Get(headerSig))
	miner := r.Header.Get(headerMiner)
	acct := r.Header.Get(headerAcct)
	seq := r.Header.Get(headerSeq)
	height, heightRange, errHeight := parseHeaderHeight(r.Header.Get(headerHeight))
	if errPub != nil || errSig != nil || errHeight != nil {
		s.bumpSign(func(st *signStatSet) { st.signedKO++ })
		if errPub != nil || errSig != nil {
			return "", "malformed (Error)", nil
		}
		return "", "malformed (ValueError)", nil
	}
	verif := carrierVerifier(acct, seq, domainChainID)

	// The two names this deposit carries must be one name: a registered operator could otherwise
	// deposit under another miner's key, be correctly attributed to itself, and take the key its
	// owner needs, which write-once would then lock. The shape of a deposit key is route knowledge,
	// so the comparison lives here rather than in the verdict.
	target := minerNamedByKey(kind, key)
	if target == "" || target != miner {
		s.bumpSign(func(st *signStatSet) { st.signedKO++ })
		s.addRefusal(reasonKeyMismatch)
		targetRepr := pyRepr(target, 0)
		if !keyIsTheMiner[kind] && !strings.Contains(key, "__") {
			targetRepr = "None"
		}
		return "", fmt.Sprintf("%s (the key files this deposit under %s, the header announces %s)",
			reasonKeyMismatch, targetRepr, pyRepr(miner, 0)), nil
	}

	s.refreshRegistry(false)
	if kind != "admission" {
		s.refreshJobs()
	}

	// head=nil: the relay has no chain head, so the replay guard runs in its degraded mode, since
	// a halted chain must not destroy audit evidence.
	var head *uint64
	var kitFloor int64
	if kf, _ := floorInForce(s.cfg.kit.floor, s.cfg.kit.deadlineTS, s.now()); kf != 0 {
		kitFloor = kf
	}
	var guard replayGuard = s.antireplay
	if kind == "req" {
		guard = &preReplayGuard{relay: s, antireplay: s.antireplay, key: key}
	} else if kind == "admission" {
		guard = binaryProof{relay: s, miner: key, body: body}
	}

	doVerify := func() writeResult {
		if heightRange != "" && len(pub) == 33 && len(sig) > 0 {
			return writeResult{reason: reasonMalformed, detail: "canonical message impossible: height out of U64 range: " + heightRange}
		}
		return s.verifyWrite(kind, key, body, miner, height, pub, sig, verif,
			s.registry, s.jobs, head, kitFloor, kind == "admission", guard)
	}
	res := doVerify()
	// A miner the copy does not know may have registered since the last read: one re-read, under
	// the retry floor, then the same verdict again. The first verdict stopped at attribution, so
	// nothing was written and the second pass is the first that can reach the replay guard.
	if !res.accepted && res.reason == reasonUnknownMiner && s.refreshRegistry(true) {
		res = doVerify()
	}

	if res.accepted {
		address := res.attributedTo()
		s.bumpSign(func(st *signStatSet) { st.signedOK++ })
		if address == "" {
			// An acceptance without an address is not an attribution: the empty string would slip
			// past a comparison with none.
			s.bumpSign(func(st *signStatSet) { st.unattributed++ })
			s.addRefusal(reasonEmptyAttribution)
			return "", fmt.Sprintf("%s (accepted with no address for role %s)", reasonEmptyAttribution, pyRepr(res.role, 0)), nil
		}
		s.bumpSign(func(st *signStatSet) { st.attributed++ })
		if kind == "admission" {
			return address, res.detail, nil
		}
		return address, "signed", res.digest
	}
	if res.reason == reasonReplay && heldReplayKinds[kind] && s.holds(kind, key, body) {
		// The guard is the last stage, so this write is signed, attributed and above the kit floor.
		if address := res.attributedTo(); address != "" {
			s.bumpSign(func(st *signStatSet) { st.signedOK++; st.attributed++ })
			return address, whyHeld, nil
		}
	}
	s.addRefusal(res.reason)
	switch res.reason {
	case reasonMalformed, reasonInvalidSignature, reasonUnreadableHeight:
		s.bumpSign(func(st *signStatSet) { st.signedKO++ })
	case reasonStaleKit:
		// Verified and attributed, refused on the kit floor: its own counter, so unattributed keeps
		// naming writes filed under a name that is not the writer's.
		s.bumpSign(func(st *signStatSet) { st.signedOK++; st.staleKit++ })
	default:
		if kind == "req" && requestRefusals[res.reason] {
			// Verified and attributed to the payer, refused on what the job paid or where it is
			// filed.
			s.bumpSign(func(st *signStatSet) { st.signedOK++; st.requestRefused++ })
		} else if kind == "admission" && res.reason == reasonNotAttested {
			// A refused measurement still belongs to the operator who signed it.
			s.bumpSign(func(st *signStatSet) { st.signedOK++; st.attributed++ })
		} else {
			// The signature verified and the binding refused. Counting this as a bad signature
			// would send an operator to check its key material over a write filed under a name
			// that is not its own.
			s.bumpSign(func(st *signStatSet) { st.signedOK++; st.unattributed++ })
		}
	}
	detail := res.detail
	if runes := []rune(detail); len(runes) > 120 {
		// The reference truncates by characters, so a multi-byte detail cuts at the same place.
		detail = string(runes[:120])
	}
	return "", fmt.Sprintf("%s (%s)", res.reason, detail), nil
}

// put is a deposit: disk first, then RAM. If the disk write fails, nothing lands in RAM and the
// error propagates as a 503: a deposit accepted without persistence would answer ok to a miner
// whose reveal is not safe. The write-once guard lives here, since this is the only function that
// writes, so a caller added later inherits it instead of having to remember it.
func (s *relay) put(kind, key string, data []byte) error {
	if s.disk == nil {
		return fmt.Errorf("%w: store not opened", errStoreUnavailable)
	}
	now := s.now()
	var evicted []string
	var said string
	s.store.mu.Lock()
	ks := s.store.kinds[kind]
	// Eviction by age, and by age only: the order is the deposit order, so the walk stops at the
	// first entry that is still young.
	for ks.len() > 0 {
		keys := ks.keys()
		k0 := keys[0]
		if now-ks.entries[k0].ts <= s.cfg.retention {
			break
		}
		s.store.used[kind] -= costOf(k0, ks.entries[k0].data)
		ks.delete(k0)
		evicted = append(evicted, k0)
	}
	if len(evicted) > 0 {
		// Bumped here and not only by the write below: a deposit that ends in 409, 507 or an
		// identical-bytes retry still evicted these keys.
		s.store.bump()
		said = s.fillTransitionLocked(kind)
		// The files go in the same critical section as their entries. Once the lock is released, a
		// deposit of an evicted key writes a new file under the same name, and a removal made after
		// it would erase that file while its entry stays in RAM, lost at the next restart.
		for _, k := range evicted {
			s.disk.remove(kind, k)
		}
	}
	s.store.mu.Unlock()
	if said != "" {
		fmt.Fprintln(os.Stdout, said)
	}
	if len(evicted) > 0 {
		s.counters.add("evictions_age", int64(len(evicted)))
	}

	// Check and write under the same lock, or the write-once guard does not hold: two deposits of
	// different bytes on the same fresh key could both see it free. The disk write stays inside
	// the critical section for the same reason; concurrent deposits then serialise on one write,
	// which a handful of artifacts per job can afford.
	s.store.mu.Lock()
	ks = s.store.kinds[kind]
	stored, hasStored := ks.get(key)
	if isWriteOnce(kind) && hasStored {
		// Two outcomes: identical bytes change nothing, and a worker whose first ok was lost on
		// the way back is not stranded. Different bytes are refused, whoever writes: the chain
		// keeps only a hash of this artifact, and replacing it would leave the audit nothing to
		// conclude on.
		if string(stored) == string(data) {
			s.store.mu.Unlock()
			return nil
		}
		s.store.mu.Unlock()
		return conflictErr{fmt.Sprintf("%s/%s: this key already holds a sealed artifact and the deposit carries "+
			"different bytes. Refused rather than replaced - the chain keeps only a hash of it, so "+
			"an audit that loses it can never conclude and its fee stays held for good.", kind, key)}
	}
	cost := costOf(key, data)
	after := s.store.used[kind]
	if hasStored {
		after -= costOf(key, stored)
	}
	after += cost
	if after > s.cfg.kindBudget && after > s.store.used[kind] {
		s.store.mu.Unlock()
		return storeFullErr{fmt.Sprintf("%s: budget of %d bytes reached (%d held, this deposit costs %d) and none "+
			"has outlived the retention window (%gs) - deposit refused rather than erasing evidence "+
			"that is still useful", kind, s.cfg.kindBudget, s.store.used[kind], cost, s.cfg.retention)}
	}
	if err := s.disk.write(kind, key, data, "", now); err != nil {
		s.store.mu.Unlock()
		return err
	}
	ks.set(key, data, now)
	s.store.used[kind] = after
	s.store.bump()
	said = s.fillTransitionLocked(kind)
	s.store.mu.Unlock()
	if said != "" {
		fmt.Fprintln(os.Stdout, said)
	}
	return nil
}

// fillTransitionLocked is the line to log when a kind crosses the alarm, said once per crossing
// and taken back once the fill falls under the rearm line: a fill hovering on the threshold must
// not write a line per deposit, and a fill that came back down must not leave the last word to an
// alarm that is over. Only the category and the numbers, never a key. The caller holds the store
// lock.
func (s *relay) fillTransitionLocked(kind string) string {
	f := fill(s.store.used[kind], s.cfg.kindBudget)
	if f >= fillAlarm && !s.store.alarmed[kind] {
		s.store.alarmed[kind] = true
		return fmt.Sprintf("[relay] store alarm: kind %s holds %d of %d bytes (%.0f%%, threshold %.0f%%). "+
			"Past the budget every new %s deposit is refused (507) until entries age out (%gs). Raise "+
			"DENDRA_RELAY_KIND_BUDGET_MIB, or find who is filling it: /stats counts per code.",
			kind, s.store.used[kind], s.cfg.kindBudget, f*100, fillAlarm*100, kind, s.cfg.retention)
	}
	if f < fillRearm && s.store.alarmed[kind] {
		delete(s.store.alarmed, kind)
		return fmt.Sprintf("[relay] store alarm over: kind %s is back to %.0f%% of its budget.", kind, f*100)
	}
	return ""
}

// startupAlarmLines names every kind reloaded above the alarm. The boot marked them as said, so
// the first deposit after the restart does not say it a second time.
func (s *relay) startupAlarmLines() []string {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	var lines []string
	for _, kind := range storeKinds {
		if s.store.alarmed[kind] {
			f := fill(s.store.used[kind], s.cfg.kindBudget)
			lines = append(lines, fmt.Sprintf("[relay] store alarm at startup: kind %s reloaded at %.0f%% of its budget",
				kind, f*100))
		}
	}
	return lines
}

// holds says whether the relay holds exactly these bytes under this key. An absent key holds
// nothing, not even an empty body.
func (s *relay) holds(kind, key string, data []byte) bool {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	stored, ok := s.store.kinds[kind].get(key)
	return ok && string(stored) == string(data)
}

// get reads one deposit from the hot cache.
func (s *relay) get(kind, key string) []byte {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	data, ok := s.store.kinds[kind].get(key)
	if !ok {
		return nil
	}
	return data
}

// snapshotKeys copies the keys of every kind under the store lock: every kind is named, even
// empty, so a reader tells "read, and nothing for me" from "nothing was read".
func (s *relay) snapshotKeys(suffix string) map[string][]string {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	out := make(map[string][]string, len(s.store.kinds))
	for kind, ks := range s.store.kinds {
		keys := ks.keys()
		if suffix != "" {
			filtered := make([]string, 0, len(keys))
			for _, k := range keys {
				if strings.HasSuffix(k, suffix) {
					filtered = append(filtered, k)
				}
			}
			keys = filtered
		}
		out[kind] = keys
	}
	return out
}

// listSuffix reads the one parameter /list understands. An empty query is no filter; anything the
// route does not read is refused, never ignored, which would hand the full queue to a caller that
// believes it asked for a slice.
func listSuffix(query string) (string, string) {
	if query == "" {
		return "", ""
	}
	fields := strings.Split(query, "&")
	if len(fields) > 4 {
		return "", "unreadable query string"
	}
	seen := map[string][]string{}
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return "", "unreadable query string"
		}
		decoded := queryUnescape(v)
		k = queryUnescape(k)
		seen[k] = append(seen[k], decoded)
	}
	for k := range seen {
		if k != "suffix" {
			return "", "/list reads one parameter, `suffix`, and nothing else"
		}
	}
	vals := seen["suffix"]
	if len(vals) != 1 || !suffixForm.MatchString(vals[0]) {
		return "", "`suffix` must appear once, 1 to 128 characters of [A-Za-z0-9_.:-]"
	}
	return vals[0], ""
}

// ServeHTTP is the routing entry: POST and GET over the same policy. Any other method takes the
// strictest route class, and a path it does not know answers as a route it does not serve.
func (s *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts, query := routeParts(r.URL.RequestURI())
	pieces := len(parts) == 2 && parts[0] == live.Route
	switch r.Method {
	case http.MethodPost:
		if pieces {
			s.postPiece(w, r, parts[1], query)
			return
		}
		s.doPost(w, r, parts, query)
	case http.MethodGet:
		if pieces {
			s.readPieces(w, r, parts[1], query)
			return
		}
		s.doGet(w, r, parts, query)
	default:
		unsupportedMethod(w, r)
	}
}

// doPost carries every write. The signature is checked before the store is touched, so a deposit
// that will be refused fills neither the disk nor the digest set.
func (s *relay) doPost(w http.ResponseWriter, r *http.Request, parts []string, query string) {
	pol := s.policy(parts, http.MethodPost)
	// A signed write needs no shared secret, so for signed-or-token the token check waits until it
	// is known whether the deposit is signed: running it first would make the token mandatory.
	guardPolicy := pol
	if pol == policySignedOrToken {
		guardPolicy = policyOpen
	}
	if !s.guard(w, r, guardPolicy) {
		return
	}
	// No write reads a parameter: ignoring one would file the request under a key the sender did
	// not write.
	if query != "" {
		s.send(w, http.StatusBadRequest, []byte(`{"error":"a write takes no query parameter"}`))
		return
	}
	// The declared length is the bound, read the way the reference reads it: an absent or broken
	// header is a body of nothing, and a negative or oversized one is refused before any read.
	n, err := strconv.Atoi(r.Header.Get("Content-Length"))
	if err != nil {
		n = 0
	}
	if n < 0 || n > maxBody {
		s.send(w, http.StatusRequestEntityTooLarge, []byte(`{"error":"body too large"}`))
		return
	}
	var data []byte
	if n > 0 {
		data = make([]byte, n)
		if _, err := io.ReadFull(r.Body, data); err != nil {
			s.send(w, http.StatusBadRequest, []byte(`{"error":"body"}`))
			return
		}
	}
	if len(parts) != 2 {
		s.send(w, http.StatusNotFound, []byte(`{"error":"route"}`))
		return
	}
	if parts[0] == "admission" {
		writer, why, _ := s.verifyWriteRequest(r, parts[0], parts[1], data)
		fmt.Printf("[relay] binary admission mode=%s miner=%.128q proof=%.256q\n", s.cfg.binary.mode, parts[1], why)
		if writer == "" {
			s.send(w, http.StatusForbidden, mustJSON(map[string]string{"error": why}))
			return
		}
		s.send(w, http.StatusOK, []byte(`{"ok":true}`))
		return
	}
	if _, ok := s.store.kinds[parts[0]]; !ok {
		s.send(w, http.StatusNotFound, []byte(`{"error":"route"}`))
		return
	}
	writer, sigWhy, digest := s.verifyWriteRequest(r, parts[0], parts[1], data)
	if writer != "" && sigWhy == whyHeld {
		// Nothing is written: the age of what is held does not restart.
		s.send(w, http.StatusOK, []byte(`{"ok":true,"held":true}`))
		return
	}
	if pol == policySignedOrToken {
		// An attributed write is stronger than the shared token, so it stands alone: a signature
		// only proves that someone holds a private key, and what names a writer is the registry
		// comparison. Under enforce the fallback needs a token configured and presented, which a
		// relay without a token would otherwise never refuse. req keeps the reading it had as a
		// token route in every mode, so adding the signature path changes nothing for the gateway.
		tokenFallback := false
		if s.cfg.signMode == "enforce" && parts[0] != "req" {
			tokenFallback = s.cfg.token != "" && s.authed(r)
		} else {
			tokenFallback = s.authed(r)
		}
		if writer == "" && !tokenFallback {
			how := "sign this deposit with the key of the operator this miner is " +
				"registered under, or send X-Dendra-Token"
			if parts[0] == "req" {
				how = "sign this deposit with the key that paid for the job, over an open job " +
					"that escrowed at least the relay's request price, under a miner of the " +
					"job's assigned committee, or send X-Dendra-Token"
			}
			body := newOrderedMap()
			body.set("error", "unauthorized")
			body.set("why", sigWhy)
			body.set("how", how)
			if link := s.helpForWhy(sigWhy); link != "" {
				body.set(helpField, link)
			}
			var buf strings.Builder
			body.marshal(&buf)
			s.send(w, http.StatusUnauthorized, []byte(buf.String()))
			return
		}
	}
	// The attestation gate runs after the authorisation, so a caller who may not write cannot
	// read from a 403 whether a miner is attested.
	if parts[0] == "req" && writer == "" && !s.binaryAssignment(minerNamedByKey("req", parts[1])) {
		s.send(w, http.StatusForbidden, refusalBody("binary admission required", helpField, helpRelayRefusals))
		return
	}
	if s.cfg.attestRequire && parts[0] == "req" {
		mid := ""
		if i := strings.Index(parts[1], "__"); i >= 0 {
			mid = parts[1][i+2:]
		}
		if mid == "" || !s.attestOK(mid) {
			s.send(w, http.StatusForbidden, refusalBody("miner not attested (DENDRA_ATTEST_REQUIRE)",
				helpField, helpRelayRefusals))
			return
		}
	}
	// A kind under the token policy refuses nothing on the signature: the guard already required
	// the token, which is that route's policy. The verification still ran and counted, so the
	// signed path is exercised on real traffic before anything depends on it.
	var pieces *stream
	if parts[0] == "req" {
		pieces = s.openPieces(parts[1], data, writer, s.carriesToken(r))
	}
	if err := s.put(parts[0], parts[1], data); err != nil {
		s.live.drop(parts[1], pieces)
		var conflict conflictErr
		var full storeFullErr
		if digest != nil && forgetKinds[parts[0]] && !asErr(err, &conflict) {
			s.antireplay.forget(digest)
		}
		switch {
		case asErr(err, &conflict):
			// 409: the key already holds a sealed artifact and this deposit carries different
			// bytes. Refusing is the only outcome that keeps the audit judgeable.
			s.send(w, http.StatusConflict, mustJSON(map[string]string{"error": err.Error()}))
		case asErr(err, &full):
			// 507: the store is full of evidence that is still useful. Refused rather than erased:
			// a refused deposit is retried, destroyed evidence is gone.
			s.send(w, http.StatusInsufficientStorage, mustJSON(map[string]string{"error": err.Error()}))
		default:
			// Refuse the deposit rather than return an ok the disk does not guarantee.
			s.send(w, http.StatusServiceUnavailable, mustJSON(map[string]string{
				"error": "store unavailable: " + errTypeName(err)}))
		}
		return
	}
	s.announce(parts[0], parts[1])
	s.send(w, http.StatusOK, []byte(`{"ok":true}`))
}

// doGet carries every read. Only /list reads a parameter; anywhere else one is refused rather
// than ignored, since answering a lookup of key?x=1 for key would serve something the caller did
// not ask for.
func (s *relay) doGet(w http.ResponseWriter, r *http.Request, parts []string, query string) {
	if !s.guard(w, r, s.policy(parts, http.MethodGet)) {
		return
	}
	if len(parts) == 1 && parts[0] == "list" {
		suffix, errMsg := listSuffix(query)
		if errMsg != "" {
			s.send(w, http.StatusBadRequest, mustJSON(map[string]string{"error": errMsg}))
			return
		}
		s.answerQueue(w, r, suffix)
		return
	}
	if query != "" {
		s.send(w, http.StatusBadRequest, []byte(`{"error":"this route takes no query parameter"}`))
		return
	}
	if len(parts) == 2 && parts[0] == "admission" {
		s.binaryChallenge(w, parts[1])
		return
	}
	if len(parts) == 1 && parts[0] == "request-price" {
		price := json.RawMessage("null")
		if s.cfg.signMode != "off" && s.cfg.requestPrice != 0 {
			price = json.RawMessage(s.cfg.requestPriceValue().String())
		}
		s.send(w, http.StatusOK, mustJSON(map[string]json.RawMessage{"request_price_udndr": price}),
			"Cache-Control", "no-store")
		return
	}
	if len(parts) == 1 && parts[0] == "stats" {
		var buf strings.Builder
		s.statsDoc().marshal(&buf)
		s.send(w, http.StatusOK, []byte(buf.String()))
		return
	}
	if len(parts) == 2 {
		if _, ok := s.store.kinds[parts[0]]; ok {
			s.answerObject(w, r, parts[0], parts[1])
			return
		}
	}
	s.send(w, http.StatusNotFound, []byte(`{"error":"route"}`))
}

// asErr is errors.As without importing the errors package twice in the switch above.
func asErr(err error, target any) bool {
	if err == nil {
		return false
	}
	switch target.(type) {
	case *conflictErr:
		_, ok := err.(conflictErr)
		return ok
	case *storeFullErr:
		_, ok := err.(storeFullErr)
		return ok
	}
	return false
}

// errTypeName names the class of a store error, the way the reference names the exception class
// in its 503 body.
func errTypeName(err error) string {
	if errors.Is(err, errStoreUnavailable) {
		return "StoreUnavailable"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "FileNotFoundError"
	}
	if errors.Is(err, os.ErrPermission) {
		return "PermissionError"
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return "NotADirectoryError"
	}
	if errors.Is(err, syscall.EISDIR) {
		return "IsADirectoryError"
	}
	return "OSError"
}

// mustJSON writes a small document with sorted keys; the bodies it builds carry one field.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":"encoding"}`)
	}
	return b
}
