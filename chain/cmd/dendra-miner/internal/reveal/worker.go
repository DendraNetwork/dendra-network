package reveal

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The three states of a weights digest (reveal_worker.py::DIGEST_FOUND and the others), read by the
// reader every create-commit of the miner shares (internal/engine::ReadWeights).
const (
	DigestFound      = engine.WeightsFound
	DigestAbsent     = engine.WeightsAbsent
	DigestUnreadable = engine.WeightsUnreadable
)

// WeightsRetry is how often a digest not found is read again (reveal_worker.py::WEIGHTS_RETRY_S).
const WeightsRetry = 300 * time.Second

// ReadWeightsDigest is found, absent or unreadable, as reveal_worker.py::read_weights_digest says, but
// read as the chain matches it: the SHA-256 of the weights blob that /api/show names, where the Python
// takes the manifest digest of /api/tags (registry follow-up s11, internal/engine::ReadWeights).
func ReadWeightsDigest(model, endpoint string) (string, string, string) {
	return engine.ReadWeights(endpoint, model)
}

// ModelAnchor gives the commits of this worker their --model-id, --weights-hash and --config-hash
// (reveal_worker.py::ModelAnchor).
type ModelAnchor struct {
	Model, Endpoint string
	State, Digest   string
	Detail          string
	// Judge, when set, names the model of an epoch marker instead of Model: the judge in force, its weights and
	// its config_hash (internal/models::MarkerJudge), since the chain refuses a marker that names any other model
	// once the registry is enforced (x/jobs/keeper/job_models.go::commitModelAllowed). An error names no model.
	Judge  func() (id, weights, config string, err error)
	readAt time.Time
	now    func() time.Time
}

// configFlags is presence.CommitConfigFlags, which the tests replace: the help it reads is read once per process.
var configFlags = presence.CommitConfigFlags

// Refresh reads the digest when it is not found and the last read is old enough.
func (a *ModelAnchor) Refresh() bool {
	if a.State == DigestFound || strings.TrimSpace(a.Model) == "" {
		return false
	}
	now := time.Now()
	if a.now != nil {
		now = a.now()
	}
	if !a.readAt.IsZero() && now.Sub(a.readAt) < WeightsRetry {
		return false
	}
	a.readAt = now
	a.State, a.Digest, a.Detail = ReadWeightsDigest(a.Model, a.Endpoint)
	return true
}

// Flags are the model flags of one commit: none without a model, no --weights-hash without a digest.
func (a *ModelAnchor) Flags() []string {
	if a.Judge != nil {
		id, weights, config, err := a.Judge()
		if err != nil || id == "" {
			a.Detail = "the marker names no model: the judge in force is unread"
			if err != nil {
				a.Detail = "the marker names no model: " + err.Error()
			}
			return nil
		}
		out := []string{"--model-id", id}
		if weights != "" {
			out = append(out, "--weights-hash", weights)
		}
		return append(out, configFlags(config)...)
	}
	if strings.TrimSpace(a.Model) == "" {
		return nil
	}
	a.Refresh()
	out := []string{"--model-id", a.Model}
	if a.State == DigestFound {
		out = append(out, "--weights-hash", a.Digest)
	}
	return out
}

// The outcomes of one job that are not a decision of Decide (reveal_worker.py::`REVEALED` and the others).
// WindowClosed is G127's: the jury's window ended, nothing is deposited any more.
const (
	Revealed           = "revealed"
	Incomplete         = "incomplete"
	ReqUnreadable      = "req-unreadable"
	ResUnreadable      = "res-unreadable"
	RegistryUnreadable = "registry-unreadable"
	NoKey              = "no-key"
	JobError           = "job-error"
	WindowClosed       = "window-closed"
	HeightUnread       = "height-unread"
)

// Outcome is what one job's reveal came to. Delivered counts the deposits of this attempt the relay holds.
type Outcome struct {
	Action    string
	Delivered int
	Targets   []string
	Unkeyed   []string
	Detail    string
	Plan      *Plan
}

