package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// The one route: POST /account/v1/open, body {"address":"dendra1..."}. The answer is {"txhash":"...","amount_udndr":1}
// once the account exists on the chain and the hash of its transaction is known, or {"error":"already_exists|daily_cap|bad_address|unavailable"}: the contract
// the front of the host routes to this service, fixed before this code.
const openPath = "/account/v1/open"

const (
	errBadAddress    = "bad_address"
	errAlreadyExists = "already_exists"
	errDailyCap      = "daily_cap"
	errUnavailable   = "unavailable"
)

const (
	maxBodyBytes = 1024
	// lockWait is how long a request waits for the sends before it: one send is settled in at most timeoutBlocks
	// blocks, about a minute on the mainnet.
	lockWait = 90 * time.Second
	// maxWaiting bounds the requests queued behind the send in progress; the next one is answered unavailable.
	maxWaiting = 16
	// pollEvery is the pause between two reads of the chain while a send is settled.
	pollEvery = 2 * time.Second
	// callTimeout bounds one dendrad call.
	callTimeout = 30 * time.Second
)

type service struct {
	cfg     config
	chain   chain
	ledger  *ledger
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
	logf    func(string, ...any)
	keyAddr string

	sem     chan struct{}
	waiting chan struct{}
	lowSaid bool
}

func newService(cfg config, ch chain, l *ledger, now func() time.Time, logf func(string, ...any)) *service {
	return &service{cfg: cfg, chain: ch, ledger: l, now: now, logf: logf, sleep: sleepCtx,
		sem: make(chan struct{}, 1), waiting: make(chan struct{}, maxWaiting)}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *service) today() string { return s.now().UTC().Format("2006-01-02") }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, name string) {
	writeJSON(w, code, map[string]string{"error": name})
}

var errStatus = map[string]int{
	errBadAddress:    http.StatusBadRequest,
	errAlreadyExists: http.StatusConflict,
	errDailyCap:      http.StatusTooManyRequests,
	errUnavailable:   http.StatusServiceUnavailable,
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != openPath {
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	address, ok := readAddress(w, r, s.cfg.maxBody)
	if !ok {
		writeErr(w, http.StatusBadRequest, errBadAddress)
		return
	}
	txhash, failure := s.open(r.Context(), address, bucketOf(r, s.cfg.trustedProxy))
	if failure != "" {
		writeErr(w, errStatus[failure], failure)
		return
	}
	// A struct, not a map: the fields go out in the contract's order, txhash first.
	writeJSON(w, http.StatusOK, struct {
		TxHash      string `json:"txhash"`
		AmountUdndr int64  `json:"amount_udndr"`
	}{txhash, openAmountUdndr})
}

// readAddress reads a body of one JSON object with one field, address, a canonical account address. Anything else
// (a larger body, a second field, a second object, another type) is a bad address: the route takes nothing else.
func readAddress(w http.ResponseWriter, r *http.Request, limit int64) (string, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var body struct {
		Address *string `json:"address"`
	}
	if dec.Decode(&body) != nil || body.Address == nil {
		return "", false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", false
	}
	if !validAddress(*body.Address) {
		return "", false
	}
	return *body.Address, true
}

// bucketOf is the client's bucket for the limit of lost sends. X-Forwarded-For is read only when the connection comes from
// the trusted proxy's address; from any other peer the header is ignored and the peer's own address is the bucket.
// The front replaces the header with the client's real address, so it holds one value; one value only is taken, the
// last, which is also the front's own if a front appends instead, and never an entry a client wrote before it (the
// model of dendra-gateway/handler.go::clientIP). A value that is not an IP address makes no bucket of its own: the
// request counts in the front's bucket. An IPv6 client counts by its /64, as one machine holds a whole /64 and would
// otherwise change bucket at will; an IPv4 client by its address, an IPv4-mapped IPv6 address as that IPv4 address.
func bucketOf(r *http.Request, trusted net.IP) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if peer := net.ParseIP(host); trusted != nil && peer != nil && peer.Equal(trusted) {
		xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		parts := strings.Split(xff, ",")
		if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
			host = last
		}
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "raw:" + host
	}
	if v4 := ip.To4(); v4 != nil {
		return "v4:" + v4.String()
	}
	return "v6:" + ip.Mask(net.CIDRMask(64, 128)).String()
}

// acquire takes the one send slot: every opening runs alone, from the first read of the ledger to the settlement of
// its transaction, so two requests for one address send once (the second reads the ledger the first wrote) and two
// sends never share a sequence number.
func (s *service) acquire(ctx context.Context) bool {
	select {
	case s.waiting <- struct{}{}:
	default:
		return false
	}
	defer func() { <-s.waiting }()
	t := time.NewTimer(lockWait)
	defer t.Stop()
	select {
	case s.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	case <-t.C:
		return false
	}
}

func (s *service) release() { <-s.sem }

func (s *service) call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callTimeout)
}

