package judgeseat

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Distinguish an unreadable declaration from an unsupported query and a seat explicitly turned off.
const (
	Declared        = "declared"
	NotDeclared     = "not_declared"
	ReadUnknown     = "unknown"
	ReadUnsupported = "unsupported"
	ReadVerb        = "miner-judge"
	// TurnEvery allows at most one declaration query per period, and at
	// most one transaction per reading.
	TurnEvery = 600 * time.Second
)

// readKeys lists the only fields allowed in a declaration.
var readKeys = []string{"declared", "declared_height", "last_verdict_height", "missed_draws"}

// Fields is the chain's answer about one miner's declaration, every field read.
type Fields struct {
	Declared                                       bool
	DeclaredHeight, LastVerdictHeight, MissedDraws uint64
}

// doc is the `read` object of the state note: {} when nothing was read.
func (f *Fields) doc() map[string]any {
	if f == nil {
		return map[string]any{}
	}
	return map[string]any{"declared": f.Declared, "declared_height": f.DeclaredHeight,
		"last_verdict_height": f.LastVerdictHeight, "missed_draws": f.MissedDraws}
}

// withNode inserts node flags before the flag terminator.
func withNode(node []string, flags []string, pos ...string) []string {
	out := append(append(append([]string{}, flags...), node...), "--")
	return append(out, pos...)
}