// Worker is the primary's reveal loop for one identity.
//
// Since G127 a reveal is kept until the jury can no longer use it, not until a first delivery: the jury is
// read again while its window is open, and a juror seated by a replacement round gets its deposit; a juror
// that holds one is never sealed to again. With StatePath set, the deliveries and the jobs owed to a marker
// survive a restart (state.go), a marker refused is tried again after a back-off instead of at the next epoch
// change, and every back-off is bounded so that a last attempt comes before the window's end (window.go).
type Worker struct {
	ID          string
	SK          []byte
	Chain       *chaincli.Chain
	Relay       *relay.Client
	Signer      *relay.Signer
	Kit         *uint64
	EpochBlocks uint64
	NoMarker    bool
	Poll        float64 // seconds, as --poll
	Anchor      *ModelAnchor
	Log         io.Writer
	// StatePath is the reveal state, in the miner's data volume; "" keeps the state in memory for this run only.
	StatePath string
	// Publish receives the status block after every round (the "reveal" block of `dendra-miner status --json`).
	Publish func(map[string]any)
	// Jobs is the job listing this worker shares with the judge of the same process (run_verb.go); nil walks alone.
	Jobs *jobwalk.Shared

	done     map[string]bool
	noted    map[string]string
	attempts map[string]int
	nextTry  map[string]time.Time
	juries   map[string]*Plan
	seated   map[string]uint64
	curEpoch *uint64

	state        *stateDoc
	persist      bool
	written      []byte
	stateAlert   string
	rulesWhy     string
	height       uint64
	heightKnown  bool
	heightRound  bool // the height was read in this round
	markerWhy    map[uint64]string
	firstHeight  uint64
	firstAt      time.Time
	blockSecs    float64
	markerTries  map[uint64]int
	markerNext   map[uint64]time.Time
	markerAlerts map[uint64]string
	phases       map[string]string
	details      map[string]string
	status       map[string]any
}

func (w *Worker) logf(format string, args ...any) {
	if w.Log != nil {
		fmt.Fprintf(w.Log, "[reveal] "+format+"\n", args...)
	}
}

func (w *Worker) init(now time.Time) {
	if w.done == nil {
		w.done, w.noted, w.attempts = map[string]bool{}, map[string]string{}, map[string]int{}
		w.nextTry, w.juries, w.seated = map[string]time.Time{}, map[string]*Plan{}, map[string]uint64{}
		w.markerTries, w.markerNext, w.markerAlerts = map[uint64]int{}, map[uint64]time.Time{}, map[uint64]string{}
		w.phases, w.details, w.markerWhy = map[string]string{}, map[string]string{}, map[uint64]string{}
	}
	if w.EpochBlocks == 0 {
		w.EpochBlocks = EpochBlocksDefault
	}
	if w.state == nil {
		w.state, w.persist, w.stateAlert = loadState(w.StatePath, w.ID, now)
		if w.stateAlert != "" {
			w.logf("alert: %s %s", w.ID, w.stateAlert)
		}
		if w.persist {
			w.written, _ = w.state.encode()
		}
	}
}

// CommitteePubs are the reveal keys of the anchored jurors and of nobody else
// (reveal_helpers.py::committee_pubs): the key the juror anchored on chain, or, only for a juror that
// anchored none, the key the relay caches; an anchored key that is unusable leaves the juror unkeyed.
// The order is the registry's.
func (w *Worker) CommitteePubs(miners []Miner, jury []string) ([]string, map[string]string) {
	wanted := map[string]bool{}
	for _, j := range jury {
		if j != "" && j != w.ID {
			wanted[j] = true
		}
	}
	var order []string
	pubs := map[string]string{}
	for _, m := range miners {
		if m.ID == "" || m.ID == w.ID || !wanted[m.ID] {
			continue
		}
		onchain := strings.TrimSpace(m.EncPubkey)
		if onchain != "" {
			if UsablePub(onchain) {
				if _, seen := pubs[m.ID]; !seen {
					order = append(order, m.ID)
				}
				pubs[m.ID] = onchain
			}
			continue
		}
		r := w.Relay.GetKind("pub", m.ID)
		if p := wire.Text(r["pub"]); r != nil && UsablePub(p) {
			if _, seen := pubs[m.ID]; !seen {
				order = append(order, m.ID)
			}
			pubs[m.ID] = p
		}
	}
	return order, pubs
}

// RevealJob seals the question, the answer and the prompt salt to each target and counts the deposits the
// relay holds, a 409 included (reveal_helpers.py::reveal_job). The key ends with the author.
func (w *Worker) RevealJob(job, prompt, answer string, order []string, pubs map[string]string, salt string) (int, error) {
	held, err := w.sealTo(job, prompt, answer, order, pubs, salt, "")
	return len(held), err
}

