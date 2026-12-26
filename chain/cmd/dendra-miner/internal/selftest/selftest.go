// Package selftest is the miner's self-test (`dendra-miner selftest`), the port of
// services/miner_selftest.py, and the serve guard of services/serve_guard.py (G73 step 3).
//
// Every check answers the shape of miner_selftest.py::result: {"id", "name", "state", "measured", "reason",
// "fix"}, and `state` is one of the three words of miner_selftest.py::`STATES`. `ok` and `ko` are readings;
// `unmeasured` means the reading itself failed, and is never folded into either of the other two.
//
// What differs from the Python reference, each named in the bench README (README-step-s3.md):
//   - the exit code: 0 every check ok, 1 at least one ko, 3 no ko but something unmeasured or no check at all
//     (the Python answers 2 there); 2 stays a refusal (arguments, or another self-test holding the lock);
//   - the daemon's heartbeat is the state document of internal/status: the processes of C9 are its tasks, and
//     the heartbeat's fields are read from its blocks (C9 and C12);
//   - C3, C10 and C11 and the advice are not ported yet: each answers unmeasured with its reason;
//   - C13 (fidelity, F26) exists only here, and is skipped with its reason until F26 publishes its references:
//     an unknown fidelity is reported and blocks nothing, so it is out of the exit code.
package selftest

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The three states of a check (miner_selftest.py::`STATES`).
const (
	OK         = "ok"
	KO         = "ko"
	Unmeasured = "unmeasured"
)

// States are the three words, in the reference's order.
var States = []string{OK, KO, Unmeasured}

// Result is one check's answer (miner_selftest.py::result).
type Result struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Measured string `json:"measured"`
	Reason   string `json:"reason"`
	Fix      string `json:"fix"`
}

func result(id, name, state, measured, reason, fix string) Result {
	return Result{ID: id, Name: name, State: state, Measured: measured, Reason: reason, Fix: fix}
}

// Exit codes of the verb, those of run_verb.go: three answers, never two.
const (
	ExitOK         = 0
	ExitKO         = 1
	ExitRefused    = 2
	ExitUnmeasured = 3
)

// Aggregate is the exit code of a run (miner_selftest.py::aggregate): 0 every check ok, 1 at least one ko,
// 3 otherwise. A state that is none of the three words counts as unmeasured, and zero results is 3: a run
// that checked nothing proved nothing. The Python answers 2 where this answers 3 (a named difference).
func Aggregate(results []Result) int {
	if len(results) == 0 {
		return ExitUnmeasured
	}
	ko, other := false, false
	for _, r := range results {
		ko = ko || r.State == KO
		other = other || r.State != OK
	}
	if ko {
		return ExitKO
	}
	if other {
		return ExitUnmeasured
	}
	return ExitOK
}

// Counts are the results per state (miner_selftest.py::counts); an unknown state counts as unmeasured.
func Counts(results []Result) map[string]int {
	c := map[string]int{OK: 0, KO: 0, Unmeasured: 0}
	for _, r := range results {
		switch r.State {
		case OK, KO:
			c[r.State]++
		default:
			c[Unmeasured]++
		}
	}
	return c
}

// Names are the checks, in their order (miner_selftest.py::`NAMES`), and C13.
var Names = map[string]string{"C1": "node RPC", "C2": "node caught up", "C3": "registration and keys",
	"C4": "availability (presence)", "C5": "work queue", "C6": "relay key copy and signed write", "C7": "model",
	"C8": "signed capacity report", "C9": "processes and heartbeat", "C10": "judge engine",
	"C11": "judge role (declared)", "C12": "judge memory", "C13": "fidelity"}

// Order is the order checks run in (miner_selftest.py::`CHECKS`), C13 last.
var Order = []string{"C1", "C2", "C3", "C4", "C5", "C6", "C7", "C8", "C9", "C10", "C11", "C12", "C13"}

// Env is the environment a run reads, as miner_selftest.py reads ctx.env. The verb passes the process
// environment; the `run` integration passes what its settings imply.
type Env map[string]string

// Get is env.get(name, fallback): a name set to "" is a value.
func (e Env) Get(name, fallback string) string {
	if v, ok := e[name]; ok {
		return v
	}
	return fallback
}

// Or is env.get(name) or fallback: a name set to "" takes the fallback.
func (e Env) Or(name, fallback string) string {
	if v := e[name]; v != "" {
		return v
	}
	return fallback
}

func (e Env) judgeOn() bool { return e.Get("DENDRA_MINER_JUDGE", "0") == "1" }

