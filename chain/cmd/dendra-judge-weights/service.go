package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// One pass of the service (README.md): read at one height, decide, sign at most one
// transaction, and read what became of the last one. Nothing is kept on disk; what is kept in memory (the transaction
// in flight, the last boundary reported) only spares a duplicate the chain would refuse anyway.

type config struct {
	margin   uint64
	gasPrice sdkmath.LegacyDec
	maxFee   uint64
	chainID  string // the chain the key may sign for; empty takes the node's
	// pendingBlocks is how long a transaction the node took is awaited before the chain is read again.
	pendingBlocks int64
}

// fateKind is what became of a transaction: four answers, never two.
type fateKind int

const (
	fateUnread fateKind = iota
	fateOnTime
	fateLate
	fateRefused
)

func (f fateKind) String() string {
	return [...]string{"unread", "on_time", "late", "refused"}[f]
}

type pending struct {
	hash     []byte
	act      action
	boundary uint64
	entries  int
	root     string
	sentAt   int64
}

// boundaryReport is the money answer for the last boundary passed: whether the list of that boundary was in place in
// the state its BeginBlock read (the state of the block before it).
type boundaryReport struct {
	boundary uint64
	listAt   uint64 // JudgeWeightsPeriod at boundary-1; the boundary was paid with this list (0: none)
	read     bool
}

type passResult struct {
	height  int64
	plan    plan
	sent    action
	hash    string
	fate    fateKind
	fateOf  action
	report  boundaryReport
	entries int
	cut     int
	fee     uint64
	balance uint64
	err     error
}

type service struct {
	r       reader
	key     *secp256k1.PrivKey // nil: read and decide, sign nothing
	addr    string
	cfg     config
	now     func() time.Time
	log     *slog.Logger
	pending *pending
	lastFee uint64
	checked uint64
	tries   int // failed reads of the last boundary's list
	signed  map[signedKey]int
	said    string
}

// signedKey counts the transactions signed for one action of one boundary. A node that answers every transaction
// "refused" after taking it could otherwise make the key sign, and pay, again and again (a fee drain): past
// maxSignedPerBoundary, nothing more is signed for that boundary until a restart, which a human reads.
type signedKey struct {
	act      action
	boundary uint64
}

const maxSignedPerBoundary = 3

func (s *service) pass(ctx context.Context) passResult {
	var res passResult
	fail := func(err error) passResult { res.err = err; return res }
	n := s.r.n
	h, err := n.AppHeight(ctx)
	if err != nil {
		return fail(err)
	}
	res.height = h
	st, err := n.Status(ctx)
	if err != nil {
		return fail(err)
	}
	if st.catchingUp {
		return fail(errors.New("the node is catching up"))
	}
	chainID := st.chainID
	// A key signs only for the chain it was given; reading (plan, no key) may take the node's.
	if chainID == "" || (s.key != nil || s.cfg.chainID != "") && chainID != s.cfg.chainID {
		return fail(fmt.Errorf("the node serves chain %q, not %q", chainID, s.cfg.chainID))
	}
	bt, err := n.HeaderTime(ctx, h)
	if err != nil {
		return fail(err)
	}
	jp, err := s.r.jobsParams(ctx, h)
	if err != nil {
		return fail(err)
	}
	ep, err := s.r.emissionParams(ctx, h)
	if err != nil {
		return fail(err)
	}
	last, err := s.r.lastPeriod(ctx, h)
	if err != nil {
		return fail(err)
	}
	v := view{height: h, blockTime: bt, earliestHeight: st.earliestHeight, earliestTime: st.earliestTime, now: s.now(),
		jobs: jp, emission: ep, signer: s.addr, lastPeriod: last}
	if b, ok := nextBoundary(h, ep.EpochBlocks); ok {
		if _, v.rootPosted, err = s.r.trapRootAt(ctx, h, b); err != nil {
			return fail(err)
		}
	}
	p := decide(v, s.cfg.margin)
	res.plan = p
	active := jp.JudgePayMode == jobstypes.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED && ep.Model == emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE
	if active {
		res.report = s.reportBoundary(ctx, h, ep.EpochBlocks)
	}
	if s.pending != nil && s.watch(ctx, h, &res) {
		return res
	}
	if p.refusal != "" {
		return fail(errors.New(p.refusal))
	}
	if s.key == nil || !active {
		return res
	}
	bal, err := s.r.balance(ctx, h, s.addr)
	if err != nil {
		return fail(err)
	}
	res.balance = bal
	if bal == 0 || s.lastFee > 0 && bal/s.lastFee < 10 {
		s.log.Error("signer balance covers fewer than ten transactions", "balance_udndr", bal, "last_fee_udndr", s.lastFee)
	}
	if p.act == actNone {
		return res
	}
	res.err = s.send(ctx, h, chainID, p, &res)
	return res
}

