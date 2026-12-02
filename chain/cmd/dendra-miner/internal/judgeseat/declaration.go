package judgeseat

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The readings of a miner's judge declaration (miner.py::JUDGE_DECLARED, JUDGE_NOT_DECLARED,
// JUDGE_READ_UNKNOWN, JUDGE_READ_UNSUPPORTED) and the verb that reads it (JUDGE_READ_VERB).
const (
	Declared        = "declared"
	NotDeclared     = "not_declared"
	ReadUnknown     = "unknown"
	ReadUnsupported = "unsupported"
	ReadVerb        = "miner-judge"
	// TurnEvery is miner.py::JUDGE_TURN_S: at most one reading of the declaration per period, and at
	// most one transaction per reading.
	TurnEvery = 600 * time.Second
)

// readKeys is miner.py::JUDGE_READ_KEYS: the only fields a declaration's reading may carry.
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

// withNode puts the node flags before the "--" that ends the flags, as miner.py::_node and
// modea/dendrad_argv.py::dendrad_argv place them.
func withNode(node []string, flags []string, pos ...string) []string {
	out := append(append(append([]string{}, flags...), node...), "--")
	return append(out, pos...)
}

// ReadDeclaration is miner.py::read_judge_declaration: (state, fields, why). A dendrad whose help has
// no `query jobs miner-judge` reads unsupported; an answer with a field outside readKeys is unknown, never
// "not declared", which would send a second `true`. proto3 omits a false and the zeros: {} is not declared.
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
		known := false
		for _, r := range readKeys {
			known = known || k == r
		}
		if !known {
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
			return ReadUnknown, nil, fmt.Sprintf("`declared` is not a boolean (%s)", pyRepr(raw))
		}
		f.Declared = b
	}
	for _, k := range readKeys[1:] {
		var n uint64
		if raw, present := d[k]; present {
			var ok bool
			if n, ok = uintOf(raw); !ok {
				return ReadUnknown, nil, fmt.Sprintf("`%s` is not an integer (%s)", k, pyRepr(raw))
			}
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

// Action is miner.py::judge_action: "true" when a seat is wanted (role on, not draining) and the chain
// holds no declaration, "false" when no seat is wanted and the chain holds one, "" otherwise. Nothing on a
// chain not known to run epoch 15, for a miner the chain does not record with this key as operator, or against
// a reading that is unknown or unsupported.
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

// The chain's compiled values that a parameter at 0 selects (miner.py::JUDGE_MISSED_DRAWS_MAX_COMPILED,
// JUROR_FRESHNESS_BLOCKS_COMPILED; keeper/judge.go::judgeMissedDrawsMax, keeper/miner_vitality.go::jurorFreshnessBlocks).
// The freshness is three days at the 5 s target interval of x/chaintime.
const (
	MissedDrawsMaxCompiled       = 3
	JurorFreshnessBlocksCompiled = 51840
)

var paramKeys = []string{"judge_missed_draws_max", "judge_verdict_window_blocks", "juror_freshness_blocks"}

// Limits are the chain's limits for a declared judge, as it applies them.
type Limits struct{ MissedDrawsMax, WindowBlocks uint64 }

// ReadLimits is miner.py::read_judge_limits: the cap is keeper/judge.go::effectiveJudgeMissedDrawsMax,
// the window effectiveJudgeVerdictWindow, whose zero falls back on the juror freshness and then on the
// compiled value. A field absent from a document that was read is the proto3 zero.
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
		if raw, present := p[k]; present {
			n, ok := uintOf(raw)
			if !ok {
				return nil, fmt.Sprintf("`%s` is not an integer (%s)", k, pyRepr(raw))
			}
			v[k] = n
		}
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

// Exclusion words (miner.py::EXCLUDED_MISSED, EXCLUDED_WINDOW, EXCLUSION_NONE, EXCLUSION_UNKNOWN).
const (
	ExcludedMissed   = "missed_draws"
	ExcludedWindow   = "window"
	ExclusionNone    = "none"
	ExclusionUnknown = "unknown"
)

// within is keeper/judge.go::withinWindow as miner.py::judge_exclusion applies it: a date at or after
// the height gives an age below zero, within any window.
func within(height int64, date, window uint64) bool {
	if date >= uint64(height) {
		return true
	}
	return uint64(height)-date <= window
}

// Exclusion is miner.py::judge_exclusion: is this declared judge a jury candidate at height? The
// chain's keeper/judge.go::eligibleAsJudgeAt on the values the chain answered, in its order; unknown when a
// value was not read.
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

// Ready is the three answers of miner.py::judge_answer_ready: True, False, or None when a reading was
// not made.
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

// ReturnAction is miner.py::judge_return_action: "true" for a declared judge the chain no longer draws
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

// ChainHeight is miner.py::_chain_height: the latest height the node reports, or nil when it was not
// read (never 0 for "not read").
func ChainHeight(run Runner, node []string) *int64 {
	a := run(append([]string{"status"}, node...)...)
	if !a.OK() {
		return nil
	}
	d := jsonObject(a.Out)
	if d == nil {
		return nil
	}
	si := d["sync_info"]
	if falsy(si) {
		si = d["SyncInfo"]
	}
	raw, present := wire.Obj(si)["latest_block_height"]
	if !present {
		return nil
	}
	h, ok := pyInt(raw)
	if !ok {
		return nil
	}
	return &h
}
