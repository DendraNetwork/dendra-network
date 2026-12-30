package presence

import (
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/asciijson"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/lines"
)

// RecordName stores the pending or settled challenge in the key directory across restarts.
const RecordName = "availability-last.json"

const CheckEvery = 30 * time.Second

// States recorded for an availability proof.
const (
	Proven        = "proven"
	WindowClosed  = "window_closed"
	KitBelowFloor = "kit_below_floor"
	// Pending is a proof reserved before it is signed: it may or may not have reached the chain.
	Pending = "pending"
)

// Wait before resending a proof missing from the chain.
const (
	// ResendAfter is how long a send is given to be included before it may be sent again.
	ResendAfter = 120 * time.Second
	// MaxSends counts the first proof and retries across restarts.
	MaxSends = 3
	// SendRetry is the pause of this process after a send that certainly went nowhere, before the next try.
	SendRetry = 60 * time.Second
)

type Chain interface {
	Run(args ...string) Answer
	NodeFlags() []string
	Tx(sub string, pos, flags []string) (string, error)
	Fate(out string) (uint64, bool)
}

// Prover handles one identity's availability challenges.
type Prover struct {
	ID, Dir string
	VSK     []byte
	Chain   Chain
	// Probe is the test inference that must answer right before every proof.
	Probe func() Reading
	Prove func(sk, alpha []byte) ([]byte, error)
	// Hold is a reason not to attempt a proof now, read before the clock (draining); "" lets it go.
	Hold func() string
	// Allowed runs only when a proof is due. An empty reason suppresses the refusal notice.
	Allowed func() (bool, string)
	Note    func(name string, value map[string]any)
	Log     func(string)
	// Accepted reports the epoch and inclusion height of a proof to the relay warning.
	Accepted func(epoch, height uint64)

	Last             string
	at               time.Time
	failedAt         time.Time
	saidFor          string
	limitSaid        string
	failedSendAt     time.Time
	failedSendFor    string
	recordWarned     bool
	missingVRFWarned bool
}

func (p *Prover) note(v map[string]any) {
	if p.Note != nil {
		p.Note("presence", v)
	}
}

func (p *Prover) log(s string) {
	if p.Log != nil {
		p.Log(s)
	}
}

func (p *Prover) read(args ...string) Answer { return Reader(p.Chain)(args...) }

// Reader inserts node flags before the terminator on both challenge and epoch queries.
func Reader(c Chain) func(...string) Answer {
	return func(args ...string) Answer {
		i := len(args)
		for n, a := range args {
			if a == "--" {
				i = n
				break
			}
		}
		all := append(append(append([]string{}, args[:i]...), c.NodeFlags()...), args[i:]...)
		return c.Run(all...)
	}
}

// Pass polls for a challenge only when the key, gate and clock allow it.
func (p *Prover) Pass(now time.Time, force bool, kitFlags func() []string) {
	if len(p.VSK) == 0 {
		if !p.missingVRFWarned {
			p.skipped(now, "no VRF key is open")
			p.missingVRFWarned = true
		}
		return
	}
	p.missingVRFWarned = false
	if p.Hold != nil {
		if why := p.Hold(); why != "" {
			p.note(map[string]any{"at": now.Unix(), "result": "not attempted", "why": why})
			return
		}
	}
	if !force && !p.at.IsZero() && now.Sub(p.at) < CheckEvery {
		return
	}
	p.at = now
	if p.Allowed != nil {
		if ok, why := p.Allowed(); !ok {
			if why != "" {
				p.note(map[string]any{"at": now.Unix(), "result": "not attempted", "why": why})
			}
			return
		}
	}
	var flags []string
	if kitFlags != nil {
		flags = kitFlags()
	}
	p.Once(now, flags)
}