// reportBoundary reads, once per boundary, which list the last boundary passed was paid with.
func (s *service) reportBoundary(ctx context.Context, h int64, e uint64) boundaryReport {
	if e == 0 {
		return boundaryReport{}
	}
	b := uint64(h) / e * e
	if b < 2 || b <= s.checked {
		return boundaryReport{}
	}
	at, err := s.r.lastPeriod(ctx, int64(b-1))
	if err != nil {
		// Read again at the next passes: one failed read must not hide a boundary paid late. A state the node no
		// longer holds fails every time; past three reads a warning names it and the service moves on.
		if s.tries++; s.tries >= 3 {
			s.checked, s.tries = b, 0
			s.log.Warn("the list a boundary was paid with is unread (state pruned?)", "boundary", b)
		}
		return boundaryReport{boundary: b}
	}
	s.checked, s.tries = b, 0
	r := boundaryReport{boundary: b, listAt: at, read: true}
	switch {
	case at == b:
		s.log.Info("boundary paid with its own list", "boundary", b)
	case at == 0:
		s.log.Error("boundary passed with no list: no judge was paid, and the epoch's reserve complement is lost", "boundary", b)
	default:
		s.log.Error("boundary paid with an older list: a judge absent from it lost its units to the listed judges", "boundary", b, "list", at)
	}
	return r
}

// watch reads the fate of the transaction in flight. It returns true while the pass must wait for it.
func (s *service) watch(ctx context.Context, h int64, res *passResult) bool {
	pd := s.pending
	f, found, err := s.r.n.Tx(ctx, pd.hash)
	if err != nil || !found {
		if h > pd.sentAt+s.cfg.pendingBlocks {
			s.log.Warn("transaction not seen in a block: reading the chain again", "hash", hex.EncodeToString(pd.hash), "sent_at", pd.sentAt)
			s.pending = nil
			return false
		}
		return true
	}
	res.fateOf = pd.act
	res.fate = classify(pd, f)
	s.pending = nil
	attrs := []any{"what", pd.act.String(), "boundary", pd.boundary, "height", f.height, "fate", res.fate.String()}
	switch res.fate {
	case fateOnTime:
		s.log.Info("transaction accepted in time", attrs...)
	case fateLate:
		s.log.Error("transaction accepted after its boundary: the boundary was paid with the list before", attrs...)
	case fateRefused:
		s.log.Error("transaction refused", append(attrs, "code", f.code, "log", clip(f.log))...)
	default:
		s.log.Error("transaction in a block, its events unread", attrs...)
	}
	return true // the next pass reads the state the transaction left
}

// classify reads a fate: code 0 with the event that names the same period (and the same count, or the same root) is
// accepted, on time if its block is below the boundary; a code is a refusal; the rest asserts nothing.
func classify(pd *pending, f txFate) fateKind {
	if f.code != 0 {
		return fateRefused
	}
	want := "judge_weights_posted"
	if pd.act == actRoot {
		want = "judge_trap_root_posted"
	}
	period := strconv.FormatUint(pd.boundary, 10)
	for _, e := range f.events {
		if e.kind != want || e.attrs["period"] != period {
			continue
		}
		if pd.act == actList && e.attrs["entries"] != strconv.Itoa(pd.entries) || pd.act == actRoot && e.attrs["root"] != pd.root {
			continue
		}
		if f.height < 0 || uint64(f.height) >= pd.boundary {
			return fateLate
		}
		return fateOnTime
	}
	return fateUnread
}

