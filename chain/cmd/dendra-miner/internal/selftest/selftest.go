// Package selftest checks miner health and model placement before work starts.
package selftest

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The three states of a check.
const (
	OK         = "ok"
	KO         = "ko"
	Unmeasured = "unmeasured"
)

// Result is one check's answer.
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
	ExitOK = 0
	ExitKO = 1

	ExitUnmeasured = 3
)

// Aggregate gives failures precedence over incomplete checks. Unknown states count as unmeasured.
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

// Counts are the results per state; an unknown state counts as unmeasured.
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

// Names lists the checks, including C13.
var Names = map[string]string{"C1": "node RPC", "C2": "node caught up", "C3": "registration and keys",
	"C4": "availability (presence)", "C5": "work queue", "C6": "relay key copy and signed write", "C7": "model",
	"C8": "signed capacity report", "C9": "processes and heartbeat", "C10": "judge engine",
	"C11": "judge role (declared)", "C12": "judge memory", "C13": "fidelity"}

// Order sets the sequence of checks, C13 last.
var Order = []string{"C1", "C2", "C3", "C4", "C5", "C6", "C7", "C8", "C9", "C10", "C11", "C12", "C13"}

// Env carries either the command's process environment or the daemon's resolved settings.
type Env map[string]string

// Get uses the fallback only for an unset variable.
func (e Env) Get(name, fallback string) string {
	if v, ok := e[name]; ok {
		return v
	}
	return fallback
}

// Or uses the fallback for an unset or empty variable.
func (e Env) Or(name, fallback string) string {
	if v := e[name]; v != "" {
		return v
	}
	return fallback
}

func (e Env) judgeOn() bool { return e.Get("DENDRA_MINER_JUDGE", "0") == "1" }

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
	StatusPath      string
	Compose         string
}

// Skipped is a check not run, and why.
type Skipped struct {
	ID  string `json:"id"`
	Why string `json:"why"`
}

// Ctx shares readings across checks in a single run.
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

// The state file survives restarts. Ignore readings more than status.MaxAge away in either direction.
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

// crash reports a check that failed outside its readers as unmeasured.
type crash struct{ what string }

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

// Run executes the checks and returns the document. The deadline is kept here:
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

// Fidelity cannot be measured until signed reference answers are available.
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

// identityOf returns the miner identity a run reads: --id, then the identity
// the daemon resolved, then DENDRA_SIGN_KEY or MINER_ID.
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
// Nothing changes without a prefix.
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

// TextLines is the report for a person.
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

// WriteHost emits a single JSON line, the text report and a final line of counts for miner_health.sh.
func (r *Report) WriteHost(w io.Writer) {
	b, _ := json.Marshal(r)
	fmt.Fprintln(w, "DENDRA_SELFTEST_JSON "+string(b))
	for _, line := range r.TextLines() {
		fmt.Fprintln(w, "DENDRA_SELFTEST_TEXT "+workmodel.Display(line))
	}
	s := r.Summary
	fmt.Fprintf(w, "DENDRA_SELFTEST_END rc=%d ok=%d ko=%d unmeasured=%d checks=%d\n", r.RC, s[OK], s[KO], s[Unmeasured], s["checks"])
}

// ParseOnly reads --only: names separated by commas, case and spaces ignored,
// an unknown name refused.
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