// Once returns the last settled challenge so the next turn can retry unsettled proofs.
func (p *Prover) Once(now time.Time, kitFlags []string) string {
	if len(p.VSK) == 0 {
		return p.Last
	}
	start := time.Now()
	clock := func() time.Time { return now.Add(time.Since(start)) }
	a := p.read("query", "jobs", "get-avail-challenge", "--output", "json")
	if !a.OK() {
		why := "the challenge query failed"
		if detail := wire.Clip(strings.TrimSpace(a.Err), 200); detail != "" {
			why += ": " + detail
		}
		p.skipped(clock(), why)
		return p.Last
	}
	answer, err := wire.Parse([]byte(a.Out))
	if err != nil {
		why := wire.Clip(err.Error(), 200)
		p.log(fmt.Sprintf("[daemon] %s availability challenge unreadable: %s. The node may be behind. Run "+
			hostcmd.Miner("selftest --only C1,C2,C4")+" and check that blocks advance.", p.ID, why))
		p.note(map[string]any{"at": clock().Unix(), "result": "challenge unreadable", "why": why})
		return p.Last
	}
	raw, present := answer["challenge"]
	if !present {
		return p.Last
	}
	chal, isText := raw.(string)
	if !isText {
		p.skipped(clock(), "the challenge is not text")
		return p.Last
	}
	if chal == "" || chal == p.Last {
		return p.Last
	}
	// Serialize receipt checks and submission with standalone proof attempts.
	if p.Dir == "" {
		p.skipped(clock(), "no presence record directory")
		return p.Last
	}
	lock, release := selftest.OneAtATime(selftest.Env{"DENDRA_SELFTEST_LOCK": filepath.Join(p.Dir, ".presence.lock")},
		p.Dir)
	if lock != selftest.Held {
		release()
		p.skipped(clock(), "the presence record could not be locked")
		return p.Last
	}
	defer release()
	rec := p.record()
	if rec == nil {
		p.skipped(clock(), "the presence record is unreadable")
		return p.Last
	}
	attempt := proofAttempt{challenge: chal, clock: clock}
	if rec["challenge"] == chal && !p.resumeProof(rec, &attempt) {
		return p.Last
	}
	if p.failedSendFor == chal && clock().Sub(p.failedSendAt) < SendRetry {
		return p.Last
	}
	epoch, eok := wire.ZeroUint63(answer, "epoch")
	blocks, bok := wire.ZeroUint63(answer, "avail_epoch_blocks")
	if !eok || !bok || blocks <= 0 || epoch >= math.MaxInt64/blocks {
		p.skipped(clock(), "the challenge epoch or length is unreadable")
		return p.Last
	}
	var deadline, height *int64
	if r := p.read("query", "jobs", "params", "--output", "json"); r.OK() {
		deadline = deadlineOf(r.Out)
	}
	if r := p.read("status"); r.OK() {
		height = heightOf(r.Out)
	}
	state, next := Window(epoch, blocks, deadline, height)
	if state == Unknown {
		p.skipped(clock(), "the proof window could not be read")
		return p.Last
	}
	if state == Stale {
		return p.Last
	}
	if state == Closed {
		// Preserve a receipt that already proved this challenge.
		if rec["challenge"] != chal || rec["state"] != Proven {
			p.windowClosed(clock(), chal, epoch, next, fmt.Sprintf("epoch %d accepts proofs up to block %d, the chain is "+
				"at %d", epoch, epoch*blocks+*deadline, *height))
		}
		p.Last = chal
		return chal
	}
	attempt.epoch, attempt.next = epoch, next
	proof, seconds := p.probeProof(chal, clock)
	if len(proof) == 0 {
		return p.Last
	}
	return p.sendProof(attempt, proof, seconds, kitFlags)
}

type proofAttempt struct {
	challenge string
	clock     func() time.Time
	epoch     int64
	next      *int64
	sends     int
	earlier   []string
}

// Check all saved hashes before counting another send against the limit.
func (p *Prover) resumeProof(rec map[string]any, a *proofAttempt) bool {
	chal, clock := a.challenge, a.clock
	switch rec["state"] {
	case WindowClosed:
		p.Last = chal
		return false
	case Proven, Pending, KitBelowFloor:
		look := p.lookupAll(rec)
		if look.State == TxIncluded && look.Accepted {
			if rec["state"] != Proven {
				p.remember(chal, Proven, pair{"epoch", rec["epoch"]}, pair{"height", look.Height}, pair{"txhash", look.Hash})
				p.note(map[string]any{"at": clock().Unix(), "result": "proven", "height": look.Height, "challenge": prefix12(chal)})
			}
			p.reportProof(rec["epoch"], look.Height)
			p.Last = chal
			return false
		}
		// An upgraded kit can retry a floor refusal even when the previous hash is unreadable.
		if rec["state"] != KitBelowFloor && look.State != TxIncluded {
			if look.State != TxAbsent {
				p.skipped(clock(), "the previous proof has no readable inclusion")
				return false
			}
			if !p.resendDue(rec, clock()) {
				p.note(map[string]any{"at": clock().Unix(), "result": "waiting", "challenge": prefix12(chal),
					"why": "the previous proof is not on the chain yet"})
				return false
			}

		}
		a.earlier = receiptHashes(rec)
	}
	sends := receiptSends(rec)
	a.sends = sends
	if sends >= MaxSends {
		if p.limitSaid != chal {
			p.limitSaid = chal
			p.log(fmt.Sprintf("[daemon] %s availability proof for challenge %s... was sent %d times and no inclusion was "+
				"seen: no more is sent for this challenge (limit %d). The node may be behind. Run "+
				hostcmd.Miner("selftest --quick")+" and check that blocks advance.", p.ID, prefix12(chal), sends, MaxSends))
		}
		p.note(map[string]any{"at": clock().Unix(), "result": "resend limit reached", "challenge": prefix12(chal),
			"why": fmt.Sprintf("%d proofs sent", sends)})
		return false
	}
	return true
}

