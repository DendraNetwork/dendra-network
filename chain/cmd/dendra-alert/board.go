package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The board is a second, optional view for the owner: one message in a private channel that every
// pass rewrites with the state of the network, and one summary message every few hours
// (DENDRA_ALERT_BOARD_SUMMARY_EVERY_H). Its webhook is
// the board-webhook file; without that file the board is off. It shows numbers and our own words
// only, never a text an operator declared, so nothing in it can carry markdown or a link.

// Colors of the board, by state.
const (
	colorFiring     = 0xD93025 // an alert is firing
	colorUnreadable = 0xE8A317 // nothing fires, but a check or a source could not be read
	colorQuiet      = 0x2E9E5B // nothing fires and everything was read
)

// Limits the chat sets on one embed, in characters.
const (
	embedMaxTotal       = 6000
	embedMaxFields      = 25
	embedMaxValue       = 1024
	embedMaxDescription = 4096
)

const (
	boardTitle    = "Dendra network"
	summaryTitle  = "Dendra network, summary"
	boardFooter   = "Rewritten at every pass of dendra-alert"
	maxBoardReply = 1 << 20
)

// messageIDRE is the only form of a message id that goes into a URL.
var messageIDRE = regexp.MustCompile(`^[0-9]{1,20}$`)

// ------------------------------------------------------------------------------- reading the feeds

// jint is a whole number read from a feed. A field the feed omits keeps the zero value, a known 0,
// since the feeds leave zeros out; null means the feed could not measure it. Any other form fails
// the read of the feed.
type jint struct {
	n    int64
	null bool
}

func (j *jint) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		*j = jint{null: true}
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*j = jint{n: n}
	return nil
}

func (j jint) fig() fig {
	if j.null {
		return fig{}
	}
	return fig{n: j.n, ok: true}
}

// count is a jint that cannot be negative, as every count of the board.
type count struct{ jint }

func (c *count) UnmarshalJSON(b []byte) error {
	if err := c.jint.UnmarshalJSON(b); err != nil {
		return err
	}
	if c.n < 0 {
		return fmt.Errorf("a count of %d", c.n)
	}
	return nil
}

// jbool is a flag read from a feed: omitted is false, null is unknown.
type jbool struct {
	v    bool
	null bool
}

func (j *jbool) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		*j = jbool{null: true}
		return nil
	}
	var v bool
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*j = jbool{v: v}
	return nil
}

// section is an object of a feed that may be null, which means the feed could not measure it: every
// number in it then shows as "?". An omitted section reads as an object of zeros, like an omitted number,
// unless the reader requires it (set tells whether the feed sent it at all).
type section[T any] struct {
	v    T
	null bool
	set  bool
}

func (s *section[T]) UnmarshalJSON(b []byte) error {
	s.set = true
	if string(bytes.TrimSpace(b)) == "null" {
		s.null = true
		return nil
	}
	return json.Unmarshal(b, &s.v)
}

// capacityFeed is what the board reads from the capacity registry.
type capacityFeed struct {
	LiveNodes count `json:"live_nodes"`
	Onchain   section[struct {
		Measured jbool  `json:"measured"`
		Present  *count `json:"present"`
	}] `json:"onchain"`
	Verified section[struct {
		LiveNodes  count `json:"live_nodes"`
		GPUs       count `json:"gpus"`
		VRAMMB     count `json:"vram_total_mb"`
		JudgeRoles section[struct {
			Active count `json:"active"`
		}] `json:"judge_roles"`
		Kits section[map[string]count] `json:"kit_versions"`
	}] `json:"verified"`
}

// proofRefresh dates what the proof feed serves (the_proof.py::publish): current is false while its
// builds fail and it serves the last snapshot kept, and the snapshot time is null while none was built.
type proofRefresh struct {
	Current      *bool  `json:"current"`
	Generated    *int64 `json:"snapshot_generated_at"`
	FailingSince *int64 `json:"failing_since"`
}

// proofFeed is what the board reads from the proof feed.
type proofFeed struct {
	Refresh *proofRefresh `json:"refresh"`
	Jobs    section[struct {
		Total   count `json:"total"`
		Settled count `json:"settled"`
		// The audits by state. audit_outcomes is null as soon as one of its classes could not be read.
		Quorum      *count `json:"resolved_by_quorum"`
		Adjudicated *count `json:"resolved_by_adjudication"`
		Pending     *count `json:"audit_pending"`
		Deferred    *count `json:"deferred_no_jury"`
	}] `json:"jobs"`
	Audits section[struct {
		Opened     count `json:"audits_opened"`
		Verified   count `json:"verified"`
		InProgress count `json:"in_progress"`
	}] `json:"audit_outcomes"`
	Held section[struct {
		Count count `json:"count"`
		Total count `json:"total_udndr"`
	}] `json:"held"`
	Slashes section[struct {
		Events count `json:"events"`
		Total  count `json:"total_udndr"`
	}] `json:"slashes"`
}