// sealTo is RevealJob, naming the targets whose deposit the relay holds. session is what envelopeKey returned.
func (w *Worker) sealTo(job, prompt, answer string, order []string, pubs map[string]string, salt, session string) ([]string, error) {
	pairs := [][2]string{{"prompt", prompt}, {"answer", answer}}
	if salt != "" {
		pairs = append(pairs, [2]string{"psalt", salt})
	}
	if session != "" {
		pairs = append(pairs, [2]string{SessionField, session})
	}
	plain := pythonJSON(pairs)
	defer clear(plain)
	var held []string
	for _, mid := range order {
		sealed, err := SealTo(pubs[mid], plain)
		if err != nil {
			return held, err
		}
		st := w.Relay.PutStatus("reveal", job+"__"+mid+"__"+w.ID, sealed, w.Kit, w.Signer)
		if st == relay.Stored || st == relay.Exists {
			held = append(held, mid)
		}
	}
	return held, nil
}

// RevealDisputed is one disputed job where this miner is the primary
// (reveal_worker.py::reveal_disputed_job): the jury is read before anything is decrypted.
func (w *Worker) RevealDisputed(job string, plan *Plan) Outcome {
	w.init(time.Now())
	return w.revealDisputed(job, plan, &jobRecord{})
}

// revealDisputed is RevealDisputed for the jurors of rec that do not hold their deposit yet, and never once the
// window of the jury is closed.
func (w *Worker) revealDisputed(job string, plan *Plan, rec *jobRecord) Outcome {
	if plan == nil || plan.Action != Seal || len(plan.Members) == 0 {
		p, seated := planFor(w.Chain, job, w.ID)
		plan = &p
		w.seated[job] = seated
	}
	if plan.Action != Seal {
		return Outcome{Action: plan.Action, Detail: plan.Reason}
	}
	w.dateWindow(rec, w.seated[job])
	rec.Members = append([]string{}, plan.Members...)
	if rec.Window != nil && rec.Window.Sealed {
		// A sealed jury's end is a height: without one read in this round nothing is deposited, since an older
		// read could open a window the chain already closed (rule of zero, no default on a safety criterion).
		if !w.heightRound {
			return Outcome{Action: HeightUnread, Plan: plan,
				Detail: "the node's height was not read this round: the window cannot be checked, nothing is deposited"}
		}
		if !rec.Window.Open(w.height) {
			return Outcome{Action: WindowClosed, Plan: plan, Detail: fmt.Sprintf("the window of the jury seated at %d ended at height %d (height read %d)",
				rec.Window.Anchored, rec.Window.Last, w.height)}
		}
	}
	waiting := false
	for _, m := range plan.Members {
		if m != w.ID && !rec.delivered(m) {
			waiting = true
		}
	}
	if !waiting {
		rec.Complete = true
		return Outcome{Action: Revealed, Plan: plan, Detail: "every juror of the jury read holds its deposit"}
	}
	rec.Complete = false
	key := job + "__" + w.ID
	req := w.Relay.GetKind("req", key)
	eph := wire.Text(req["client_eph_pk"])
	prompt, err := openEnvelope(req, w.SK, eph, job, nil)
	if err == errNoEnvelope {
		return Outcome{Action: ReqUnreadable, Detail: "req/" + key + " unreadable at the relay (absent, or no 'ct')", Plan: plan}
	}
	if err != nil {
		return Outcome{Action: JobError, Detail: clip(err.Error(), 200), Plan: plan}
	}
	res := w.Relay.GetKind("res", key)
	answer, err := requestEnvelope(req).Open(res, w.SK, eph, job)
	if err == errNoEnvelope {
		return Outcome{Action: ResUnreadable, Detail: "res/" + key + " unreadable at the relay (absent, or no 'ct')", Plan: plan}
	}
	if err != nil {
		return Outcome{Action: JobError, Detail: clip(err.Error(), 200), Plan: plan}
	}
	miners := ListMiners(w.Chain)
	if miners == nil {
		return Outcome{Action: RegistryUnreadable, Detail: "list-miner unreadable: the jurors' anchored keys are unknown", Plan: plan}
	}
	order, pubs := w.CommitteePubs(miners, plan.Members)
	var unkeyed []string
	for _, m := range plan.Members {
		if _, ok := pubs[m]; !ok {
			unkeyed = append(unkeyed, m)
		}
	}
	if len(pubs) == 0 {
		return Outcome{Action: NoKey, Unkeyed: unkeyed, Detail: fmt.Sprintf("none of the %d anchored juror(s) has a usable key", len(plan.Members)), Plan: plan}
	}
	var todo []string
	for _, m := range order {
		if !rec.delivered(m) {
			todo = append(todo, m)
		}
	}
	held, err := w.sealTo(job, prompt, answer, todo, pubs, PromptSalt(w.SK, job), envelopeKey(req, res, w.SK, eph, job))
	rec.deliver(held...)
	if err != nil {
		return Outcome{Action: JobError, Delivered: len(held), Detail: clip(err.Error(), 200), Plan: plan}
	}
	holding := 0
	for m := range pubs {
		if rec.delivered(m) {
			holding++
		}
	}
	action := Incomplete
	if holding >= len(pubs) {
		action = Revealed
		rec.Complete = true
	}
	targets := append([]string{}, order...)
	sort.Strings(targets)
	return Outcome{action, len(held), targets, unkeyed, fmt.Sprintf("%d of %d keyed juror(s)", holding, len(pubs)), plan}
}