func (p *Prover) probeProof(chal string, clock func() time.Time) ([]byte, float64) {
	if !p.failedAt.IsZero() && clock().Sub(p.failedAt) < ProbeRetry {
		return nil, 0
	}
	r := Checked(p.Probe)
	if r.State != Answered {
		p.failedAt = clock()
		held := strings.HasPrefix(r.Why, HeldPrefix)
		result := "model did not answer"
		if held {
			result = HeldPrefix
		}
		p.note(map[string]any{"at": clock().Unix(), "result": result, "probe": r.State, "probe_s": r.Seconds,
			"challenge": prefix12(chal), "why": r.Why})
		if p.saidFor != chal && held {
			p.saidFor = chal
			p.log(fmt.Sprintf("[daemon] %s availability not proven for challenge %s...: no test request was sent (%s). "+
				"Tried again every %d s while the window is open; said once per challenge. Check the engine with "+
				hostcmd.Miner("selftest --serve-guard")+" and look for the model on the card.", p.ID, prefix12(chal), r.Why,
				int(ProbeRetry.Seconds())))
		}
		if p.saidFor != chal {
			p.saidFor = chal
			p.log(fmt.Sprintf("[daemon] %s availability not proven for challenge %s...: the served model did not answer "+
				"a test request (%s: %s). A miner whose model does not answer is not present: no proof is sent. Tried again "+
				"every %d s while the window is open; said once per challenge. Check the engine with "+
				hostcmd.Miner("selftest --serve-guard")+" and look for the model on the card.", p.ID, prefix12(chal), r.State,
				r.Why, int(ProbeRetry.Seconds())))
		}
		return nil, 0
	}
	p.failedAt = time.Time{}
	if p.Prove == nil {
		p.skipped(clock(), "no VRF prover")
		return nil, 0
	}
	proof, err := p.Prove(p.VSK, []byte(chal))
	if err != nil {
		p.skipped(clock(), "the VRF proof failed")
		return nil, 0
	}
	if len(proof) == 0 {
		p.note(map[string]any{"at": clock().Unix(), "result": "no proof produced", "challenge": prefix12(chal),
			"why": "the VRF tool returned no proof"})
		return nil, 0
	}
	return proof, r.Seconds
}