// Options are the flags of a run (miner_selftest.py::parse_args).
type Options struct {
	// Only names the checks to run; nil runs every check, an empty set runs none.
	Only            map[string]bool
	Quick           bool
	Write           bool
	NoWrite         bool
	Deadline        time.Duration
	ReferenceRPC    string
	CapacityURL     string
	PrivateCapacity bool
	NodeID          string
	InventoryError  string
	ID              string
	Keydir          string
	HeightWait      time.Duration
	// StatusPath is the state document, the daemon's heartbeat of the Python reference.
	StatusPath string
	Compose    string
}

// Skipped is a check not run, and why.
type Skipped struct {
	ID  string `json:"id"`
	Why string `json:"why"`
}

// Ctx is what the checks share (miner_selftest.py::Ctx): the environment, the options, and the readings one
// check makes for the next, each read once. Its caches are locked: a check stopped at the deadline may still
// be running.
type Ctx struct {
	Opts      Options
	Env       Env
	node, rpc string
	MID       string
	MIDSource string
	now       func() time.Time

	mu      sync.Mutex
	status  wire.Object
	height  *int64
	params  *reading
	miner   *minerReading
	doc     *status.Document
	docWhy  string
	docRead bool

	judgeOnce sync.Once
	judge     judgeDetail
}

type reading struct {
	p   wire.Object
	why string
}

func newCtx(opts Options, env Env, now func() time.Time) *Ctx {
	c := &Ctx{Opts: opts, Env: env, now: now}
	c.node = env.Get("DENDRA_NODE", "")
	if c.node != "" {
		c.rpc = rpcURL(c.node)
	}
	c.MID, c.MIDSource = identityOf(opts, env)
	return c
}

func (c *Ctx) setStatus(st wire.Object, h int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status, c.height = st, &h
}

func (c *Ctx) readStatus() (wire.Object, *int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, c.height
}

// heartbeat is the state document, read once (miner_selftest.py::Ctx reads hb.read() at its start). The
// document lives in the data volume and outlives the process that wrote it, where the Python heartbeat lives
// in the container's /tmp and dies with it (modea/heartbeat.py::status_path): a document written more than
// status.MaxAge ago, or as far ahead in the future, is not a reading of now, and is not read.
func (c *Ctx) heartbeat() (*status.Document, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.docRead {
		c.docRead = true
		d, err := status.Read(c.Opts.StatusPath)
		if err != nil {
			c.docWhy = "no heartbeat: the state document at " + c.Opts.StatusPath + " was not read (" + err.Error() + ")"
		} else if age := c.now().Sub(d.WrittenAt); age > status.MaxAge || age < -status.MaxAge {
			c.docWhy = fmt.Sprintf("no heartbeat: the state document at %s was written %d s ago (bound %d s either way): "+
				"its task states are not a reading of now", c.Opts.StatusPath, int64(age/time.Second), int64(status.MaxAge/time.Second))
			d = nil
		}
		c.doc = d
	}
	return c.doc, c.docWhy
}

// check is one check of the run.
type check func(ctx context.Context, c *Ctx) Result

var checks = map[string]check{
	"C1": c1RPC, "C2": c2Sync, "C3": c3Registration,
	"C4": c4Presence,
	"C5": c5Queue, "C6": c6Write, "C7": c7Model, "C8": c8Capacity, "C9": c9Processes,
	"C10": c10JudgeEngine,
	"C11": c11JudgeRole,
	"C12": c12JudgeMemory,
}

// crash is what a Python check raises outside its readers: the run reports it unmeasured, as
// miner_selftest.py::run_checks does with any exception a check raises.
type crash struct{ what string }

// Report is the document of a run (miner_selftest.py::document).
type Report struct {
	Schema         int            `json:"schema"`
	Tool           string         `json:"tool"`
	GeneratedAt    string         `json:"generated_at"`
	GeneratedEpoch int64          `json:"generated_epoch"`
	MinerID        string         `json:"miner_id"`
	IdentitySource string         `json:"identity_source"`
	RC             int            `json:"rc"`
	Summary        map[string]int `json:"summary"`
	Skipped        []Skipped      `json:"skipped"`
	Checks         []Result       `json:"checks"`
	Advice         []any          `json:"advice"`
	AdviceUnread   string         `json:"advice_unread"`
}

// Run runs the checks (miner_selftest.py::run_checks) and returns the document. The deadline is kept here:
// a check still running at the deadline is unmeasured, and every check after it is unmeasured without running.
func Run(parent context.Context, opts Options, env Env) *Report {
	return run(parent, opts, env, time.Now, checks)
}

