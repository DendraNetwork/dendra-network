package presence

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// RecordName is the settled challenge, kept in the key directory across restarts (miner.py::AVAIL_RECORD).
const RecordName = "availability-last.json"

// CheckEvery is how often the challenge is read (miner.py::AVAIL_CHECK_S).
const CheckEvery = 30 * time.Second

// Record states, as written by miner.py::prove_availability_once.
const (
	Proven        = "proven"
	WindowClosed  = "window_closed"
	KitBelowFloor = "kit_below_floor"
)

// Chain is what a proof needs of the chain CLI: raw reads (their exit code decides between a failed read and
// an unreadable answer), the node flags, one signed message and its fate.
type Chain interface {
	Run(args ...string) Answer
	NodeFlags() []string
	Tx(sub string, pos, flags []string) (string, error)
	Fate(out string) (uint64, bool)
}

// Prover proves one identity's availability: miner.py::prove_availability_once and, with Pass, the
// daemon's _presence_turn.
type Prover struct {
	ID, Dir string
	VSK     []byte
	Chain   Chain
	// Probe is the test inference that must answer right before every proof (a Recorder's Run, over Serving).
	Probe func() Reading
	// Prove is the VRF proof of the challenge (x/jobs/vrf.Prove).
	Prove func(sk, alpha []byte) ([]byte, error)
	// Included says whether a recorded proof's transaction is on this chain with code 0; nil reads it with
	// TxOnChain (miner.py::_tx_on_chain).
	Included func(txhash string) bool
	// Hold is a reason not to attempt a proof now, read before the clock (draining); "" lets it go.
	Hold func() string
	// Allowed is read once the clock lets a proof go: false and "" stops silently (a miner the chain is known
	// not to record, miner.py::registration_allows_proof), false and a reason is noted (an encryption
	// key that differs from the anchored one).
	Allowed func() (bool, string)
	Note    func(name string, value map[string]any)
	Log     func(string)

	Last         string
	at           time.Time
	failedAt     time.Time
	saidFor      string
	recordWarned bool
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

// Reader is every read of the presence task: the chain's node flags inserted before a "--" terminator, as
// miner.py passes *_node() to each of its queries (the challenge, read_plan_applied,
// read_jobs_version). The prover and the epoch reader share it, so no read of the task leaves the node out.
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

// Pass is miner.py::main::_presence_turn: never without a VRF key, never while held, the challenge
// read on its clock (CheckEvery, or at once when forced), and the kit flags read right before the proof.
func (p *Prover) Pass(now time.Time, force bool, kitFlags func() []string) {
	if len(p.VSK) == 0 {
		return
	}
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

// Once is miner.py::prove_availability_once. It returns the settled challenge (proven, or whose window
// closed), or the previous one; a challenge it did not settle is asked again at the next turn.
func (p *Prover) Once(now time.Time, kitFlags []string) string {
	if len(p.VSK) == 0 {
		return p.Last
	}
	start := time.Now()
	clock := func() time.Time { return now.Add(time.Since(start)) }
	a := p.read("query", "jobs", "get-avail-challenge", "--output", "json")
	if !a.OK() {
		// A query that fails raises in the reference, and its handler says the proof was skipped.
		p.skipped(clock(), "the challenge query failed")
		return p.Last
	}
	var parsed any
	dec := json.NewDecoder(strings.NewReader(a.Out))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil || dec.More() {
		// Three states, not two: an unreadable answer needs an operator, an empty challenge needs nothing.
		why := clip(strings.TrimSpace(a.Out), 200)
		p.log(fmt.Sprintf("[daemon] %s availability challenge unreadable (query failed): %s", p.ID, why))
		p.note(map[string]any{"at": clock().Unix(), "result": "challenge unreadable", "why": why})
		return p.Last
	}
	answer, isObject := parsed.(map[string]any)
	if !isObject {
		p.skipped(clock(), "the challenge answer is not an object")
		return p.Last
	}
	if falsy(answer["challenge"]) {
		return p.Last
	}
	chal, isText := answer["challenge"].(string)
	if !isText {
		p.skipped(clock(), "the challenge is not text")
		return p.Last
	}
	if chal == p.Last {
		return p.Last
	}
	// Settled before this process: a closed window is neither sent nor said again; "proven" is trusted only
	// while its transaction is on this chain (a rescue by export keeps the challenge, not the proof).
	rec := p.record()
	if rc, _ := rec["challenge"].(string); rc == chal && rec["challenge"] != nil {
		state, _ := rec["state"].(string)
		if state == WindowClosed {
			p.Last = chal
			return chal
		}
		if state == Proven && p.included(rec["txhash"]) {
			p.Last = chal
			return chal
		}
	}
	epoch, eok := pyInt(answer["epoch"])
	blocks, bok := pyInt(answer["avail_epoch_blocks"])
	if !eok || !bok {
		epoch, blocks = 0, 0
	}
	var deadline, height *int64
	if r := p.read("query", "jobs", "params", "--output", "json"); r.OK() {
		deadline = deadlineOf(r.Out)
	}
	if r := p.read("status"); r.OK() {
		height = heightOf(r.Out)
	}
	state, next := Window(epoch, blocks, deadline, height)
	if state == Stale {
		return p.Last
	}
	if state == Closed {
		p.windowClosed(clock(), chal, epoch, next, fmt.Sprintf("epoch %d accepts proofs up to block %d, the chain is at %d", epoch, epoch*blocks+*deadline, *height))
		p.Last = chal
		return chal
	}
	// The model answers, or no presence: right before the proof, never cached. A probe that did not answer is
	// retried after ProbeRetry, within the same window.
	if !p.failedAt.IsZero() && clock().Sub(p.failedAt) < ProbeRetry {
		return p.Last
	}
	r := Checked(p.Probe)
	if r.State != Answered {
		p.failedAt = clock()
		held := strings.HasPrefix(r.Why, HeldPrefix)
		result := "model did not answer"
		if held {
			result = HeldPrefix
		}
		p.note(map[string]any{"at": clock().Unix(), "result": result, "probe": r.State, "probe_s": r.Seconds, "challenge": prefix12(chal), "why": r.Why})
		if p.saidFor != chal && held {
			p.saidFor = chal
			p.log(fmt.Sprintf("[daemon] %s availability not proven for challenge %s...: no test request was sent (%s). Tried again every %d s while the window is open; said once per challenge.", p.ID, prefix12(chal), r.Why, int(ProbeRetry.Seconds())))
		}
		if p.saidFor != chal {
			p.saidFor = chal
			p.log(fmt.Sprintf("[daemon] %s availability not proven for challenge %s...: the served model did not answer a test request (%s: %s). A miner whose model does not answer is not present: no proof is sent. Tried again every %d s while the window is open; said once per challenge.", p.ID, prefix12(chal), r.State, r.Why, int(ProbeRetry.Seconds())))
		}
		return p.Last
	}
	p.failedAt = time.Time{}
	if p.Prove == nil {
		p.skipped(clock(), "no VRF prover")
		return p.Last
	}
	proof, err := p.Prove(p.VSK, []byte(chal))
	if err != nil {
		p.skipped(clock(), "the VRF proof failed")
		return p.Last
	}
	if len(proof) == 0 {
		p.note(map[string]any{"at": clock().Unix(), "result": "no proof produced", "challenge": prefix12(chal), "why": "the VRF tool returned no proof"})
		return p.Last
	}
	out, _ := p.Chain.Tx("prove-availability", []string{p.ID, chal, hex.EncodeToString(proof)}, kitFlags)
	// What counts is what the chain recorded: the height of an accepted inclusion, never a hope.
	h, ok := p.Chain.Fate(out)
	if !ok || h == 0 {
		why := TxErr(out)
		if strings.Contains(why, "proof too late") {
			closedNext := next
			if blocks <= 0 {
				closedNext = nil
			}
			p.windowClosed(clock(), chal, epoch, closedNext, "the chain said: "+why)
			p.Last = chal
			return chal
		}
		if strings.Contains(why, kit.FloorRefusalMarker) {
			// This process's kit cannot change while it runs; the record does not skip the challenge after a
			// restart, which is when an updated kit runs.
			p.remember([]pair{{"challenge", chal}, {"state", KitBelowFloor}, {"epoch", epoch}})
			p.note(map[string]any{"at": clock().Unix(), "result": "kit below the chain's floor", "challenge": prefix12(chal), "why": why})
			p.log(fmt.Sprintf("[daemon] %s availability proof refused for challenge %s... (%s): this kit is below the chain's min_kit_version. Update the kit; this process sends no proof for this challenge again.", p.ID, prefix12(chal), why))
			p.Last = chal
			return chal
		}
		p.note(map[string]any{"at": clock().Unix(), "result": "refused", "challenge": prefix12(chal), "why": why})
		p.log(fmt.Sprintf("[daemon] %s availability proof refused for challenge %s... (%s) -> not marked proven, will retry", p.ID, prefix12(chal), why))
		return p.Last
	}
	txhash := ""
	if d, _, okTx := chaincli.Transaction(out); okTx {
		txhash = wire.Text(d["txhash"])
	}
	p.remember([]pair{{"challenge", chal}, {"state", Proven}, {"epoch", epoch}, {"height", h}, {"txhash", txhash}})
	p.note(map[string]any{"at": clock().Unix(), "result": "proven", "height": h, "challenge": prefix12(chal), "probe_s": r.Seconds})
	p.log(fmt.Sprintf("[daemon] %s availability PROVEN (VRF) for challenge %s... (the served model answered a test request in %s s)", p.ID, prefix12(chal), pyFloat(r.Seconds)))
	p.Last = chal
	return chal
}

func (p *Prover) skipped(at time.Time, why string) {
	p.note(map[string]any{"at": at.Unix(), "result": "skipped", "why": why})
	p.log(fmt.Sprintf("[daemon] %s availability proof skipped (%s)", p.ID, why))
}

func (p *Prover) included(v any) bool {
	hash := ""
	switch x := v.(type) {
	case string:
		hash = x
	case nil:
	default:
		hash = fmt.Sprint(x)
	}
	if hash == "" || falsy(v) {
		return false
	}
	if p.Included != nil {
		return p.Included(hash)
	}
	return TxOnChain(p.read, hash)
}

// TxOnChain is miner.py::_tx_on_chain: true only for an accepted inclusion of exactly this hash.
func TxOnChain(read func(...string) Answer, hash string) bool {
	if hash == "" {
		return false
	}
	a := read("query", "tx", hash, "--output", "json")
	if !a.OK() {
		return false
	}
	d, err := wire.Parse([]byte(a.Out))
	if err != nil {
		return false
	}
	got := wire.Text(d["txhash"])
	if !wire.HashPattern.MatchString(got) || !strings.EqualFold(got, hash) {
		return false
	}
	height, ok := uintOf(orZero(d, "height"))
	if !ok || height == 0 || height > 0x7fffffffffffffff {
		return false
	}
	code, ok := uintOf(orZero(d, "code"))
	return ok && code <= 0xffffffff && code == 0
}

func orZero(d wire.Object, field string) any {
	if v, ok := d[field]; ok {
		return v
	}
	return "0"
}

// TxErr is miner.py::_tx_err: the CLI usage error, else the parsed refusal reason, else the head of
// the answer.
func TxErr(out string) string {
	for _, ln := range pySplitLines(out) {
		s := strings.TrimSpace(ln)
		low := strings.ToLower(s)
		for _, p := range []string{"unknown shorthand flag", "unknown flag", "flag needs an argument", "unknown command", "bad flag syntax", "invalid argument"} {
			if strings.HasPrefix(low, p) {
				return clip(s, 200)
			}
		}
	}
	if d, err := wire.Parse([]byte(out)); err == nil && wire.HashPattern.MatchString(wire.Text(d["txhash"])) {
		if v, present := d["raw_log"]; !present {
			return ""
		} else if s, isText := v.(string); isText {
			return clip(strings.TrimSpace(s), 200)
		}
	}
	return clip(strings.TrimSpace(clip(out, 200)), 200)
}

func (p *Prover) record() map[string]any {
	if p.Dir == "" {
		return map[string]any{}
	}
	b, err := os.ReadFile(filepath.Join(p.Dir, RecordName))
	if err != nil {
		return map[string]any{}
	}
	var d any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if dec.Decode(&d) != nil || dec.More() {
		return map[string]any{}
	}
	m, _ := d.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

type pair struct {
	k string
	v any
}

// remember is miner.py::_avail_remember: the fields in the reference's order and format. A failed
// write is logged once and never stops the loop: its cost is a proof attempted again after a restart.
func (p *Prover) remember(fields []pair) {
	if p.Dir == "" {
		return
	}
	var b strings.Builder
	b.WriteString("{")
	for i, f := range fields {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyQuote(f.k) + ": ")
		switch x := f.v.(type) {
		case string:
			b.WriteString(pyQuote(x))
		case nil:
			b.WriteString("null")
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
	if err := wire.PrivateWrite(filepath.Join(p.Dir, RecordName), []byte(b.String())); err != nil && !p.recordWarned {
		p.recordWarned = true
		p.log(fmt.Sprintf("[daemon] the settled availability challenge could not be written to %s/%s (%s): after a restart this miner may send a proof for it again. Said once.", p.Dir, RecordName, "write refused"))
	}
}

// windowClosed is miner.py::_window_closed: recorded, noted and said once.
func (p *Prover) windowClosed(at time.Time, chal string, epoch int64, next *int64, why string) {
	p.remember([]pair{{"challenge", chal}, {"state", WindowClosed}, {"epoch", epoch}, {"next_at", next}})
	var nextAt any
	if next != nil {
		nextAt = *next
	}
	p.note(map[string]any{"at": at.Unix(), "result": "window closed", "challenge": prefix12(chal), "next_at": nextAt, "why": why})
	p.log(fmt.Sprintf("[daemon] %s availability window closed for challenge %s... (%s): no proof is sent for it; next challenge at block %s.", p.ID, prefix12(chal), why, nextText(next)))
}

// DrainName is the drain signal in the key directory (miner.py::DRAIN_FILE).
const DrainName = "drain"

// Drain is miner.py::drain_state: true when the drain file exists (a dangling link counts), false
// when it does not, prev when that could not be told.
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

// DrainHold is the Hold of a prover whose drain is read in dir: no proof while draining.
func DrainHold(dir string) func() string {
	draining := false
	return func() string {
		draining = Drain(dir, draining)
		if draining {
			return "draining"
		}
		return ""
	}
}

// pyQuote is Python's json.dumps of a string (ensure_ascii).
func pyQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r >= 0x7f && r < 0x10000):
				fmt.Fprintf(&b, `\u%04x`, r)
			case r >= 0x10000:
				r -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