func (p *Prover) sendProof(a proofAttempt, proof []byte, seconds float64, kitFlags []string) string {
	chal, epoch, clock := a.challenge, a.epoch, a.clock
	earlier, sends := a.earlier, a.sends
	// Reserve a send before signing. An interrupted broadcast may still land.
	prior, hadPrior := p.receiptBytes()
	sends++
	if !p.rememberPending(chal, epoch, "", earlier, clock().Unix(), sends) {
		return p.Last
	}
	out, _ := p.Chain.Tx("prove-availability", []string{p.ID, chal, hex.EncodeToString(proof)}, kitFlags)
	tx, code, broadcast := chaincli.Transaction(out)
	if broadcast && (code == 0 || chaincli.InMempoolCache(tx, code)) {
		p.rememberPending(chal, epoch, wire.Text(tx["txhash"]), earlier, clock().Unix(), sends)
	}
	// What counts is what the chain recorded: the height of an accepted inclusion, never a hope.
	h, ok := p.Chain.Fate(out)
	if !ok || h == 0 {
		why := TxErr(out)
		text := why
		switch {
		case h > 0:
			// Included and refused: the receipt keeps its hash and its count, and the next turn reads the refusal.
		case (broadcast && code != 0 && !chaincli.InMempoolCache(tx, code)) || neverBroadcast(out, broadcast):
			// Certainly nothing is on its way: this try is neither counted nor remembered, and is not repeated at once.
			if !broadcast {
				text = out
			}
			sends--
			if !p.restore(prior, hadPrior) {
				p.skipped(clock(), "the rejected proof receipt could not be restored")
				return p.Last
			}
			p.failedSendAt, p.failedSendFor = clock(), chal
		default:
			p.note(map[string]any{"at": clock().Unix(), "result": "inclusion unverified", "challenge": prefix12(chal),
				"why": why})
			return p.Last
		}
		if strings.Contains(text, "proof too late") {
			p.windowClosed(clock(), chal, epoch, a.next, "the chain said: "+wire.Clip(why, 200))
			p.Last = chal
			return chal
		}
		if strings.Contains(text, kit.FloorRefusalMarker) {
			if len(kitFlags) == 0 {
				// Nothing is wrong with the node: the next turn waits for the kit readings, not for a pause.
				p.failedSendFor = ""
				p.skipped(clock(), "the chain requires a kit version; the upgrade and CLI readings will be retried")
				return p.Last
			}
			// This process's kit cannot change while it runs; the record does not skip the challenge after a
			// restart, which is when an updated kit runs.
			floor := []pair{{"epoch", epoch}}
			if len(earlier) > 0 {
				floor = append(floor, pair{"earlier", earlier})
			}
			p.remember(chal, KitBelowFloor, append(floor, pair{"sends", sends})...)
			p.note(map[string]any{"at": clock().Unix(), "result": "kit below the chain's floor", "challenge": prefix12(chal),
				"why": wire.Clip(why, 200)})
			p.log(fmt.Sprintf("[daemon] %s availability proof refused for challenge %s... (%s): this kit is below the "+
				"chain's min_kit_version. Update the kit with "+hostcmd.Update("")+". Check "+
				hostcmd.Miner("status --json")+" for the next proof. This process sends no proof for this challenge again.",
				p.ID, prefix12(chal), wire.Clip(why, 200)))
			p.Last = chal
			return chal
		}
		p.note(map[string]any{"at": clock().Unix(), "result": "refused", "challenge": prefix12(chal), "why": why})
		p.log(fmt.Sprintf("[daemon] %s availability proof refused for challenge %s... (%s) -> not marked proven, will "+
			"retry. Check the node connection and run "+hostcmd.Miner("status --json")+" to check the next proof.", p.ID,
			prefix12(chal), why))
		return p.Last
	}
	txhash := wire.Text(tx["txhash"])
	p.remember(chal, Proven, pair{"epoch", epoch}, pair{"height", h}, pair{"txhash", txhash})
	p.note(map[string]any{"at": clock().Unix(), "result": "proven", "height": h, "challenge": prefix12(chal),
		"probe_s": seconds})
	p.reportProof(uint64(epoch), h)
	p.log(fmt.Sprintf("[daemon] %s availability proven (VRF) for challenge %s... (the served model answered a test "+
		"request in %.1f s)", p.ID, prefix12(chal), seconds))
	p.Last = chal
	return chal
}

func (p *Prover) skipped(at time.Time, why string) {
	p.note(map[string]any{"at": at.Unix(), "result": "skipped", "why": why})
	p.log(fmt.Sprintf("[daemon] %s availability proof skipped (%s). Check registration and presence with "+hostcmd.Miner("selftest --only C3,C4")+" before the next challenge.", p.ID, why))
}

// An unreadable transaction cannot be treated as absent.
type TxState int

const (
	// TxUnread: the lookup failed, or its answer is not an inclusion of this hash.
	TxUnread TxState = iota
	// TxIncluded: the transaction is in a block.
	TxIncluded
	// TxAbsent: the chain says it holds no such transaction, or there is no hash to ask about.
	TxAbsent
)

// TxLookup is the answer of LookupTx. Height and Accepted (executed with code 0) are set for TxIncluded only.
type TxLookup struct {
	State    TxState
	Height   uint64
	Accepted bool
	Hash     string
}