func run(parent context.Context, opts Options, env Env, now func() time.Time, table map[string]check) *Report {
	c := newCtx(opts, env, now)
	var results []Result
	var skipped []Skipped
	var end time.Time
	if opts.Deadline > 0 {
		end = now().Add(opts.Deadline)
	}
	for _, id := range Order {
		if opts.Only != nil && !opts.Only[id] {
			continue
		}
		if (id == "C10" || id == "C11" || id == "C12") && env["DENDRA_MINER_JUDGE"] == "?" {
			results = append(results, result(id, Names[id], Unmeasured, "the judge role is unread", "", ""))
			continue
		}
		if why := skipWhy(id, opts, env); why != "" {
			skipped = append(skipped, Skipped{id, why})
			continue
		}
		if !end.IsZero() && !now().Before(end) {
			results = append(results, result(id, Names[id], Unmeasured,
				fmt.Sprintf("not run: the self-test's deadline (%s s) had passed", seconds(opts.Deadline)),
				"an earlier check used the time this run was given (--deadline-s)", ""))
			continue
		}
		results = append(results, runOne(parent, c, id, table[id], end, opts.Deadline))
	}
	t := now()
	cn := Counts(results)
	return &Report{Schema: 1, Tool: "dendra-miner selftest", GeneratedAt: t.UTC().Format("2006-01-02T15:04:05Z"),
		GeneratedEpoch: t.Unix(), MinerID: c.MID, IdentitySource: c.MIDSource, RC: Aggregate(results),
		Summary: map[string]int{OK: cn[OK], KO: cn[KO], Unmeasured: cn[Unmeasured], "checks": len(results)},
		Skipped: nonNil(skipped), Checks: nonNilResults(results), Advice: []any{},
		AdviceUnread: "key storage, recovery phrase and payout settings were not checked"}
}

func nonNil(s []Skipped) []Skipped {
	if s == nil {
		return []Skipped{}
	}
	return s
}

func nonNilResults(r []Result) []Result {
	if r == nil {
		return []Result{}
	}
	return r
}

// skipWhy is the reason a check is skipped, or "" (miner_selftest.py::run_checks).
func skipWhy(id string, opts Options, env Env) string {
	switch {
	case id == "C7" && opts.Quick:
		return "--quick"
	case id == "C6" && (opts.Quick || opts.NoWrite):
		if opts.Quick {
			return "--quick"
		}
		return "--no-write"
	case (id == "C10" || id == "C12") && !env.judgeOn():
		return "the judge role is off (DENDRA_MINER_JUDGE)"
	case id == "C11" && !env.judgeOn():
		return "the judge role is off (DENDRA_MINER_JUDGE): the capacity report declares off"
	case id == "C13":
		return c13Unpublished
	}
	return ""
}

// c13Unpublished is why C13 (fidelity, F26, R115) is skipped: until F26 publishes its signed reference answers
// there is nothing to replay, and an unknown fidelity is reported without blocking anything (G73 section 5.3), so
// it stays out of the exit code and the counts.
const c13Unpublished = "fidelity: no signed reference answer is published yet (F26), so there is nothing to replay; " +
	"an unknown fidelity blocks nothing"

func runOne(parent context.Context, c *Ctx, id string, fn check, end time.Time, deadline time.Duration) Result {
	ctx, cancel := context.WithCancel(parent)
	if !end.IsZero() {
		ctx, cancel = context.WithDeadline(parent, end)
	}
	defer cancel()
	done := make(chan Result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				what := fmt.Sprint(r)
				if cr, ok := r.(crash); ok {
					what = cr.what
				}
				done <- result(id, Names[id], Unmeasured, "the check itself failed: "+what, "", "")
			}
		}()
		done <- fn(ctx, c)
	}()
	select {
	case r := <-done:
		return r
	case <-ctx.Done():
		if end.IsZero() {
			return result(id, Names[id], Unmeasured, "stopped: the self-test was interrupted", "", "")
		}
		return result(id, Names[id], Unmeasured, fmt.Sprintf("stopped at the self-test's deadline (%s s)", seconds(deadline)),
			"this check had not finished when the time this run was given ran out (--deadline-s)", "")
	}
}

func seconds(d time.Duration) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.6f", d.Seconds()), "0"), ".")
}