// ReadDeclaration separates a missing declaration from a failed query.
func ReadDeclaration(run Runner, cli *presence.KitCLI, node []string, mid string) (string, *Fields, string) {
	switch cli.Has([]string{"query", "jobs"}, ReadVerb, "") {
	case 0:
		return ReadUnsupported, nil, fmt.Sprintf("this dendrad has no `query jobs %s`", ReadVerb)
	case -1:
		return ReadUnknown, nil, fmt.Sprintf("the help of `dendrad query jobs %s` could not be read", ReadVerb)
	}
	a := run(withNode(node, []string{"query", "jobs", ReadVerb, "--output", "json"}, mid)...)
	if !a.OK() {
		return ReadUnknown, nil, failed("dendrad query jobs "+ReadVerb, a)
	}
	d := jsonObject(a.Out)
	if d == nil {
		return ReadUnknown, nil, fmt.Sprintf("the answer of `dendrad query jobs %s` is not a JSON object", ReadVerb)
	}
	var extra []string
	for k := range d {
		if !slices.Contains(readKeys, k) {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return ReadUnknown, nil, fmt.Sprintf("the answer carries fields this daemon does not read (%s)", strings.Join(extra, ", "))
	}
	f := &Fields{}
	if raw, present := d["declared"]; present {
		b, isBool := raw.(bool)
		if !isBool {
			return ReadUnknown, nil, "`declared` is not a boolean"
		}
		f.Declared = b
	}
	for _, k := range readKeys[1:] {
		n, ok := wire.ZeroUint(d, k)
		if !ok {
			return ReadUnknown, nil, fmt.Sprintf("`%s` is not an integer", k)
		}
		switch k {
		case "declared_height":
			f.DeclaredHeight = n
		case "last_verdict_height":
			f.LastVerdictHeight = n
		case "missed_draws":
			f.MissedDraws = n
		}
	}
	if f.Declared {
		return Declared, f, ""
	}
	return NotDeclared, f, ""
}

// Action compares the desired seat with the declaration already on chain.
func Action(acting string, roleOn, draining, registered bool, state string) string {
	if acting != presence.EpochApplied || !registered || (state != Declared && state != NotDeclared) {
		return ""
	}
	want := roleOn && !draining
	if want && state == NotDeclared {
		return "true"
	}
	if !want && state == Declared {
		return "false"
	}
	return ""
}

// A zero parameter selects judgeMissedDrawsMax or jurorFreshnessBlocks in the jobs keeper.
// The freshness is three days at the 5 s target interval of x/chaintime.
const (
	MissedDrawsMaxCompiled       = 3
	JurorFreshnessBlocksCompiled = 51840
)

var paramKeys = []string{"judge_missed_draws_max", "judge_verdict_window_blocks", "juror_freshness_blocks"}

// Limits are the chain's limits for a declared judge, as it applies them.
type Limits struct{ MissedDrawsMax, WindowBlocks uint64 }

// ReadLimits applies the chain's effective limits on missed draws.
func ReadLimits(run Runner, node []string) (*Limits, string) {
	a := run(withNode(node, []string{"query", "jobs", "params", "--output", "json"})...)
	if !a.OK() {
		return nil, failed("dendrad query jobs params", a)
	}
	p := wire.Obj(jsonObject(a.Out)["params"])
	if p == nil {
		return nil, "the answer of `dendrad query jobs params` is not its response"
	}
	v := map[string]uint64{}
	for _, k := range paramKeys {
		n, ok := wire.ZeroUint(p, k)
		if !ok {
			return nil, fmt.Sprintf("`%s` is not an integer", k)
		}
		v[k] = n
	}
	l := &Limits{MissedDrawsMax: v["judge_missed_draws_max"], WindowBlocks: v["judge_verdict_window_blocks"]}
	if l.MissedDrawsMax == 0 {
		l.MissedDrawsMax = MissedDrawsMaxCompiled
	}
	if l.WindowBlocks == 0 {
		l.WindowBlocks = v["juror_freshness_blocks"]
	}
	if l.WindowBlocks == 0 {
		l.WindowBlocks = JurorFreshnessBlocksCompiled
	}
	return l, ""
}

// Exclusion words.
const (
	ExcludedMissed   = "missed_draws"
	ExcludedWindow   = "window"
	ExclusionNone    = "none"
	ExclusionUnknown = "unknown"
)

// within applies the keeper's freshness window. A date at or after
// the height gives an age below zero, within any window.
func within(height int64, date, window uint64) bool {
	if date >= uint64(height) {
		return true
	}
	return uint64(height)-date <= window
}

// Exclusion checks eligibility in the order used by eligibleAsJudgeAt. Missing evidence leaves
// the result unknown.
func Exclusion(f *Fields, l *Limits, height *int64) (string, string) {
	if f == nil {
		return ExclusionUnknown, "a field of the declaration's reading is not known"
	}
	if l == nil || l.MissedDrawsMax == 0 || l.WindowBlocks == 0 {
		return ExclusionUnknown, "the chain's limits for a judge were not read"
	}
	if height == nil || *height <= 0 {
		return ExclusionUnknown, "the node's height was not read"
	}
	if f.MissedDraws >= l.MissedDrawsMax {
		return ExcludedMissed, fmt.Sprintf("seated on %d concluded audit(s) without an answer, at or above judge_missed_draws_max %d", f.MissedDraws, l.MissedDrawsMax)
	}
	if within(*height, f.LastVerdictHeight, l.WindowBlocks) || within(*height, f.DeclaredHeight, l.WindowBlocks) {
		return ExclusionNone, ""
	}
	return ExcludedWindow, fmt.Sprintf("neither its last verdict (height %d) nor its declaration (height %d) is within %d blocks of height %d", f.LastVerdictHeight, f.DeclaredHeight, l.WindowBlocks, *height)
}

// Ready distinguishes an unavailable judge from a judge whose readiness could not be measured.
type Ready int8

const (
	ReadyUnknown Ready = iota
	ReadyNo
	ReadyYes
)

func (r Ready) word() string {
	switch r {
	case ReadyYes:
		return "ready"
	case ReadyNo:
		return "not_ready"
	}
	return "unknown"
}

// ReturnAction returns "true" for a declared judge the chain no longer draws
// whose role is on, that is not draining and whose judge can answer now, unless held; "" otherwise.
func ReturnAction(acting string, roleOn, draining, registered bool, state, exclusion string, ready Ready, held bool) string {
	if acting != presence.EpochApplied || !registered || state != Declared {
		return ""
	}
	if !roleOn || draining || held {
		return ""
	}
	if exclusion != ExcludedMissed && exclusion != ExcludedWindow {
		return ""
	}
	if ready == ReadyYes {
		return "true"
	}
	return ""
}

// ChainHeight returns the latest height the node reports, or nil when it was not
// read (never 0 for "not read").
func ChainHeight(run Runner, node []string) *int64 {
	a := run(append([]string{"status"}, node...)...)
	if !a.OK() {
		return nil
	}
	return wire.StatusHeight(jsonObject(a.Out))
}
