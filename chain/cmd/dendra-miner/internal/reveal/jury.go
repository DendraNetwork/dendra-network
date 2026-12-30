// Package reveal delivers evidence from the primary miner to its jurors.
package reveal

import (
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// jobIDPattern is a flat identifier: it ends up in argv and in a relay key.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func SafeJobID(s string) bool { return jobIDPattern.MatchString(s) }

// The three states of a jury read, never two.
const (
	JuryRead    = "read"
	JuryAbsent  = "absent"
	JuryUnknown = "unknown"
)

var (
	notFound      = regexp.MustCompile(`rpc error: code = NotFound desc`)
	cliLacksQuery = regexp.MustCompile(`(?m)^(?:Error: )?unknown (?:flag|shorthand flag|command)\b`)
	juryFields    = map[string]bool{"members": true, "anchored_height": true, "anchoredHeight": true}
)

// Jury is one read of an anchored jury.
type Jury struct {
	State   string
	Members []string
	Detail  string
}

func clip(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ReadJury reads the assigned jury for the original dispute or its re-adjudication.
func ReadJury(c *chaincli.Chain, job string, redo bool) Jury {
	var seated uint64
	return readJury(c, job, redo, &seated)
}

// The seating height determines the reveal window.
func readJury(c *chaincli.Chain, job string, redo bool, seated *uint64) Jury {
	args := []string{"query", "jobs", "audit-committee", "--output", "json"}
	if redo {
		args = append(args, "--redo")
	}
	args = append(append(args, c.NodeFlags()...), "--", job)
	out, stderr, err := chaincli.Command("", args...)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return Jury{JuryUnknown, nil, clip("the query did not run: "+err.Error(), 200)}
		}
		if notFound.MatchString(stderr) {
			return Jury{JuryAbsent, nil, "NotFound: no jury anchored under this key"}
		}
		src := stderr
		if src == "" {
			src = out
		}
		last := "(no output)"
		for _, ln := range strings.Split(src, "\n") {
			if strings.TrimSpace(ln) != "" {
				last = strings.TrimSpace(ln)
			}
		}
		last = clip(last, 200)
		if cliLacksQuery.MatchString(stderr) {
			return Jury{JuryUnknown, nil, fmt.Sprintf("rc=%d: %s -- this dendrad does not know `query jobs audit-committee`: "+
				"the kit is incomplete, so no reveal can be sealed: update it with "+hostcmd.Update(""), exit.ExitCode(), last)}
		}
		return Jury{JuryUnknown, nil, fmt.Sprintf("rc=%d: %s", exit.ExitCode(), last)}
	}
	d, err := wire.Parse([]byte(out))
	if err != nil {
		if strings.Contains(err.Error(), "not an object") {
			return Jury{JuryUnknown, nil, "rc=0 but the JSON is not an object"}
		}
		return Jury{JuryUnknown, nil, "rc=0 but stdout is not JSON"}
	}
	raw, present := d["members"]
	if !present {
		var foreign []string
		for k := range d {
			if !juryFields[k] {
				foreign = append(foreign, k)
			}
		}
		if len(foreign) > 0 {
			sort.Strings(foreign)
			return Jury{JuryUnknown, nil, fmt.Sprintf("no `members` and unexpected field(s) %v: not the jury message", foreign[:min(3, len(foreign))])}
		}
		raw = []any{} // proto3: an omitted repeated field is the empty list
	}
	list, ok := raw.([]any)
	if !ok {
		return Jury{JuryUnknown, nil, "`members` is not a list"}
	}
	var members []string
	seen := map[string]bool{}
	for _, m := range list {
		s, ok := m.(string)
		if !ok || !SafeJobID(s) {
			return Jury{JuryUnknown, nil, clip(fmt.Sprintf("malformed member %v", m), 60)}
		}
		if !seen[s] {
			seen[s] = true
			members = append(members, s)
		}
	}
	// A committee may predate the seating height field.
	key := "anchored_height"
	if _, set := d["anchoredHeight"]; set {
		if _, both := d[key]; both {
			return Jury{JuryUnknown, nil, "ambiguous jury height"}
		}
		key = "anchoredHeight"
	}
	h, ok := wire.ZeroUint(d, key)
	if !ok || h > math.MaxInt64 {
		return Jury{JuryUnknown, nil, "invalid jury height"}
	}
	*seated = h
	return Jury{JuryRead, members, ""}
}

// The decisions of a reveal plan; only Seal deposits anything.
const (
	Seal                 = "seal"
	NoRevealEmptyJury    = "no-reveal-empty-jury"
	NoRevealHumanDispute = "no-reveal-human-dispute"
	WaitNoJury           = "wait-no-jury"
	WaitUnreadable       = "wait-unreadable"
)

// Plan is to whom one disputed job is sealed, or why nothing is sealed now.
type Plan struct {
	Action  string
	Members []string
	Reason  string
}