// dateWindow gives rec its window once the jury's seating height and the params are read. The params are read
// for each jury, at its first sight, never once for the process: a vote may change them, and the chain copies
// the ones in force at the seating into the jury (audit_round.go::openSealedRound).
func (w *Worker) dateWindow(rec *jobRecord, seated uint64) {
	if rec.Window != nil || seated == 0 {
		return
	}
	rules, why := w.readRules()
	w.rulesWhy = why
	if win, ok := WindowOf(rules, seated); ok {
		rec.Window = &win
	}
}

func (w *Worker) readRules() (*Rules, string) { return ReadRules(w.Chain) }

// probeHeld marks the jurors of rec whose deposit the relay already holds, read back as a juror reads it: a
// worker that restarted without its state learns what an earlier process delivered.
func (w *Worker) probeHeld(job string, rec *jobRecord) {
	for _, m := range rec.Members {
		if m != w.ID && !rec.delivered(m) && w.Relay.GetKind("reveal", job+"__"+m+"__"+w.ID) != nil {
			rec.deliver(m)
		}
	}
}

// missing is the number of jurors of rec, the primary aside, that do not hold their deposit.
func (w *Worker) missing(rec *jobRecord) int {
	n := 0
	for _, m := range rec.Members {
		if m != w.ID && !rec.delivered(m) {
			n++
		}
	}
	return n
}

// CurrentHeight is the latest block height, or false: without a height no epoch is known and no marker is
// anchored (reveal_worker.py::current_height).
func (w *Worker) CurrentHeight() (uint64, bool) {
	out, _, err := chaincli.Command("", append([]string{"status", "--output", "json"}, w.Chain.NodeFlags()...)...)
	if err != nil {
		return 0, false
	}
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return 0, false
	}
	for _, path := range [][2]string{{"sync_info", "latest_block_height"}, {"SyncInfo", "latest_block_height"}, {"sync_info", "latestBlockHeight"}} {
		// An integer or a string of digits, as the Python accepts; anything else is not a height.
		if n, ok := wire.UintValue(wire.Obj(d[path[0]])[path[1]]); ok {
			return n, true
		}
	}
	return 0, false
}

// observe keeps the latest height read (never a lower one) and the block time measured since the first.
func (w *Worker) observe(h uint64, now time.Time) {
	if !w.heightKnown || h >= w.height {
		w.height, w.heightKnown = h, true
	}
	if w.firstAt.IsZero() {
		w.firstHeight, w.firstAt = h, now
		return
	}
	if h > w.firstHeight && now.After(w.firstAt) {
		w.blockSecs = now.Sub(w.firstAt).Seconds() / float64(h-w.firstHeight)
	}
}

var alreadySet = regexp.MustCompile(`^(?:failed to execute message; message index: [0-9]+: )?index already set: invalid request$`)

// AnchorMarker publishes the job list, then anchors its root (reveal_worker.py::anchor_marker): true when
// anchored or already anchored, false when refused, and unknown (second value false) when no code was read.
func (w *Worker) AnchorMarker(epoch uint64, jobs []string, flags []string) (bool, bool, string) {
	state, why := w.anchorMarker(epoch, jobs, flags)
	return state == markerAnchored || state == markerSent, state != markerUnknown, why
}