// LookupTx requires a definitive negative response to report absence.
func LookupTx(read func(...string) Answer, hash string) TxLookup {
	if !wire.HashPattern.MatchString(hash) {
		return TxLookup{State: TxAbsent}
	}
	a := read("query", "tx", hash, "--output", "json")
	if !a.OK() {
		if a.Ran && a.Code != 0 && strings.Contains(strings.ToLower(a.Err+"\n"+a.Out), "tx ("+strings.ToLower(hash)+") not found") {
			return TxLookup{State: TxAbsent}
		}
		return TxLookup{}
	}
	d, code, ok := chaincli.Transaction(a.Out)
	if !ok || !strings.EqualFold(wire.Text(d["txhash"]), hash) {
		return TxLookup{}
	}
	height, ok := wire.UintValue(d["height"])
	if !ok || height == 0 || height > math.MaxInt64 {
		return TxLookup{}
	}
	return TxLookup{State: TxIncluded, Height: height, Accepted: code == 0, Hash: hash}
}

// receiptHashes includes earlier attempts that may still land.
func receiptHashes(rec map[string]any) []string {
	var all []string
	add := func(h string) {
		if !wire.HashPattern.MatchString(h) || len(all) >= 2*MaxSends {
			return
		}
		for _, have := range all {
			if strings.EqualFold(have, h) {
				return
			}
		}
		all = append(all, h)
	}
	add(wire.Text(rec["txhash"]))
	list, _ := rec["earlier"].([]any)
	for _, v := range list {
		add(wire.Text(v))
	}
	return all
}

// lookupAll prefers any accepted proof, then an unreadable lookup, then the last send's refusal.
// An earlier refusal alone cannot end the wait for the last send.
func (p *Prover) lookupAll(rec map[string]any) TxLookup {
	hashes := receiptHashes(rec)
	if len(hashes) == 0 {
		return TxLookup{State: TxAbsent}
	}
	var refused *TxLookup
	unread := false
	last := wire.Text(rec["txhash"])
	for _, h := range hashes {
		l := LookupTx(p.read, h)
		switch {
		case l.State == TxIncluded && l.Accepted:
			return l
		case l.State == TxIncluded && strings.EqualFold(h, last):
			refused = &l
		case l.State == TxUnread:
			unread = true
		}
	}
	switch {
	case unread:
		return TxLookup{}
	case refused != nil:
		return *refused
	}
	return TxLookup{State: TxAbsent}
}

// rememberPending keeps the receipt of a proof on its way. The hash is empty until broadcast is accepted.
func (p *Prover) rememberPending(chal string, epoch int64, hash string, earlier []string, at int64, sends int) bool {
	f := []pair{{"epoch", epoch}}
	if hash != "" {
		f = append(f, pair{"txhash", hash})
	}
	if len(earlier) > 0 {
		f = append(f, pair{"earlier", earlier})
	}
	return p.remember(chal, Pending, append(f, pair{"sent_at", at}, pair{"sends", sends})...)
}

// neverBroadcast recognizes only failures that certainly preceded broadcast.
func neverBroadcast(out string, broadcast bool) bool {
	low := strings.ToLower(out)
	if broadcast || strings.Contains(low, "txhash") {
		return false
	}
	for _, m := range []string{
		"failed to simulate tx", "with gas used:", "key not found", "not a valid name or address", "incorrect passphrase",
		"too many failed passphrase attempts", "connection refused", "no such host",
	} {
		if strings.Contains(low, m) {
			return true
		}
	}
	// The gas estimate separates simulation failures from potentially broadcast transactions.
	if !strings.Contains(low, "gas estimate:") {
		for _, line := range strings.Split(low, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "error:") {
				return true
			}
		}
	}
	return false
}

// receiptBytes is the receipt as it is on disk, to put it back after a try that went nowhere.
func (p *Prover) receiptBytes() ([]byte, bool) {
	b, err := os.ReadFile(filepath.Join(p.Dir, RecordName))
	return b, err == nil
}

// restore puts the receipt back as receiptBytes read it, or removes the one this try reserved.
func (p *Prover) restore(prior []byte, had bool) bool {
	path := filepath.Join(p.Dir, RecordName)
	if had {
		return wire.PrivateWrite(path, prior) == nil
	}
	return os.Remove(path) == nil
}

// Account for older receipts that lack a send count.
func receiptSends(rec map[string]any) int {
	v, present := rec["sends"]
	if !present {
		if rec["state"] == Pending || rec["state"] == Proven {
			return 1
		}
		return 0
	}
	n, ok := wire.UintValue(v)
	if !ok || n > MaxSends || (n == 0 && (rec["state"] == Pending || rec["state"] == Proven)) {
		return MaxSends
	}
	return int(n)
}