// Decide treats a nil redo as an unread jury.
func Decide(audit Jury, redo *Jury, me string) Plan {
	switch audit.State {
	case JuryRead:
		var members []string
		for _, m := range audit.Members {
			if m != me {
				members = append(members, m)
			}
		}
		if len(members) > 0 {
			return Plan{Seal, members, fmt.Sprintf("%d anchored juror(s)", len(members))}
		}
		return Plan{NoRevealEmptyJury, nil, "the anchored audit jury has no member to seal to"}
	case JuryAbsent:
		if redo != nil && redo.State == JuryRead {
			return Plan{NoRevealHumanDispute, nil, "human dispute: re-adjudication jury anchored, no audit jury; nothing " +
				"is sealed to a re-adjudication jury"}
		}
		if redo != nil && redo.State == JuryAbsent {
			return Plan{WaitNoJury, nil, "no audit jury and no re-adjudication jury anchored"}
		}
		why := "not read"
		if redo != nil {
			why = redo.Detail
		}
		return Plan{WaitUnreadable, nil, "no audit jury; re-adjudication anchor unreadable (" + why + ")"}
	case JuryUnknown:
		return Plan{WaitUnreadable, nil, "audit jury unreadable (" + audit.Detail + ")"}
	}
	return Plan{WaitUnreadable, nil, fmt.Sprintf("unknown jury state %q", clip(audit.State, 40))}
}

// planFor reads the jury and its seating height, checking the second jury only if the audit jury is absent.
func planFor(c *chaincli.Chain, job, me string) (Plan, uint64) {
	var seated uint64
	audit := readJury(c, job, false, &seated)
	var redo *Jury
	if audit.State == JuryAbsent {
		r := ReadJury(c, job, true)
		redo = &r
	}
	return Decide(audit, redo, me), seated
}

// RecheckCap bounds the back-off before a jury is read again.
const RecheckCap = 60.0

// RecheckDelay returns the capped retry interval in seconds.
func RecheckDelay(attempt int, poll float64) float64 {
	base := max(poll, 0.5)
	return min(RecheckCap, base*float64(uint64(1)<<max(0, min(attempt, 16))))
}

// queryAll retries failed pages. Invalid pagination or an unreadable page must never look like an
// empty list. A shared walk lets the judge and reveal worker use the same result.
func queryAll(c *chaincli.Chain, sub, field string, shared *jobwalk.Shared) ([]any, error) {
	walk := func() ([]wire.Object, error) {
		run := func(args ...string) (string, string, error) { return chaincli.Command("", args...) }
		return jobwalk.Walk(run, sub, c.NodeFlags()...)
	}
	if sub != "list-job" {
		shared = nil
	}
	pages, err := shared.Pages(strings.Join(c.NodeFlags(), " "), walk)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, d := range pages {
		rows, present := d[field]
		if !present {
			rows = d[strings.ToUpper(field[:1])+field[1:]]
		}
		list, ok := rows.([]any)
		if rows != nil && !ok {
			return nil, fmt.Errorf("%s returned an invalid %s list", sub, field)
		}
		out = append(out, list...)
	}
	return out, nil
}

// snake adds the snake_case aliases of camelCase keys.
func snake(d wire.Object) wire.Object {
	out := wire.Object{}
	for k, v := range d {
		out[k] = v
	}
	for k, v := range d {
		var b strings.Builder
		for _, r := range k {
			if r >= 'A' && r <= 'Z' {
				b.WriteByte('_')
				b.WriteRune(r + ('a' - 'A'))
			} else {
				b.WriteRune(r)
			}
		}
		s := strings.TrimLeft(b.String(), "_")
		if _, has := out[s]; s != "" && !has {
			out[s] = v
		}
	}
	return out
}

// Job is one row of list-job.
type Job struct{ ID, State, Primary string }

// ListJobs is every job, read through shared (nil: a walk of its own), or why the listing is unread.
func ListJobs(c *chaincli.Chain, shared *jobwalk.Shared) ([]Job, error) {
	rows, err := queryAll(c, "list-job", "job", shared)
	if err != nil {
		return nil, err
	}
	out := []Job{}
	for _, r := range rows {
		j := snake(wire.Obj(r))
		out = append(out, Job{wire.Text(j["job_id"]), wire.Text(j["state"]), wire.Text(j["miner_id"])})
	}
	return out, nil
}

// Miner is one registry record: its id and the reveal key it anchored.
type Miner struct{ ID, EncPubkey string }

// ListMiners returns the registry, or nil when it is unreadable.
func ListMiners(c *chaincli.Chain) []Miner {
	rows, err := queryAll(c, "list-miner", "miner", nil)
	if err != nil {
		return nil
	}
	out := []Miner{}
	for _, r := range rows {
		m := snake(wire.Obj(r))
		if id := wire.Text(m["miner_id"]); id != "" {
			out = append(out, Miner{id, wire.Text(m["enc_pubkey"])})
		}
	}
	return out
}

func Disputed(state string) bool {
	var disputed, resolved bool
	for _, m := range strings.Split(state, "+") {
		disputed = disputed || m == "disputed"
		resolved = resolved || m == "resolved"
	}
	return disputed && !resolved
}

// PayeeMiners is how many registered miners the chain pays to the account that it pays the miner id to: the payout address, or
// the operator when that is empty (x/jobs/keeper/payee.go::PayeeOf). It is 0 when that cannot be told.
func PayeeMiners(c *chaincli.Chain, id string) int {
	rows, err := queryAll(c, "list-miner", "miner", nil)
	if err != nil {
		return 0
	}
	paid, mine := map[string]int{}, ""
	for _, r := range rows {
		m := snake(wire.Obj(r))
		raw, present := m["payout_address"]
		account, ok := raw.(string)
		if present && !ok {
			return 0
		}
		if account == "" {
			account = wire.Text(m["operator"])
		}
		if account == "" || strings.TrimSpace(account) != account {
			return 0
		}
		paid[account]++
		if wire.Text(m["miner_id"]) == id {
			mine = account
		}
	}
	return paid[mine]
}