// The outcomes of one marker attempt (G127). Sent is a broadcast the mempool accepted: the marker counts once
// the chain holds it, read back at the next attempt, never on the broadcast's word.
const (
	markerAnchored = "anchored"
	markerSent     = "sent"
	markerRefused  = "FAILED"
	markerUnknown  = "UNKNOWN"
	markerFinal    = "GIVEN-UP"
)

// anchorMarker is AnchorMarker, with its outcome. The chain is read first: a marker it holds with this root is
// anchored, whatever an earlier process remembers (a restart between the transaction and the state's write,
// or an "index already set" the CLI prints as text at the simulation of `--gas auto`). A list the relay
// already holds (409, the answer to a retry) is anchored only when it is this epoch's list of the same jobs:
// the relay is write-once, so another list under the key can never be replaced, and a root that is not the
// relay's list would be unverifiable.
func (w *Worker) anchorMarker(epoch uint64, jobs []string, flags []string) (string, string) {
	jobs = uniqueSorted(jobs)
	if len(jobs) == 0 {
		return markerFinal, "no reveal in this epoch: nothing to anchor (no empty marker)"
	}
	root := MerkleRoot(jobs)
	key := MarkerKey(epoch, w.ID)
	if held, ok := w.markerOnChain(key); ok {
		if strings.EqualFold(held, root) {
			return markerAnchored, fmt.Sprintf("%s read on chain with root %s... (%d job(s))", key, root[:16], len(jobs))
		}
		return markerFinal, fmt.Sprintf("%s holds another root on chain (%s...): commits are immutable", key, clip(held, 16))
	}
	list := make([]any, len(jobs))
	for i, j := range jobs {
		list[i] = j
	}
	payload := wire.Object{"epoch": epoch, "miner": w.ID, "root": root, "jobs": list}
	switch w.Relay.PutStatus("reveal", ListKey(epoch, w.ID), payload, w.Kit, w.Signer) {
	case relay.Stored:
	case relay.Exists:
		held, ok := w.heldList(epoch)
		if !ok {
			return markerRefused, "the relay holds a list for this epoch that was not read back: an unverifiable root is not anchored"
		}
		if MerkleRoot(held) != root {
			return markerFinal, fmt.Sprintf("the relay holds another list for epoch %d (%d job(s), root %s...): it cannot be replaced, "+
				"and a root it does not list is not anchored", epoch, len(held), MerkleRoot(held)[:min(16, len(MerkleRoot(held)))])
		}
	default:
		return markerRefused, "the relay refused the list: an unverifiable root is not anchored"
	}
	out, err := w.Chain.TxRetry("create-commit", []string{key, root, fmt.Sprint(len(jobs)), MarkerKind}, flags, func(out string) bool {
		d, code, ok := chaincli.Transaction(out)
		return ok && code != 0 && strings.Contains(wire.Text(d["raw_log"]), "account sequence mismatch")
	})
	// A failed process can still have submitted the marker. Keep the existing broadcast and read-back path.
	if _, failed := err.(*chaincli.TxProcessError); err != nil && !failed {
		return markerRefused, err.Error()
	}
	d, code, ok := chaincli.Transaction(out)
	if ok && code == 0 {
		return markerSent, fmt.Sprintf("%s root %s... (%d job(s)) broadcast, read back on chain at the next attempt", key, root[:16], len(jobs))
	}
	if ok && alreadySet.MatchString(wire.Text(d["raw_log"])) {
		return markerAnchored, key + " already anchored (commits are immutable) - nothing to redo"
	}
	if !ok {
		return markerUnknown, clip(strings.Join(strings.Fields(out), " "), 300)
	}
	return markerRefused, clip(strings.Join(strings.Fields(out), " "), 300)
}

// markerOnChain is the root the chain holds under a marker key (the prompt commit, where `create-commit`
// puts it), and false when the commit is absent or was not read: a read that fails is never "anchored".
func (w *Worker) markerOnChain(key string) (string, bool) {
	d, err := w.Chain.Query("get-commit", key)
	if err != nil {
		return "", false
	}
	c := wire.Obj(d["commit"])
	for _, f := range []string{"promptCommit", "prompt_commit"} {
		if s := strings.TrimSpace(wire.Text(c[f])); s != "" {
			return s, true
		}
	}
	return "", false
}