func (s *service) send(ctx context.Context, h int64, chainID string, p plan, res *passResult) error {
	var msg sdk.Msg
	pd := &pending{act: p.act, boundary: p.boundary}
	switch p.act {
	case actList:
		c, err := s.r.readCandidates(ctx)
		if err != nil {
			return err
		}
		// The prefix reads walk the latest state: they belong to the pass height only if no block committed since.
		if again, err := s.r.n.AppHeight(ctx); err != nil || again != h {
			res.plan.note = "a block committed during the read: next pass"
			return nil
		}
		l := uniformList(c)
		res.entries, res.cut = len(l.entries), l.cutHolders+l.cutSeats
		if res.cut > 0 {
			s.log.Error("the list is over the chain's bound: its end is cut", "boundary", p.boundary,
				"judges_with_units_cut", l.cutHolders, "seats_cut", l.cutSeats)
		}
		if len(l.entries) == 0 {
			res.plan.note = "no judge can earn before the boundary: no list"
			return nil
		}
		pd.entries = len(l.entries)
		msg = &jobstypes.MsgPostJudgeWeights{Signer: s.addr, Period: p.boundary, Entries: l.entries}
	case actRoot:
		root, err := trapRoot(p.boundary, nil)
		if err != nil {
			return err
		}
		pd.root = root
		msg = &jobstypes.MsgPostTrapRoot{Signer: s.addr, Period: p.boundary, Root: root}
	default:
		return nil
	}
	num, seq, err := s.r.account(ctx, h, s.addr)
	if err != nil {
		return err
	}
	sim, err := signTx(s.key, chainID, num, seq, 0, 0, msg)
	if err != nil {
		return err
	}
	used, err := s.r.simulate(ctx, sim)
	if err != nil {
		return fmt.Errorf("the chain refuses the %s in simulation: %w", p.act, err)
	}
	gas := used + used*3/10 + 20000
	fee, ok := feeFor(gas, s.cfg.gasPrice)
	if !ok || fee > s.cfg.maxFee {
		return fmt.Errorf("fee %d udndr is above the bound %d", fee, s.cfg.maxFee)
	}
	s.lastFee, res.fee = fee, fee
	if res.balance < fee {
		return fmt.Errorf("signer balance %d udndr is below the fee %d", res.balance, fee)
	}
	k := signedKey{p.act, p.boundary}
	if s.signed[k] >= maxSignedPerBoundary {
		return fmt.Errorf("%d transactions already signed for the %s of boundary %d: nothing more is signed for it", s.signed[k], p.act, p.boundary)
	}
	tx, err := signTx(s.key, chainID, num, seq, fee, gas, msg)
	if err != nil {
		return err
	}
	if s.signed == nil {
		s.signed = map[signedKey]int{}
	}
	s.signed[k]++
	pd.hash, pd.sentAt = txHash(tx), h
	hash, code, log, err := s.r.n.Broadcast(ctx, tx)
	if err != nil {
		// The node may have taken it: its fate is read by its hash before anything else is signed.
		s.pending = pd
		res.sent, res.hash = p.act, hex.EncodeToString(pd.hash)
		s.log.Warn("broadcast answer lost: reading its fate by hash", "what", p.act.String(), "boundary", p.boundary)
		return nil
	}
	if code != 0 {
		return fmt.Errorf("the node refused the %s (code %d): %s", p.act, code, clip(log))
	}
	if len(hash) > 0 && !strings.EqualFold(hex.EncodeToString(hash), hex.EncodeToString(pd.hash)) {
		return errors.New("the node answered another hash")
	}
	s.pending = pd
	res.sent, res.hash = p.act, hex.EncodeToString(pd.hash)
	s.log.Info("transaction taken by the node", "what", p.act.String(), "boundary", p.boundary, "entries", pd.entries,
		"fee_udndr", fee, "height", h)
	return nil
}