// check refuses a payload that holds no built snapshot. Before its first build, or after failed builds
// with nothing kept, the feed serves its refresh section alone: read as zeros, its absent sections
// would be numbers nobody measured.
func (p proofFeed) check() error {
	r := p.Refresh
	switch {
	case r == nil || r.Current == nil:
		return errors.New("the proof feed carries no refresh.current")
	case r.Generated == nil:
		return errors.New("the proof feed has built no snapshot yet (refresh.snapshot_generated_at is null)")
	}
	for _, s := range []struct {
		name string
		set  bool
	}{{"jobs", p.Jobs.set}, {"audit_outcomes", p.Audits.set}, {"held", p.Held.set}, {"slashes", p.Slashes.set}} {
		if !s.set {
			return fmt.Errorf("the proof feed lacks its %s section", s.name)
		}
	}
	return nil
}

// added is the sum of counts the feed must have sent: one it left out or could not measure makes it unknown.
func added(parts ...*count) fig {
	sum := fig{ok: true}
	for _, p := range parts {
		if p == nil || p.null {
			return fig{}
		}
		sum.n += p.n
	}
	return sum
}

// programmeFeed is what the board reads from the status of the season programme. The list of ungraded
// days keeps the rule of the grading check: an absent list is not an empty one.
type programmeFeed struct {
	Day   jint  `json:"day"`
	Ended jbool `json:"ended"`
	Rules section[struct {
		EndTime string `json:"end_time"`
	}] `json:"rules"`
	Ungraded *[]int `json:"ungraded_ranked_days"`
}

// readFeed reads one source of the board. An answer of null fails: it is not a feed of zeros.
func readFeed[T any](ctx context.Context, a *app, url string) (T, error) {
	var s section[T]
	if err := a.getJSON(ctx, url, &s); err != nil {
		return s.v, err
	}
	if s.null {
		return s.v, fmt.Errorf("GET %s: the answer is null", url)
	}
	return s.v, nil
}

type boardWorkloadFeed struct {
	Network struct {
		Fairness struct {
			Mean, Gini *float64
			Min, Max   *int
			BelowHalf  *int `json:"below_half"`
		} `json:"fairness"`
		Fees struct{ Value *int64 } `json:"fees_settled_udndr"`
		Gas  struct{ Value *int64 } `json:"gas_spent_udndr"`
	}
	Classes []struct {
		Class         string
		Serving       *int `json:"latest_serving_miners"`
		Drawn         *int
		AnsweredDrawn *int                        `json:"answered_drawn"`
		Service       struct{ P50 *float64 }      `json:"service_seconds"`
		Speed         struct{ P50, P90 *float64 } `json:"tokens_per_second"`
		Fairness      struct{ Mean *float64 }     `json:"fairness"`
	}
}

var workloadClassLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

func (a *app) workloadBoard(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, min(15*time.Second, time.Duration(a.cfg.readS)*time.Second))
	defer cancel()
	raw, err := a.runCmd(ctx, "/opt/dendra-host/workload_measure.sh", "board")
	var feed *boardWorkloadFeed
	if err != nil || len(raw) > maxBoardReply || json.Unmarshal(raw, &feed) != nil || feed == nil || feed.Classes == nil {
		return "?"
	}
	whole := func(v *int) string {
		if v == nil || *v < 0 {
			return "?"
		}
		return strconv.Itoa(*v)
	}
	number := func(v *float64, format string) string {
		if v == nil || *v < 0 {
			return "?"
		}
		return fmt.Sprintf(format, *v)
	}
	amount := func(v *int64) string {
		if v == nil || *v < 0 {
			return "?"
		}
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", float64(*v)/1e6), "0"), ".")
	}
	f := feed.Network.Fairness
	fairness := fmt.Sprintf("Fairness  Gini %s, mean %s, %s to %s, %s under half",
		number(f.Gini, "%.2f"), number(f.Mean, "%.3g"), whole(f.Min), whole(f.Max), whole(f.BelowHalf))
	money := fmt.Sprintf("%s DNDR escrow, %s DNDR gas recorded", amount(feed.Network.Fees.Value), amount(feed.Network.Gas.Value))
	lines := []string{"Serving count from each class's last sampled model"}
	remaining := embedMaxValue - len(lines[0]) - len(fairness) - len(money) - 48
	for i, c := range feed.Classes {
		if !workloadClassLabel.MatchString(c.Class) {
			continue
		}
		answered := "?"
		if c.Drawn != nil && *c.Drawn > 0 && c.AnsweredDrawn != nil && *c.AnsweredDrawn >= 0 && *c.AnsweredDrawn <= *c.Drawn {
			answered = fmt.Sprintf("%.0f%%", 100*float64(*c.AnsweredDrawn)/float64(*c.Drawn))
		}
		line := fmt.Sprintf("%s  %s serving  %s answered  %s s  %s / %s tok/s  %s settled/miner", c.Class,
			whole(c.Serving), answered, number(c.Service.P50, "%.3g"), number(c.Speed.P50, "%.3g"),
			number(c.Speed.P90, "%.3g"), number(c.Fairness.Mean, "%.3g"))
		remaining -= len(line) + 1
		if remaining < 0 {
			lines = append(lines, fmt.Sprintf("%d more class rows", len(feed.Classes)-i))
			break
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, fairness, money), "\n")
}