// markerDelay is the wait before attempt k+1 on a marker: doubling from the poll, up to one epoch at the block
// time this worker measured (the cadence before G127 was one attempt per epoch), or RecheckCap unmeasured.
func (w *Worker) markerDelay(k int) time.Duration {
	limit := RecheckCap
	if w.blockSecs > 0 {
		limit = max(RecheckCap, float64(w.EpochBlocks)*w.blockSecs)
	}
	return seconds(min(limit, max(w.Poll, 0.5)*float64(uint64(1)<<min(max(k, 0), 30))))
}

// heldList reads back the job list the relay holds for this miner's epoch, as the judge reads it
// (judge_worker.go::markerState): its jobs, when it is this epoch's and this miner's.
func (w *Worker) heldList(epoch uint64) ([]string, bool) {
	d := w.Relay.GetKind("reveal", ListKey(epoch, w.ID))
	if d == nil {
		return nil, false
	}
	if e, ok := wire.UintValue(d["epoch"]); !ok || e != epoch || wire.Text(d["miner"]) != w.ID {
		return nil, false
	}
	rows, ok := d["jobs"].([]any)
	if !ok {
		return nil, false
	}
	jobs := make([]string, 0, len(rows))
	for _, r := range rows {
		s, ok := r.(string)
		if !ok {
			return nil, false
		}
		jobs = append(jobs, s)
	}
	if !strings.EqualFold(wire.Text(d["root"]), MerkleRoot(jobs)) {
		return nil, false
	}
	return uniqueSorted(jobs), true
}

