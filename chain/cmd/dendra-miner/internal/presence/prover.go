package presence

import (
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// RecordName stores the pending or settled challenge in the key directory across restarts.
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
	// Hold is a reason not to attempt a proof now, read before the clock (draining); "" lets it go.
	Hold func() string
	// Allowed is read once the clock lets a proof go: false and "" stops silently (a miner the chain is known
	// not to record, miner.py::registration_allows_proof), false and a reason is noted (an encryption
	// key that differs from the anchored one).
	Allowed func() (bool, string)
	Note    func(name string, value map[string]any)
	Log     func(string)

	Last             string
	at               time.Time
	failedAt         time.Time
	saidFor          string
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
		why := "the challenge query failed"
		if detail := clip(strings.TrimSpace(a.Err), 200); detail != "" {
			why += ": " + detail
		}
		p.skipped(clock(), why)
		return p.Last
	}
	answer, err := wire.Parse([]byte(a.Out))
	if err != nil {
		why := clip(err.Error(), 200)
		p.log(fmt.Sprintf("[daemon] %s availability challenge unreadable: %s", p.ID, why))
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
	if chal == "" {
		return p.Last
	}
	if chal == p.Last {
		return p.Last
	}
	// Serialize receipt checks and submission across the daemon and standalone presence processes.
	// A pending or previously proven challenge needs a readable inclusion before its fate is known.
	if p.Dir == "" {
		p.skipped(clock(), "no presence record directory")
		return p.Last
	}
	lock, release := selftest.OneAtATime(selftest.Env{"DENDRA_SELFTEST_LOCK": filepath.Join(p.Dir, ".presence.lock")}, p.Dir)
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
	if rec["challenge"] == chal {
		switch rec["state"] {
		case WindowClosed:
			p.Last = chal
			return chal
		case Proven, "pending":
			hash := wire.Text(rec["txhash"])
			height, accepted := TxOnChain(p.read, hash)
			if height == 0 {
				p.skipped(clock(), "the previous proof has no readable inclusion")
				return p.Last
			}
			if accepted {
				if rec["state"] != "proven" {
					p.remember([]pair{{"challenge", chal}, {"state", Proven}, {"epoch", rec["epoch"]}, {"height", height}, {"txhash", hash}})
					p.note(map[string]any{"at": clock().Unix(), "result": "proven", "height": height, "challenge": prefix12(chal)})
				}
				p.Last = chal
				return chal
			}
		}
	}
	epoch, eok := windowNumber(answer, "epoch")
	blocks, bok := windowNumber(answer, "avail_epoch_blocks")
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
	// Reserve the challenge before signing. An interrupted broadcast can land even without a reply.
	if !p.remember([]pair{{"challenge", chal}, {"state", "pending"}, {"epoch", epoch}}) {
		return p.Last
	}
	out, _ := p.Chain.Tx("prove-availability", []string{p.ID, chal, hex.EncodeToString(proof)}, kitFlags)
	tx, code, broadcast := chaincli.Transaction(out)
	if broadcast && (code == 0 || chaincli.InMempoolCache(tx, code)) {
		p.remember([]pair{{"challenge", chal}, {"state", "pending"}, {"epoch", epoch}, {"txhash", wire.Text(tx["txhash"])}})
	}
	// What counts is what the chain recorded: the height of an accepted inclusion, never a hope.
	h, ok := p.Chain.Fate(out)
	if !ok || h == 0 {
		why := TxErr(out)
		simulationRefused := strings.HasPrefix(strings.TrimSpace(out), "Error:") && strings.Contains(why, "failed to simulate tx")
		if (broadcast && code != 0 && !chaincli.InMempoolCache(tx, code)) || h > 0 || simulationRefused {
			if err := os.Remove(filepath.Join(p.Dir, RecordName)); err != nil {
				p.skipped(clock(), "the rejected proof receipt could not be cleared")
				return p.Last
			}
		} else {
			p.note(map[string]any{"at": clock().Unix(), "result": "inclusion unverified", "challenge": prefix12(chal), "why": why})
			return p.Last
		}
		if strings.Contains(why, "proof too late") {
			p.windowClosed(clock(), chal, epoch, next, "the chain said: "+why)
			p.Last = chal
			return chal
		}
		if strings.Contains(why, kit.FloorRefusalMarker) {
			if len(kitFlags) == 0 {
				p.skipped(clock(), "the chain requires a kit version; the upgrade and CLI readings will be retried")
				return p.Last
			}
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
	txhash := wire.Text(tx["txhash"])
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

// TxOnChain returns a positive height only for a readable inclusion of this exact hash.
func TxOnChain(read func(...string) Answer, hash string) (uint64, bool) {
	if !wire.HashPattern.MatchString(hash) {
		return 0, false
	}
	a := read("query", "tx", hash, "--output", "json")
	d, code, ok := chaincli.Transaction(a.Out)
	if !a.OK() || !ok || !strings.EqualFold(wire.Text(d["txhash"]), hash) {
		return 0, false
	}
	height, ok := wire.UintValue(d["height"])
	if !ok || height == 0 || height > math.MaxInt64 {
		return 0, false
	}
	return height, code == 0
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
	case Proven, WindowClosed, KitBelowFloor, "pending":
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
func (p *Prover) remember(fields []pair) bool {
	if p.Dir == "" {
		return false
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
	if err := wire.PrivateWrite(filepath.Join(p.Dir, RecordName), []byte(b.String())); err != nil {
		if !p.recordWarned {
			p.log("[daemon] the presence receipt could not be saved: " + err.Error())
			p.recordWarned = true
		}
		return false
	}
	p.recordWarned = false
	return true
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