type kitCount struct {
	kit int
	n   fig
}

// kits reads verified.kit_versions as numbers, highest kit first. A key that is not a kit number
// written plainly fails the read of the registry: a key is never shown as it was sent.
func (c capacityFeed) kits() ([]kitCount, error) {
	out := []kitCount{}
	for k, n := range c.Verified.v.Kits.v {
		v, err := strconv.Atoi(k)
		if err != nil || v < 0 || strconv.Itoa(v) != k {
			return nil, fmt.Errorf("verified.kit_versions holds the key %q, which is not a kit number", clean(k, 30))
		}
		out = append(out, kitCount{kit: v, n: n.fig()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].kit > out[j].kit })
	return out, nil
}

// provenNodes is verified.live_nodes, unknown when the verified section is null.
func (c capacityFeed) provenNodes() fig {
	return within(c.Verified.null, c.Verified.v.LiveNodes.fig())
}

// judgesActive is verified.judge_roles.active, unknown when either section is null.
func (c capacityFeed) judgesActive() fig {
	v := c.Verified
	return within(v.null || v.v.JudgeRoles.null, v.v.JudgeRoles.v.Active.fig())
}

// activeMiners reads the registry's presence count. The feed writes an explicit zero.
func (c capacityFeed) activeMiners() fig {
	oc := c.Onchain
	if oc.null || oc.v.Measured.null || !oc.v.Measured.v || oc.v.Present == nil {
		return fig{}
	}
	return oc.v.Present.fig()
}

// kitsText writes the proven kit counts, highest kit first: "kit 4: 57, kit 3: 11".
func kitsText(kits []kitCount) string {
	if len(kits) == 0 {
		return "none"
	}
	parts := make([]string, len(kits))
	for i, k := range kits {
		parts[i] = fmt.Sprintf("kit %d: %s", k.kit, k.n)
	}
	return strings.Join(parts, ", ")
}

// ---------------------------------------------------------------------------------------- figures

// fig is one figure of the board: a known number, or unknown, which shows as "?".
type fig struct {
	n  int64
	ok bool
}

func (f fig) String() string {
	if !f.ok {
		return "?"
	}
	return thousands(f.n)
}

// ptr is the figure as the snapshot stores it: nil, written as null, when it is unknown.
func (f fig) ptr() *int64 {
	if !f.ok {
		return nil
	}
	n := f.n
	return &n
}

// within gives f when its section was measured, and unknown when the section is null.
func within(sectionNull bool, f fig) fig {
	if sectionNull {
		return fig{}
	}
	return f
}

// thousands writes a whole number with a comma between groups of three digits: 387,116.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var out strings.Builder
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteByte(s[i])
	}
	return sign + out.String()
}

// dndr writes an amount of udndr in DNDR with two decimals, rounded to the nearest hundredth.
func dndr(f fig) string {
	if !f.ok {
		return "?"
	}
	cents := f.n / 10000
	if f.n%10000 >= 5000 {
		cents++
	}
	return thousands(cents/100) + "." + fmt.Sprintf("%02d", cents%100)
}

// ago writes the age of the latest block against the clock of the pass. A block ahead of the clock
// says so: clamped to zero it would read as the freshest block possible.
func ago(d time.Duration) string {
	s := int64(d / time.Second)
	switch {
	case s < 0:
		return thousands(-s) + " s ahead of this host's clock"
	case s < 60:
		return fmt.Sprintf("%d s ago", s)
	case s < 3600:
		return fmt.Sprintf("%d min ago", s/60)
	case s < 48*3600:
		return fmt.Sprintf("%d h ago", s/3600)
	}
	return thousands(s/86400) + " days ago"
}

// atMinute writes a unix time to the minute in UTC, or "?" when it is unknown.
func atMinute(sec *int64) string {
	if sec == nil {
		return "?"
	}
	return time.Unix(*sec, 0).UTC().Format("2006-01-02 15:04") + " UTC"
}

// delta writes the change of a figure since the last summary, or "?" when either side is unknown.
func delta(now fig, then *int64) string {
	if !now.ok || then == nil {
		return "?"
	}
	d := now.n - *then
	if d < 0 {
		return "-" + thousands(-d)
	}
	return "+" + thousands(d)
}

// ---------------------------------------------------------------------------------- composing it

type sourceErr struct {
	name string
	err  error
}

type embedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

type embedFooter struct {
	Text string `json:"text"`
}

type embed struct {
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Color       int          `json:"color"`
	Fields      []embedField `json:"fields"`
	Footer      embedFooter  `json:"footer"`
	Timestamp   string       `json:"timestamp"`
}