func (p *Prover) resendDue(rec map[string]any, at time.Time) bool {
	var sent time.Time
	if n, ok := wire.UintValue(rec["sent_at"]); ok && n <= math.MaxInt64 {
		sent = time.Unix(int64(n), 0)
	} else if st, err := os.Stat(filepath.Join(p.Dir, RecordName)); err == nil {
		sent = st.ModTime()
	}
	return sent.IsZero() || at.Sub(sent) >= ResendAfter || at.Before(sent)
}

func TxErr(out string) string {
	for ln := range lines.Nonempty(out) {
		s := strings.TrimSpace(ln)
		low := strings.ToLower(s)
		for _, p := range []string{"unknown shorthand flag", "unknown flag", "flag needs an argument", "unknown command", "bad flag syntax", "invalid argument"} {
			if strings.HasPrefix(low, p) {
				return wire.Clip(s, 200)
			}
		}
	}
	if d, err := wire.Parse([]byte(out)); err == nil && wire.HashPattern.MatchString(wire.Text(d["txhash"])) {
		if v, present := d["raw_log"]; !present {
			return ""
		} else if s, isText := v.(string); isText {
			return wire.Clip(strings.TrimSpace(s), 200)
		}
	}
	return wire.Clip(strings.TrimSpace(wire.Clip(out, 200)), 200)
}

func (p *Prover) record() map[string]any {
	path := filepath.Join(p.Dir, RecordName)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
			return wire.Object{}
		}
	}
	if err != nil {
		return nil
	}
	rec, err := wire.Parse(raw)
	if err != nil || wire.Text(rec["challenge"]) == "" {
		return nil
	}
	switch rec["state"] {
	case Proven, WindowClosed, KitBelowFloor, Pending:
		return rec
	default:
		return nil
	}
}

type pair struct {
	k string
	v any
}

// remember stores the receipt durably in the shared key volume before the next step.
func (p *Prover) remember(chal, state string, data ...pair) bool {
	if p.Dir == "" {
		return false
	}
	fields := append([]pair{{"challenge", chal}, {"state", state}}, data...)
	// A receipt for a new attempt can replace an accepted proof that still counts for the draws.
	if state != Proven {
		prior := p.record()
		if prior["state"] != Proven || prior["challenge"] != chal {
			if epoch, height := storedProof(prior); height > 0 {
				fields = append(fields, pair{"last_proven_epoch", epoch}, pair{"last_proven_height", height})
			}
		}
	}
	var b strings.Builder
	b.WriteString("{")
	for i, f := range fields {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(asciijson.Quote(f.k) + ": ")
		switch x := f.v.(type) {
		case string:
			b.WriteString(asciijson.Quote(x))
		case nil:
			b.WriteString("null")
		case []string:
			b.WriteString("[")
			for n, h := range x {
				if n > 0 {
					b.WriteString(", ")
				}
				b.WriteString(asciijson.Quote(h))
			}
			b.WriteString("]")
		case *int64:
			if x == nil {
				b.WriteString("null")
			} else {
				fmt.Fprint(&b, *x)
			}
		default:
			fmt.Fprint(&b, x)
		}
	}
	b.WriteString("}\n")
	if err := wire.PrivateWrite(filepath.Join(p.Dir, RecordName), []byte(b.String())); err != nil {
		if !p.recordWarned {
			p.log("[daemon] the presence receipt could not be saved. Check df -h and restore write access before the next proof. Error: " + err.Error())
			p.recordWarned = true
		}
		return false
	}
	p.recordWarned = false
	return true
}

func (p *Prover) windowClosed(at time.Time, chal string, epoch int64, next *int64, why string) {
	p.remember(chal, WindowClosed, pair{"epoch", epoch}, pair{"next_at", next})
	var nextAt any
	if next != nil {
		nextAt = *next
	}
	p.note(map[string]any{"at": at.Unix(), "result": "window closed", "challenge": prefix12(chal), "next_at": nextAt, "why": why})
	p.log(fmt.Sprintf("[daemon] %s availability window closed for challenge %s... (%s): no proof is sent for it; next challenge at block %s. Check the node and proof with "+hostcmd.Miner("selftest --only C1,C4")+".", p.ID, prefix12(chal), why, nextText(next)))
}

// DrainName is the drain signal in the key directory.
const DrainName = "drain"

// Drain treats a dangling link as present and keeps the previous state on read errors.
func Drain(dir string, prev bool) bool {
	_, err := os.Lstat(filepath.Join(dir, DrainName))
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	return prev
}