// logPass writes what a pass decided, a refusal once until it changes.
func (s *service) logPass(res passResult) {
	if res.err != nil {
		if msg := res.err.Error(); msg != s.said {
			s.said = msg
			s.log.Error("nothing signed", "height", res.height, "reason", msg)
		}
		return
	}
	s.said = ""
	if res.plan.note != "" {
		s.log.Debug(res.plan.note, "height", res.height, "boundary", res.plan.boundary)
	}
}

// run passes every poll until ctx ends. No error stops it (a cap reached, a refusal, a node down): each is logged and
// the next pass reads the chain again.
func (s *service) run(ctx context.Context, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		s.logPass(s.pass(ctx))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// latestBoundary is the last emission boundary the node has passed: the multiple of epoch_blocks at or below its head,
// read at that head, the one `verify --latest` checks. 0 means that none has passed yet; an epoch length of 0 is
// unread, never a boundary.
func latestBoundary(ctx context.Context, r reader) (uint64, error) {
	h, err := r.n.AppHeight(ctx)
	if err != nil {
		return 0, err
	}
	if h < 0 {
		return 0, fmt.Errorf("the node reports height %d", h)
	}
	ep, err := r.emissionParams(ctx, h)
	if err != nil {
		return 0, err
	}
	if ep.EpochBlocks == 0 {
		return 0, errors.New("epoch_blocks reads 0")
	}
	b := uint64(h) / ep.EpochBlocks * ep.EpochBlocks
	if b < 2 {
		return 0, nil
	}
	return b, nil
}

// verifyPeriod compares a posted list to the chain after its boundary, best against a node other than the one the
// service reads (it would confirm what that node lied about). Findings are what a human must read; an error is a
// state that cannot be read (pruned, or a node down), which says nothing either way.
func verifyPeriod(ctx context.Context, r reader, period uint64) ([]string, error) {
	h, err := r.n.AppHeight(ctx)
	if err != nil {
		return nil, err
	}
	if period < 2 || uint64(h) < period {
		return nil, errors.New("the boundary has not passed yet")
	}
	before := int64(period - 1)
	var out []string
	at, err := r.lastPeriod(ctx, before)
	if err != nil {
		return nil, err
	}
	if at != period {
		out = append(out, fmt.Sprintf("the boundary %d was paid with list %d, not its own", period, at))
	}
	weights, err := r.weightsOf(ctx, period)
	if err != nil {
		return nil, err
	}
	if len(weights) == 0 {
		out = append(out, fmt.Sprintf("no list posted for period %d", period))
	}
	for id, w := range weights {
		if w != uniformWeight {
			out = append(out, fmt.Sprintf("judge %s has weight %d, not %d", id, w, uniformWeight))
		}
	}
	want, _ := trapRoot(period, nil)
	got, found, err := r.trapRootAt(ctx, h, period)
	if err != nil {
		return nil, err
	}
	if !found {
		out = append(out, fmt.Sprintf("no trap root posted for period %d", period))
	} else if got != want {
		out = append(out, fmt.Sprintf("trap root of period %d is %s, not the root of no trap %s", period, got, want))
	}
	// Who had units at the boundary: every id the registry or the jury pool knows now, and every listed one, read
	// at the block before it. A judge that left the registry since is not seen.
	ids := map[string]bool{}
	for id := range weights {
		ids[id] = true
	}
	for _, pfx := range [][]byte{jobstypes.MinerKey, jobstypes.MinerJudgeKey} {
		pairs, err := r.subspace(ctx, pfx)
		if err != nil {
			return nil, err
		}
		for _, p := range pairs {
			id, err := decodeKey(collections.StringKey, p.key, pfx)
			if err != nil {
				return nil, err
			}
			ids[id] = true
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	for _, id := range sorted {
		u, err := r.unitsAt(ctx, before, id)
		if err != nil {
			return nil, err
		}
		if _, listed := weights[id]; u > 0 && !listed {
			out = append(out, fmt.Sprintf("judge %s had %d units at the boundary and is not listed: its share went to the listed judges", id, u))
		}
	}
	return out, nil
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}