// boardView is the board of one pass: what the live message shows, and the figures the
// summary compares with the previous one.
type boardView struct {
	firing     []string
	unreadable []string
	stale      []string // sources that answered with figures they could not refresh, and why
	errs       []sourceErr
	fields     []embedField
	workload   string

	height, settled, opened, concluded fig
	nodes, miners, judges, seasonDay   string
	mainnet                            bool
}

// firingKeys lists the alerts that fire after this pass, delivered or not: the findings of each check
// that read, and for a check that could not read, the alerts it raised before, which stay as they are,
// and its unreadable alert once unknown, its count of failed reads in a row after this pass, reaches
// unknownN, as reconcile decides it.
func firingKeys(st *alertState, results []namedResult, unknown map[string]int, unknownN int) []string {
	set := map[string]bool{}
	for _, nr := range results {
		if nr.res.Err != nil || nr.res.paused {
			for k, rec := range st.Alerts {
				if rec.Check == nr.name {
					set[k] = true
				}
			}
			if !nr.res.paused && unknown[nr.name] >= unknownN {
				set[nr.name+"-unreadable"] = true
			}
			continue
		}
		for _, f := range nr.res.Findings {
			set[f.Key] = true
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// composeBoard reads the sources of the board and builds its fields; firing lists the alerts that fire
// after the pass. The node, its memory and the payout cron come from what the checks of the pass read.
// Capacity, proof and programme are read here side by side, so that the board waits for the slowest
// of them and not for their sum.
func (a *app) composeBoard(ctx context.Context, firing []string, results []namedResult) boardView {
	now := a.now()
	b := boardView{firing: firing}
	byName := map[string]checkResult{}
	for _, nr := range results {
		byName[nr.name] = nr.res
		if nr.res.Err != nil {
			b.unreadable = append(b.unreadable, nr.name)
		}
	}
	var (
		capFeed                   capacityFeed
		proof                     proofFeed
		prog                      programmeFeed
		capErr, proofErr, progErr error
		wg                        sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); capFeed, capErr = readFeed[capacityFeed](ctx, a, a.cfg.capacity) }()
	go func() { defer wg.Done(); proof, proofErr = readFeed[proofFeed](ctx, a, a.cfg.proof) }()
	go func() {
		defer wg.Done()
		if !a.cfg.mainnet {
			prog, progErr = readFeed[programmeFeed](ctx, a, a.cfg.programme+"/status")
		} else {
			b.workload = a.workloadBoard(ctx)
		}
	}()
	wg.Wait()
	if capErr == nil {
		b.miners = capFeed.activeMiners().String()
	} else {
		b.miners = "?"
	}
	var kits []kitCount
	if capErr == nil {
		kits, capErr = capFeed.kits()
	}
	if proofErr == nil {
		proofErr = proof.check()
	}
	// A proof feed whose builds fail serves the last snapshot it kept: its figures are real but old.
	stale := proofErr == nil && !*proof.Refresh.Current
	if stale {
		b.stale = append(b.stale, "proof, figures of "+atMinute(proof.Refresh.Generated)+
			", its refresh failing since "+atMinute(proof.Refresh.FailingSince))
	}
	var days []int
	if progErr == nil && prog.Ungraded != nil {
		days, progErr = normalizeDays(*prog.Ungraded)
	}
	for _, s := range []sourceErr{{"capacity", capErr}, {"proof", proofErr}, {"programme", progErr}} {
		if s.err != nil {
			b.unreadable = append(b.unreadable, s.name)
			b.errs = append(b.errs, s)
		}
	}
	// A check and a source can share a name (the proof check and the proof feed): it is named once.
	b.unreadable = unique(b.unreadable)

	add := func(name, value string) {
		b.fields = append(b.fields, embedField{Name: name, Value: value, Inline: true})
	}
	// A field of a check shows what that check read; a skipped check shows nothing it did not read.
	fromCheck := func(name string, show func(checkResult) string) string {
		r, ran := byName[name]
		switch {
		case r.paused:
			return r.Note
		case !ran:
			return "not checked (skipped)"
		case r.Err != nil:
			return "?"
		}
		return show(r)
	}
	// A field of a source shows "?" whole when the source could not be read.
	fromSource := func(err error, show func() string) string {
		if err != nil {
			return "?"
		}
		return show()
	}

	if r, ran := byName["blocks"]; ran && r.Err == nil && r.fig.height > 0 {
		b.height = fig{n: r.fig.height, ok: true}
	}
	add("Height", fromCheck("blocks", func(checkResult) string { return b.height.String() }))
	add("Last block", fromCheck("blocks", func(r checkResult) string {
		if r.fig.blockTime.IsZero() {
			return "?"
		}
		return ago(now.Sub(r.fig.blockTime))
	}))
	// The interval check is on the board only when it runs: a check left out shows nothing it did not measure.
	if _, ran := byName["interval"]; ran {
		add("Block interval", fromCheck("interval", func(r checkResult) string {
			if r.fig.interval == "" {
				return "not measured (planned stop)"
			}
			return r.fig.interval
		}))
	}
	add("Node memory", fromCheck("memory", func(r checkResult) string {
		if r.fig.memRead {
			return fmt.Sprintf("%s MiB (alert from %s)", thousands(r.fig.memMiB), thousands(int64(a.cfg.memMiB)))
		}
		for _, f := range r.Findings {
			if f.Key == "chain-down" {
				return "no running node (chain-down)"
			}
		}
		return "?"
	}))

	v := capFeed.Verified
	b.nodes = fromSource(capErr, func() string {
		return capFeed.LiveNodes.fig().String() + " live, " + capFeed.provenNodes().String() + " proven"
	})
	b.judges = fromSource(capErr, func() string { return capFeed.judgesActive().String() })
	// On the mainnet the registry counts the machines that send their hardware, and the judges among the miners present.
	b.mainnet = a.cfg.mainnet
	gpus, judges := "GPUs proven", " active, declared"
	if b.mainnet {
		gpus, judges = "GPUs reported", " present"
		add("Machines reporting", fromSource(capErr, func() string { return capFeed.LiveNodes.fig().String() }))
	} else {
		add("Nodes", b.nodes)
	}
	add(gpus, fromSource(capErr, func() string {
		gib := within(v.null, v.v.VRAMMB.fig())
		gib.n /= 1024
		return within(v.null, v.v.GPUs.fig()).String() + ", " + gib.String() + " GiB VRAM"
	}))
	add("Judges", fromSource(capErr, func() string { return b.judges + judges }))
	add("Active miners", b.miners)
	add("Kits proven", fromSource(capErr, func() string {
		if v.null || v.v.Kits.null {
			return "?"
		}
		return kitsText(kits)
	}))

	jobs, audits, held, slashes := proof.Jobs, proof.Audits, proof.Held, proof.Slashes
	settled := within(jobs.null, jobs.v.Settled.fig())
	opened := within(audits.null, audits.v.Opened.fig())
	concluded := within(audits.null, audits.v.Verified.fig())
	if !concluded.ok && !jobs.null {
		concluded = added(jobs.v.Quorum, jobs.v.Adjudicated)
	}
	inProgress := within(audits.null, audits.v.InProgress.fig())
	if !inProgress.ok && !jobs.null {
		inProgress = added(jobs.v.Pending, jobs.v.Deferred)
	}
	// The summary compares figures of now only: a kept snapshot would date its change to the wrong day.
	if proofErr == nil && !stale {
		b.settled, b.opened, b.concluded = settled, opened, concluded
	}
	mark := ""
	if stale {
		mark = " (stale)"
	}
	add("Jobs", fromSource(proofErr, func() string {
		return within(jobs.null, jobs.v.Total.fig()).String() + " total, " + settled.String() + " settled" + mark
	}))
	add("Audits", fromSource(proofErr, func() string {
		return opened.String() + " opened, " + concluded.String() + " by a jury, " +
			inProgress.String() + " in progress" + mark
	}))
	add("Held", fromSource(proofErr, func() string {
		return within(held.null, held.v.Count.fig()).String() + " jobs, " + dndr(within(held.null, held.v.Total.fig())) + " DNDR" + mark
	}))
	add("Slashes", fromSource(proofErr, func() string { return within(slashes.null, slashes.v.Events.fig()).String() + mark }))

	payoutLabel := "Payout cron"
	if a.cfg.mainnet {
		b.seasonDay = "not applicable"
		payoutLabel = "Presence payout"
	} else {
		b.seasonDay = fromSource(progErr, func() string {
			switch {
			case prog.Ended.null:
				return "?"
			case prog.Ended.v:
				return "ended"
			}
			return prog.Day.fig().String()
		})
		add("Season", fromSource(progErr, func() string {
			switch {
			case prog.Ended.null:
				return "?"
			case prog.Ended.v:
				return "ended"
			}
			end := "?"
			if t, err := time.Parse(time.RFC3339, prog.Rules.v.EndTime); err == nil && !prog.Rules.null {
				end = t.UTC().Format("2006-01-02 15:04") + " UTC"
			}
			return "day " + prog.Day.fig().String() + ", ends " + end
		}))
		add("Ungraded days", fromSource(progErr, func() string {
			if prog.Ungraded == nil {
				return "?"
			}
			return a.ungradedLine(days)
		}))
	}
	add(payoutLabel, fromCheck("payout", func(r checkResult) string {
		if len(r.Findings) == 0 {
			return "ok: " + r.Note
		}
		keys := make([]string, len(r.Findings))
		for i, f := range r.Findings {
			keys[i] = f.Key
		}
		sort.Strings(keys)
		return strings.Join(keys, ", ")
	}))
	return b
}

// unique drops the repeats of a list and keeps the order of first appearance.
func unique(list []string) []string {
	seen := map[string]bool{}
	out := list[:0:0]
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ungradedLine shows the ranked days with no grade and whether the owner accepted them.
func (a *app) ungradedLine(days []int) string {
	if len(days) == 0 {
		return "none"
	}
	var open []int
	for _, d := range days {
		if !a.cfg.accepted[d] {
			open = append(open, d)
		}
	}
	if len(open) == 0 {
		return joinDays(days) + " (accepted)"
	}
	return joinDays(days) + " (not accepted: " + joinDays(open) + ")"
}

func (b boardView) color() int {
	switch {
	case len(b.firing) > 0:
		return colorFiring
	case len(b.unreadable) > 0 || len(b.stale) > 0:
		return colorUnreadable
	}
	return colorQuiet
}

// sourceLines name what could not be read this pass, and what answered with old figures.
func (b boardView) sourceLines() []string {
	var lines []string
	if len(b.unreadable) > 0 {
		lines = append(lines, "Unreadable: "+strings.Join(b.unreadable, ", "))
	}
	if len(b.stale) > 0 {
		lines = append(lines, "Stale: "+strings.Join(b.stale, "; "))
	}
	return lines
}

// headline is the top of the board: what fires, what could not be read, and what is old.
func (b boardView) headline() []string {
	first := "No alert firing."
	if len(b.firing) > 0 {
		first = "Alerts firing: " + strings.Join(b.firing, ", ")
	}
	return append([]string{first}, b.sourceLines()...)
}

func liveEmbed(b boardView, now time.Time) embed {
	e := embed{
		Title:       boardTitle,
		Description: strings.Join(b.headline(), "\n"),
		Color:       b.color(),
		Fields:      append([]embedField(nil), b.fields...),
		Footer:      embedFooter{Text: boardFooter},
		Timestamp:   now.UTC().Format(time.RFC3339),
	}
	fitEmbed(&e)
	if b.workload != "" && len(e.Fields) < embedMaxFields &&
		embedSize(e)+len("Generator, 24 h")+utf8.RuneCountInString(b.workload) <= embedMaxTotal {
		e.Fields = append(e.Fields, embedField{Name: "Generator, 24 h", Value: b.workload})
	}
	return e
}

func summaryFooter(everyH int) string {
	if everyH == 24 {
		return "Posted once per UTC day by dendra-alert"
	}
	return fmt.Sprintf("Posted every %d h by dendra-alert", everyH)
}

// summaryPeriod numbers the periods of everyH hours since the unix epoch. The epoch is at 00:00 UTC
// and everyH divides 24, so every period starts on the same hours of each UTC day.
func summaryPeriod(unix int64, everyH int) int64 {
	n := int64(everyH) * 3600
	p := unix / n
	if unix%n < 0 {
		p--
	}
	return p
}

// summaryDue tells whether the pass at now posts a summary: none was ever posted, or the last one
// falls in another period. After several missed periods this is one summary, not one per period. A
// last summary from a later period also counts: a clock stepped back must not silence the summary
// until it catches up.
func summaryDue(bs *boardState, now time.Time, everyH int) bool {
	return bs.SummaryDate == "" || summaryPeriod(now.Unix(), everyH) != summaryPeriod(bs.SummaryAt, everyH)
}

// summaryEmbed is the summary: the change of the main figures since the last one, and the state
// now. A figure unknown now or in the snapshot gives "?" for its change.
func summaryEmbed(b boardView, bs *boardState, now time.Time, everyH int) embed {
	lines := []string{"First summary: no earlier figures to compare."}
	if bs.SummaryDate != "" {
		lines[0] = fmt.Sprintf("From %s to %s UTC", time.Unix(bs.SummaryAt, 0).UTC().Format("2006-01-02 15:04"),
			now.UTC().Format("2006-01-02 15:04"))
	}
	lines = append(lines, b.sourceLines()...)
	snap := boardSnapshot{}
	if bs.Snapshot != nil {
		snap = *bs.Snapshot
	}
	alerts := "none"
	if len(b.firing) > 0 {
		alerts = fmt.Sprintf("%d: %s", len(b.firing), strings.Join(b.firing, ", "))
	}
	field := func(name, value string) embedField { return embedField{Name: name, Value: value, Inline: true} }
	network := []embedField{field("Nodes", b.nodes), field("Judges active now", b.judges), field("Season day", b.seasonDay)}
	if b.mainnet {
		network = []embedField{field("Active miners", b.miners), field("Judges present", b.judges)}
	}
	e := embed{
		Title:       summaryTitle,
		Description: strings.Join(lines, "\n"),
		Color:       b.color(),
		Fields: append(append([]embedField{
			field("Blocks", delta(b.height, snap.Height)+" (height "+b.height.String()+")"),
			field("Jobs settled", delta(b.settled, snap.JobsSettled)+" ("+b.settled.String()+")"),
			field("Audits opened", delta(b.opened, snap.AuditsOpened)+" ("+b.opened.String()+")"),
			field("Concluded by a jury", delta(b.concluded, snap.AuditsConcluded)+" ("+b.concluded.String()+")"),
		}, network...), field("Alerts firing now", alerts)),
		Footer:    embedFooter{Text: summaryFooter(everyH)},
		Timestamp: now.UTC().Format(time.RFC3339),
	}
	fitEmbed(&e)
	return e
}

// cutText keeps at most limit characters (never fewer than three), the last three being "..." when it cuts.
func cutText(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	limit = max(limit, 3)
	return string([]rune(s)[:limit-3]) + "..."
}

func embedSize(e embed) int {
	n := utf8.RuneCountInString(e.Title) + utf8.RuneCountInString(e.Description) + utf8.RuneCountInString(e.Footer.Text)
	for _, f := range e.Fields {
		n += utf8.RuneCountInString(f.Name) + utf8.RuneCountInString(f.Value)
	}
	return n
}

// fitEmbed keeps an embed inside the limits the chat accepts, so that one long value never gets the
// whole message refused: each value is cut first, then the description, then the values from the last.
func fitEmbed(e *embed) {
	if len(e.Fields) > embedMaxFields {
		e.Fields = e.Fields[:embedMaxFields]
	}
	for i := range e.Fields {
		e.Fields[i].Value = cutText(e.Fields[i].Value, embedMaxValue)
	}
	e.Description = cutText(e.Description, embedMaxDescription)
	if over := embedSize(*e) - embedMaxTotal; over > 0 {
		e.Description = cutText(e.Description, utf8.RuneCountInString(e.Description)-over)
	}
	for i := len(e.Fields) - 1; i >= 0; i-- {
		over := embedSize(*e) - embedMaxTotal
		if over <= 0 {
			break
		}
		e.Fields[i].Value = cutText(e.Fields[i].Value, utf8.RuneCountInString(e.Fields[i].Value)-over)
	}
}

// ------------------------------------------------------------------------------------ posting it

func boardBody(e embed) ([]byte, error) {
	return json.Marshal(map[string]any{
		"content":          "",
		"embeds":           []embed{e},
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
}

// boardURL builds the address of one board request: the message path when id is set, and wait=true
// when the reply must carry the message. It is never printed.
func boardURL(hook, id string, wait bool) (string, error) {
	u, err := neturl.Parse(hook)
	if err != nil {
		return "", errors.New("the board webhook does not parse")
	}
	if id != "" {
		if !messageIDRE.MatchString(id) {
			return "", errors.New("the message id is not made of digits")
		}
		u = u.JoinPath("messages", id)
	}
	if wait {
		q := u.Query()
		q.Set("wait", "true")
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// boardCall sends one request to the board webhook and returns the status and the start of the
// reply. As in send, the error never carries the URL.
func (a *app) boardCall(ctx context.Context, method, target string, body []byte) (int, []byte, error) {
	c, cancel := context.WithTimeout(ctx, time.Duration(a.cfg.readS)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("cannot build the request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("delivery failed: %v", plainErr(err))
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxBoardReply))
	if err != nil {
		return 0, nil, fmt.Errorf("delivery failed: %v", plainErr(err))
	}
	return resp.StatusCode, reply, nil
}

// postLive posts a new live message and returns its id, which the reply must carry as digits.
func (a *app) postLive(ctx context.Context, hook string, body []byte) (string, error) {
	target, err := boardURL(hook, "", true)
	if err != nil {
		return "", err
	}
	code, reply, err := a.boardCall(ctx, http.MethodPost, target, body)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("delivery failed: HTTP %d", code)
	}
	var doc struct {
		ID *string `json:"id"`
	}
	if err := json.Unmarshal(reply, &doc); err != nil || doc.ID == nil || !messageIDRE.MatchString(*doc.ID) {
		return "", errors.New("the reply carries no message id made of digits")
	}
	return *doc.ID, nil
}

// updateLive rewrites the live message on record, or posts one when there is none or when the owner
// deleted it (HTTP 404). Any other failure keeps the id, so that the next pass tries the same message.
func (a *app) updateLive(ctx context.Context, hook string, bs *boardState, e embed) error {
	body, err := boardBody(e)
	if err != nil {
		return err
	}
	id := bs.MessageID
	if id != "" && !messageIDRE.MatchString(id) {
		a.logf("board: the message id on record is not made of digits: a new message is posted")
		id = ""
	}
	if id != "" {
		target, err := boardURL(hook, id, false)
		if err != nil {
			return err
		}
		code, _, err := a.boardCall(ctx, http.MethodPatch, target, body)
		if err != nil {
			return err
		}
		switch code {
		case http.StatusOK, http.StatusNoContent:
			a.logf("board: message %s rewritten", id)
			return nil
		case http.StatusNotFound:
			a.logf("board: message %s is gone (HTTP 404): a new one is posted", id)
		default:
			return fmt.Errorf("delivery failed: HTTP %d", code)
		}
	}
	newID, err := a.postLive(ctx, hook, body)
	if err != nil {
		return err
	}
	bs.MessageID = newID
	a.logf("board: message %s posted", newID)
	return nil
}

// postSummary posts the summary as a new message, which is never edited afterwards.
func (a *app) postSummary(ctx context.Context, hook string, e embed) error {
	body, err := boardBody(e)
	if err != nil {
		return err
	}
	code, _, err := a.boardCall(ctx, http.MethodPost, hook, body)
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusOK {
		return fmt.Errorf("delivery failed: HTTP %d", code)
	}
	return nil
}

// boardBudget bounds the whole board of one pass. It runs under the lock of the pass, so a board
// without a bound could hold back the next pass and its alerts.
func boardBudget(readS int) time.Duration {
	return min(90*time.Second, 4*time.Duration(readS)*time.Second)
}

// runBoard keeps the board up to date once the alerts of the pass are reconciled. It reports whether
// a part of it failed; what failed is tried again at the next pass.
func (a *app) runBoard(ctx context.Context, st *alertState, results []namedResult) bool {
	hook, err := readWebhook(a.cfg.dir, boardWebhookFile, a.allowLoopback)
	if errors.Is(err, errNoWebhookFile) {
		a.logf("board: off (no board-webhook file)")
		// A board that is off keeps no record, so that state.json reads again with a binary older
		// than the board.
		if st.Board != nil {
			a.logf("board: its record is dropped (message %s); a new message is posted once it is on again",
				firstNonEmpty(clean(st.Board.MessageID, 30), "none"))
			st.Board = nil
		}
		return false
	}
	if err != nil {
		a.logf("board: %v", err)
		return true
	}
	if st.Board == nil {
		st.Board = &boardState{}
	}
	ctx, cancel := context.WithTimeout(ctx, boardBudget(a.cfg.readS))
	defer cancel()
	b := a.composeBoard(ctx, firingKeys(st, results, st.Unknown, a.cfg.unknownN), results)
	for _, e := range b.errs {
		a.logf("board: %s: cannot read: %v", e.name, e.err)
	}
	for _, s := range b.stale {
		a.logf("board: stale: %s", s)
	}
	now := a.now()
	failed := false
	if err := a.updateLive(ctx, hook, st.Board, liveEmbed(b, now)); err != nil {
		a.logf("board: the live message was not updated: %v", err)
		failed = true
	}
	if summaryDue(st.Board, now, a.cfg.everyH) {
		if st.Board.SummaryDate != "" && st.Board.SummaryAt > now.Unix() {
			a.logf("board: the last summary on record (%s UTC) is later than the clock: one is posted now",
				time.Unix(st.Board.SummaryAt, 0).UTC().Format("2006-01-02 15:04"))
		}
		if err := a.postSummary(ctx, hook, summaryEmbed(b, st.Board, now, a.cfg.everyH)); err != nil {
			a.logf("board: the summary was not posted: %v", err)
			failed = true
		} else {
			// SummaryDate stays the UTC date of the post: the status line and the binaries that
			// posted once per UTC day read it.
			st.Board.SummaryDate, st.Board.SummaryAt = now.UTC().Format("2006-01-02"), now.Unix()
			st.Board.Snapshot = &boardSnapshot{Height: b.height.ptr(), JobsSettled: b.settled.ptr(),
				AuditsOpened: b.opened.ptr(), AuditsConcluded: b.concluded.ptr()}
			start := time.Unix(summaryPeriod(now.Unix(), a.cfg.everyH)*int64(a.cfg.everyH)*3600, 0).UTC()
			a.logf("board: summary posted (period of %s UTC)", start.Format("2006-01-02 15:04"))
		}
	}
	return failed
}

// boardStatusLines are the lines of the status command about the board on record.
func boardStatusLines(bs *boardState) []string {
	msg, summary := "board message: none yet", "summary: never"
	if bs != nil {
		switch {
		case bs.MessageID == "":
		case messageIDRE.MatchString(bs.MessageID):
			msg = "board message: " + bs.MessageID
		default:
			msg = "board message: the id on record is not made of digits; the next pass posts a new message"
		}
		if bs.SummaryDate != "" {
			summary = "summary: last posted " + time.Unix(bs.SummaryAt, 0).UTC().Format("2006-01-02 15:04") + " UTC"
		}
	}
	return []string{msg, summary}
}

// printBoard writes the board as it would be sent now, one line per field.
func (a *app) printBoard(b boardView) {
	for _, line := range b.headline() {
		fmt.Fprintf(a.out, "%-8s %s\n", "board", line)
	}
	for _, f := range b.fields {
		fmt.Fprintf(a.out, "%-8s %s: %s\n", "board", f.Name, f.Value)
	}
	if b.workload != "" {
		fmt.Fprintf(a.out, "%-8s Generator, 24 h: %s\n", "board", b.workload)
	}
	for _, e := range b.errs {
		fmt.Fprintf(a.out, "%-8s %s unreadable  %v\n", "board", e.name, e.err)
	}
}