// open is the whole opening, under the send slot. The order is the guarantee: the ledger, then the chain's account,
// then the caps, then the key's balance, then a reservation written to disk, then the broadcast, then the settlement.
// A crash at any point leaves either nothing sent or a reservation that counts. The account is read before the caps
// so that an address the chain knows is answered already_exists on a full day too: the kit reads daily_cap as "try
// tomorrow", already_exists as "sign the registration now".
func (s *service) open(ctx context.Context, address, bucket string) (string, string) {
	if !s.acquire(ctx) {
		return "", errUnavailable
	}
	defer s.release()

	day := s.today()
	if err := s.ledger.forgetOldSources(day); err != nil {
		s.logf("ledger: %v", err)
		return "", errUnavailable
	}
	// A send that is not settled holds the key's next sequence number: nothing else is signed before it is.
	if !s.settlePending() {
		return "", errUnavailable
	}
	if e := s.ledger.find(address); e != nil {
		return "", errAlreadyExists
	}
	cctx, cancel := s.call()
	defer cancel()
	st, err := s.chain.status(cctx)
	if err != nil || st.catchingUp || st.chainID != s.cfg.chainID {
		s.logf("node not usable for a send: %v (catching up %v, chain %q)", err, st.catchingUp, st.chainID)
		return "", errUnavailable
	}
	exists, err := s.chain.accountExists(cctx, address)
	if err != nil {
		s.logf("%v", err)
		return "", errUnavailable
	}
	if exists {
		return "", errAlreadyExists
	}
	source := sourceDigest(day, bucket)
	if s.ledger.countDay(day) >= dailyCap || s.ledger.doc.Released[day][source] >= lostPerSource {
		return "", errDailyCap
	}
	if s.ledger.doc.Broadcasts[day] >= maxBroadcastsPerDay {
		s.logf("the day's %d broadcasts are used: no send before the next UTC day", maxBroadcastsPerDay)
		return "", errUnavailable
	}
	bal, err := s.chain.balance(cctx, s.keyAddr)
	if err != nil {
		s.logf("%v", err)
		return "", errUnavailable
	}
	if bal < openAmountUdndr+s.cfg.feeUdndr {
		s.logf("the service key %s holds %s, less than one send (%s): nothing is sent", s.keyAddr, dndr(bal), dndr(openAmountUdndr+s.cfg.feeUdndr))
		return "", errUnavailable
	}
	s.noteBalance(bal)
	timeout := st.height + timeoutBlocks
	if err := s.ledger.reserve(entry{Address: address, Day: day, Source: source, State: statePending, TimeoutHeight: timeout}); err != nil {
		s.logf("ledger: %v", err)
		return "", errUnavailable
	}
	sctx, scancel := s.call()
	res := s.chain.send(sctx, address, timeout)
	scancel()
	switch res.class {
	case sendRefused:
		s.logf("send to %s refused by the node (%s): nothing was sent, the place is given back", address, res.detail)
		if err := s.ledger.release(address); err != nil {
			s.logf("ledger: %v", err)
		}
		return "", errUnavailable
	case sendUnknown:
		s.logf("send to %s: no readable answer (%s); settled by its timeout height %d", address, res.detail, timeout)
	default:
		if err := s.ledger.setTxHash(address, res.txhash); err != nil {
			s.logf("ledger: %v", err)
		}
	}
	// The settlement goes on when the caller leaves: the slot is held until the chain has settled the send.
	if !s.waitSettled() {
		return "", errUnavailable
	}
	e := s.ledger.find(address)
	if e == nil || e.State != stateSent {
		return "", errUnavailable
	}
	// A 200 always carries the hash the kit reads. The hash is unknown when the node's answer to the broadcast was
	// not read and the account appeared: the account is there, so the answer is the one of an existing account.
	if e.TxHash == "" {
		s.logf("opened %s, its transaction hash was never read: answered %s", address, errAlreadyExists)
		return "", errAlreadyExists
	}
	s.logf("opened %s (txhash %s)", address, e.TxHash)
	return e.TxHash, ""
}

// noteBalance logs once when the key falls below its floor, and once when it is back above it. The service keeps
// sending while one send is covered; it refuses to start again below the floor (main.go::boot).
func (s *service) noteBalance(bal int64) {
	low := bal < s.cfg.minBalance
	if low && !s.lowSaid {
		s.logf("alert: the service key %s holds %s, below its floor of %s: fund it with a bank send", s.keyAddr, dndr(bal), dndr(s.cfg.minBalance))
	}
	if !low && s.lowSaid {
		s.logf("the service key %s is above its floor again (%s)", s.keyAddr, dndr(bal))
	}
	s.lowSaid = low
}

// waitSettled waits until the pending entry of address is settled: sent, or released. It returns false when the
// chain could not settle it in time; the entry then stays pending, and the next request settles it first.
func (s *service) waitSettled() bool {
	deadline := s.now().Add(lockWait)
	for {
		if s.settlePending() {
			return true
		}
		if s.now().After(deadline) {
			return false
		}
		if err := s.sleep(context.Background(), pollEvery); err != nil {
			return false
		}
	}
}

// settlePending settles every pending entry it can and says whether none is left. An entry is sent as soon as its
// account exists. It is released only once the chain is past its timeout height and the account still does not exist:
// from then on its transaction can never be included.
func (s *service) settlePending() bool {
	pend := s.ledger.pending()
	if len(pend) == 0 {
		return true
	}
	ctx, cancel := s.call()
	defer cancel()
	left := 0
	for _, e := range pend {
		exists, err := s.chain.accountExists(ctx, e.Address)
		if err != nil {
			s.logf("settling %s: %v", e.Address, err)
			left++
			continue
		}
		if exists {
			if err := s.ledger.markSent(e.Address, e.TxHash); err != nil {
				s.logf("ledger: %v", err)
				left++
			}
			continue
		}
		st, err := s.chain.status(ctx)
		if err != nil || st.chainID != s.cfg.chainID {
			left++
			continue
		}
		if st.height > e.TimeoutHeight {
			// Read the account once more past the timeout height: a block at the timeout height itself may have
			// included the transaction between the two reads above.
			again, err := s.chain.accountExists(ctx, e.Address)
			switch {
			case err != nil:
				left++
			case again:
				if err := s.ledger.markSent(e.Address, e.TxHash); err != nil {
					left++
				}
			default:
				s.logf("send to %s did not reach a block by height %d: released", e.Address, e.TimeoutHeight)
				if err := s.ledger.release(e.Address); err != nil {
					left++
				}
			}
			continue
		}
		left++
	}
	return left == 0
}