// identityOf is the miner identity a run reads (miner_selftest.py::Ctx._identity): --id, then the identity
// the daemon resolved (keyring.py::resolved_identity_file), then DENDRA_SIGN_KEY or MINER_ID.
func identityOf(opts Options, env Env) (string, string) {
	if opts.ID != "" {
		return opts.ID, "--id"
	}
	if v, ok := readResolvedIdentity(opts.Keydir); ok {
		return v, "identity resolved by the daemon (resolved-identity)"
	}
	for _, k := range []string{"DENDRA_SIGN_KEY", "MINER_ID"} {
		if v := strings.TrimSpace(env[k]); v != "" {
			return v, k + " (the daemon has not resolved an identity yet)"
		}
	}
	return "", ""
}

// SLOT0Compose reaches slot 0's compose project where the kit did not name the slot.
const SLOT0Compose = "docker compose -p dendra-miner-mainnet "

// slotCompose is the command that reaches this slot's compose project, in the fixes the report prints.
func slotCompose() string {
	if w := hostcmd.Here(); w.Container != "" {
		return w.Compose("") + " "
	}
	return SLOT0Compose
}

const (
	slot0NewIDFix = ", or join under a new identity: deploy/join.sh --id <new-id>"
	slotKKeyFix   = " of this slot (its own miner-keys volume), from that identity's 24-word recovery phrase"
)

// Retarget replaces slot 0's compose command by prefix in every text of the report
// (miner_selftest.py::retarget). Nothing changes without a prefix.
func (r *Report) Retarget(prefix string) {
	if prefix == "" {
		return
	}
	rep := strings.NewReplacer(slotCompose(), strings.TrimRight(prefix, " \t\n\r\v\f")+" ")
	for i := range r.Checks {
		for _, f := range []*string{&r.Checks[i].Measured, &r.Checks[i].Reason, &r.Checks[i].Fix} {
			*f = strings.ReplaceAll(rep.Replace(*f), slot0NewIDFix, slotKKeyFix)
		}
	}
}

// TextLines is the report for a person (miner_selftest.py::text_lines).
func (r *Report) TextLines() []string {
	var out []string
	for _, x := range r.Checks {
		tag := map[string]string{OK: "[ok]", KO: "[KO]"}[x.State]
		if tag == "" {
			tag = "[??]"
		}
		out = append(out, fmt.Sprintf("  %-5s %s %-32s : %s", tag, x.ID, x.Name, x.Measured))
		if x.State != OK {
			if x.Reason != "" {
				out = append(out, "          why : "+x.Reason)
			}
			if x.Fix != "" {
				out = append(out, "          fix : "+x.Fix)
			}
		} else if x.Reason != "" {
			out = append(out, "          note: "+x.Reason)
		}
	}
	for _, s := range r.Skipped {
		out = append(out, fmt.Sprintf("  [--]  %s %-32s : skipped (%s)", s.ID, Names[s.ID], s.Why))
	}
	s := r.Summary
	line := fmt.Sprintf("  self-test: %d ok, %d ko, %d unmeasured, of %d check(s)", s[OK], s[KO], s[Unmeasured], s["checks"])
	if s["checks"] == 0 {
		line += " -- no check ran: this is not a green"
	}
	return append(out, line)
}

// WriteHost writes the line protocol deploy/testnet-miner/miner_health.sh reads (miner_selftest.py::main,
// --host): the document on one line, the report as text, and a last line with the counts.
func (r *Report) WriteHost(w io.Writer) {
	b, _ := json.Marshal(r)
	fmt.Fprintln(w, "DENDRA_SELFTEST_JSON "+string(b))
	for _, line := range r.TextLines() {
		fmt.Fprintln(w, "DENDRA_SELFTEST_TEXT "+line)
	}
	s := r.Summary
	fmt.Fprintf(w, "DENDRA_SELFTEST_END rc=%d ok=%d ko=%d unmeasured=%d checks=%d\n", r.RC, s[OK], s[KO], s[Unmeasured], s["checks"])
}

// ParseOnly reads --only (miner_selftest.py::parse_args): names separated by commas, case and spaces ignored,
// an unknown name refused. C13 is a name here and not in the Python.
func ParseOnly(v string) (map[string]bool, error) {
	only := map[string]bool{}
	var bad []string
	for _, part := range strings.Split(v, ",") {
		id := strings.ToUpper(strings.TrimSpace(part))
		if id == "" {
			continue
		}
		if _, ok := Names[id]; !ok {
			bad = append(bad, part)
			continue
		}
		only[id] = true
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("--only: unknown check(s) %s (C1..C13)", strings.Join(bad, ", "))
	}
	return only, nil
}