// anchorDue anchors the marker of every closed epoch that waits for one and is due: at the epoch change, then
// after a back-off while it is refused, never only at the next change (G127).
func (w *Worker) anchorDue(current uint64, now time.Time) {
	for _, x := range w.state.markerEpochs() {
		if x >= current {
			continue
		}
		if t, ok := w.markerNext[x]; ok && t.After(now) {
			continue
		}
		jobs := w.state.Markers[epochKey(x)]
		var flags []string
		if w.Anchor != nil {
			flags = w.Anchor.Flags()
		}
		flags = append(flags, presence.CommitKitFlags(w.Kit)...)
		state, why := w.anchorMarker(x, jobs, flags)
		w.logf("%s epoch %d marker: %s - %s", w.ID, x, state, why)
		switch state {
		case markerAnchored:
			delete(w.state.Markers, epochKey(x))
			delete(w.markerTries, x)
			delete(w.markerNext, x)
			delete(w.markerWhy, x)
		case markerFinal:
			w.logf("alert: %s epoch %d marker given up: %s", w.ID, x, why)
			w.markerAlerts[x] = why
			delete(w.state.Markers, epochKey(x))
			delete(w.markerTries, x)
			delete(w.markerNext, x)
			delete(w.markerWhy, x)
		default:
			k := w.markerTries[x]
			w.markerTries[x] = k + 1
			w.markerWhy[x] = why
			w.markerNext[x] = now.Add(w.markerDelay(k))
			if k+1 == markerAlertAfter && state != markerSent {
				w.logf("alert: %s epoch %d marker not anchored after %d attempt(s): %s", w.ID, x, k+1, clip(why, 200))
			}
		}
	}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// markerAlertAfter is the number of failed attempts after which a marker still pending is an alert.
const markerAlertAfter = 3

// remaining is the number of blocks before the deadline of rec at the latest height, and whether it has one.
func (w *Worker) remaining(rec *jobRecord) (uint64, bool) {
	if rec == nil || rec.Window == nil || !w.heightKnown {
		return 0, false
	}
	t := rec.Window.Target(w.height)
	if t == 0 {
		return 0, false
	}
	if t <= w.height {
		// Past the first tally a jury in the open is deferred without bound: no deadline is left to beat, so
		// the job keeps its back-off instead of a read every round.
		if !rec.Window.Sealed {
			return 0, false
		}
		return 0, true
	}
	return t - w.height, true
}

// backoff is the delay before the next attempt on a job: RecheckDelay, bounded by its window.
func (w *Worker) backoff(job string, rec *jobRecord) time.Duration {
	k := w.attempts[job]
	w.attempts[job] = k + 1
	left, deadline := w.remaining(rec)
	return seconds(capDelay(RecheckDelay(k, w.Poll), left, deadline, w.blockSecs, w.Poll))
}

// Pass is one round of reveal_worker.py::main's loop.
func (w *Worker) Pass(now time.Time) {
	w.init(now)
	h, hok := w.CurrentHeight()
	w.heightRound = hok
	if hok {
		w.observe(h, now)
		if !w.NoMarker {
			e := EpochOf(h, w.EpochBlocks)
			w.curEpoch = &e
			w.anchorDue(e, now)
		}
	}
	rows, err := ListJobs(w.Chain, w.Jobs)
	if err != nil {
		w.logf("%s list-job unreadable - round skipped (not measured, not 'nothing to do'): %v", w.ID, err)
		w.finish(hok, "list-job unreadable: the disputed jobs were not read this round")
		return
	}
	mine := map[string]bool{}
	for _, row := range rows {
		if !Disputed(row.State) || row.Primary != w.ID || w.done[row.ID] {
			continue
		}
		if !SafeJobID(row.ID) {
			w.logf("%s non-conforming job_id ignored (defensive): %q", w.ID, clip(row.ID, 40))
			w.done[row.ID] = true
			continue
		}
		job := row.ID
		mine[job] = true
		rec := w.state.Jobs[job]
		if rec == nil {
			rec = &jobRecord{Seen: now.Unix()}
			w.state.Jobs[job] = rec
		}
		if rec.Closed {
			continue
		}
		if t, ok := w.nextTry[job]; ok && t.After(now) {
			continue
		}
		o := w.safeReveal(job, rec)
		if o.Plan != nil {
			w.juries[job] = o.Plan
		}
		w.details[job] = o.Detail
		switch o.Action {
		case Revealed:
			if o.Delivered > 0 {
				w.logf("%s revealed %s to %d anchored juror(s)", w.ID, job, o.Delivered)
				w.attempts[job] = 0
			}
			delete(w.noted, job)
			delete(w.juries, job)
			if !w.NoMarker && w.curEpoch != nil && !rec.Marked {
				w.state.mark(*w.curEpoch, job)
				rec.Marked = true
			}
			// The jury is read again while the window is open: a replacement round seats jurors that need their
			// own deposit (audit_round.go::closeCommitPhase).
			w.nextTry[job] = now.Add(w.backoff(job, rec))
			continue
		case WindowClosed:
			// The record stays while the job is disputed, so the alert of a missed reveal stays in the status.
			rec.Closed = true
			if !rec.Complete {
				w.probeHeld(job, rec)
				rec.Complete = w.missing(rec) == 0
			}
			if !rec.Complete {
				w.logf("alert: %s %s: window closed before every juror held its reveal (%d of %d) - %s", w.ID, job,
					countHeld(rec), len(rec.Members), o.Detail)
			}
			continue
		case Incomplete:
			w.logf("%s reveal incomplete for %s: %s accepted the deposit - job kept, retried next round", w.ID, job, o.Detail)
			continue
		case ReqUnreadable, ResUnreadable, RegistryUnreadable, HeightUnread:
			if w.noted[job] != o.Action {
				w.noted[job] = o.Action
				w.logf("%s %s - %s cannot be revealed now; retried every round", w.ID, o.Detail, job)
			}
			continue
		}
		w.nextTry[job] = now.Add(w.backoff(job, rec))
		if w.noted[job] != o.Action {
			w.noted[job] = o.Action
			w.logf("%s %s: nothing sealed (%s) - %s; retried after a back-off", w.ID, job, o.Action, o.Detail)
		}
	}
	// The bookkeeping of a job that left the set is dropped: a resolved job never comes back.
	for _, m := range []map[string]string{w.noted, w.details, w.phases} {
		for job := range m {
			if !mine[job] {
				delete(m, job)
			}
		}
	}
	for job := range w.attempts {
		if !mine[job] {
			delete(w.attempts, job)
		}
	}
	for job := range w.nextTry {
		if !mine[job] {
			delete(w.nextTry, job)
		}
	}
	for job := range w.juries {
		if !mine[job] {
			delete(w.juries, job)
		}
	}
	for job := range w.seated {
		if !mine[job] {
			delete(w.seated, job)
		}
	}
	for job := range w.state.Jobs {
		if !mine[job] {
			delete(w.state.Jobs, job)
		}
	}
	w.finish(hok, "")
}

func countHeld(rec *jobRecord) int {
	n := 0
	for _, m := range rec.Members {
		if rec.delivered(m) {
			n++
		}
	}
	return n
}

// phaseOf is the phase of one job at the latest height.
func (w *Worker) phaseOf(rec *jobRecord) string {
	switch {
	case rec.Closed:
		return PhaseClosed
	case rec.Complete:
		return PhaseRevealed
	case rec.Window == nil || !w.heightKnown:
		return PhaseWaiting
	}
	return rec.Window.Phase(w.height)
}

// finish saves the state, logs the alerts that changed and publishes the status block.
func (w *Worker) finish(heightRead bool, note string) {
	if w.persist {
		if raw, err := w.state.encode(); err == nil && !bytes.Equal(raw, w.written) {
			if err := w.state.write(w.StatePath, raw); err != nil {
				w.logf("alert: %s reveal state not written (%s): a restart would lose it", w.ID, clip(err.Error(), 200))
			} else {
				w.written = raw
			}
		}
	}
	var alerts []any
	if w.stateAlert != "" {
		alerts = append(alerts, w.stateAlert)
	}
	var jobs []any
	ids := make([]string, 0, len(w.state.Jobs))
	for job := range w.state.Jobs {
		ids = append(ids, job)
	}
	sort.Strings(ids)
	for _, job := range ids {
		rec := w.state.Jobs[job]
		phase := w.phaseOf(rec)
		entry := map[string]any{"job": job, "phase": phase, "jurors": len(rec.Members), "holding": countHeld(rec),
			"first_seen": rec.Seen, "detail": w.details[job], "window": nil}
		if rec.Window != nil {
			win := map[string]any{"anchored": rec.Window.Anchored, "sealed": rec.Window.Sealed, "deadline": nil, "last": nil}
			if w.heightKnown {
				if t := rec.Window.Target(w.height); t != 0 {
					win["deadline"] = t
				}
			}
			if rec.Window.Sealed {
				win["last"] = rec.Window.Last
			}
			entry["window"] = win
		} else if w.rulesWhy != "" {
			entry["window_unread"] = w.rulesWhy
		}
		alarming := phase == PhaseLate || phase == PhaseClosing || (phase == PhaseClosed && !rec.Complete)
		if alarming {
			alerts = append(alerts, fmt.Sprintf("%s: %s", job, phase))
		}
		if w.phases[job] != phase {
			if alarming && phase != PhaseClosed { // a closed window is told when it closes (Pass)
				w.logf("alert: %s %s: reveal %s at height %d (%d of %d juror(s) hold it) - %s", w.ID, job, phase, w.height,
					countHeld(rec), len(rec.Members), w.details[job])
			}
			w.phases[job] = phase
		}
		jobs = append(jobs, entry)
	}
	var pending []any
	for _, e := range w.state.markerEpochs() {
		pending = append(pending, e)
		if n := w.markerTries[e]; n >= markerAlertAfter {
			alerts = append(alerts, fmt.Sprintf("marker of epoch %d not anchored after %d attempt(s): %s", e, n, clip(w.markerWhy[e], 160)))
		}
	}
	given := make([]uint64, 0, len(w.markerAlerts))
	for e := range w.markerAlerts {
		given = append(given, e)
	}
	sort.Slice(given, func(i, j int) bool { return given[i] < given[j] })
	for _, e := range given {
		alerts = append(alerts, fmt.Sprintf("marker of epoch %d given up: %s", e, clip(w.markerAlerts[e], 160)))
	}
	if jobs == nil {
		jobs = []any{}
	}
	if pending == nil {
		pending = []any{}
	}
	if alerts == nil {
		alerts = []any{}
	}
	st := map[string]any{"jobs": jobs, "markers_pending": pending, "alerts": alerts, "height": nil, "state_file": nil}
	if w.heightKnown {
		st["height"] = w.height
	}
	if !heightRead {
		st["height_unread"] = "the node's height was not read this round"
	}
	if note != "" {
		st["jobs_unread"] = note // not "unread": that key marks a whole block not read (internal/status::UnreadKey)
	}
	if w.persist {
		st["state_file"] = w.StatePath
	}
	w.status = st
	if w.Publish != nil {
		w.Publish(st)
	}
}

// Status is the last status block (nil before the first round).
func (w *Worker) Status() map[string]any { return w.status }

// safeReveal keeps one job's failure its own, as the Python catches it per job.
func (w *Worker) safeReveal(job string, rec *jobRecord) (o Outcome) {
	defer func() {
		if r := recover(); r != nil {
			o = Outcome{Action: JobError, Detail: clip(fmt.Sprint(r), 200)}
		}
	}()
	// The jury is read at every attempt, never taken from an earlier round: a replacement round can retire a
	// juror between two attempts, and the plan of a jury without a usable key must not outlive that jury.
	return w.revealDisputed(job, nil, rec)
}
