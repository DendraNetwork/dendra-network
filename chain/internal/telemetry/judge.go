package telemetry

import (
	"maps"
	"time"
)

// JudgeStages is the report of a judge's outcomes, counted by stage. It holds numbers under the names listed here
// and nothing about a job, a question or an answer.
const JudgeStages Kind = "judge_stages"

const maxJudgeCount = 1 << 52

// JudgeOtherStage counts a stage this list does not name.
const JudgeOtherStage = "other"

// Both sides use this list, so a collector must know a stage before a kit sends it.
var judgeStageNames = func() map[string]bool {
	names := map[string]bool{}
	for _, name := range []string{
		// The judgement of the answer (cmd/dendra-miner/judge.go::judgeDecide, judgeDivergence).
		"coherence", "coherence-held", "coherence-partial", "coherence-unreadable", "relevance", "relevance-unreadable",
		"legacy", "legacy-unreadable", "gen-fail", "sc-valid", "sc-split", "sc-unstable", "sc-unreadable", "sc-diverge",
		"sc-diverge-unmatched", "multiok", "multiok-unmatched", "multiok-unreadable", "slash", "divergence-held",
		"invalid-unattributed",
		// The judgement of an answer that comes from a search (cmd/dendra-miner/judge_search.go::settled).
		"search-unmatched",
		// The evidence it needs (cmd/dendra-miner/judge.go::revealed, judgeAnchor).
		"no-reveal", "relay-unreadable", "reveal-shape", "answer-blank", "answer-mismatch", "answer-unbound",
		"answer-hash-unread", "prompt-mismatch", "prompt-unreadable", "prompt-unverified", "anchor-mismatch",
		"anchor-shape", "anchor-unreadable", "request-unreadable", "instruction-in-data", "over-cap", "seat-placed",
		// The engine and its memory (cmd/dendra-miner/judge_engine.go, judge_memory.go).
		"judge-error", "judge-not-served", "out-of-time", "commit-over", "context-full", "context-unreadable", "judge-engine-unread", "memory-guard", "memory-settings",
		// The votes that were turned down (cmd/dendra-miner/judge_sealed.go, judge_worker.go, judge_redo.go).
		"verdict", "redo", "seal", "seal-conflict", "seal-withheld", "reveal", "reveal-expired",
		JudgeOtherStage,
	} {
		names[name] = true
	}
	return names
}()

// JudgeStage returns a listed stage name as it is, and JudgeOtherStage for any other text.
func JudgeStage(name string) string {
	if judgeStageNames[name] {
		return name
	}
	return JudgeOtherStage
}

// JudgeOutcomes adds up a judge's outcomes since the time it names. Valid, Invalid and Abstained count each audit once,
// when its job is resolved, at the stage that settled it. Refused counts once a vote that was turned down at a stage: the chain
// refused it, even if a later attempt went through, or the judge could not or would not open its own seal.
type JudgeOutcomes struct {
	Since int64 `json:"since"`
	// Period is a random name for these counts. It stays with them when the judge gets a new telemetry identity, so
	// that a collector does not add the same counts twice.
	Period    string           `json:"period"`
	Valid     map[string]int64 `json:"valid,omitempty"`
	Invalid   map[string]int64 `json:"invalid,omitempty"`
	Abstained map[string]int64 `json:"abstained,omitempty"`
	Refused   map[string]int64 `json:"refused,omitempty"`
}

// NewJudgeOutcomes starts a period of counts.
func NewJudgeOutcomes(now time.Time) JudgeOutcomes {
	return JudgeOutcomes{Since: now.Unix(), Period: randomID()}
}

func (o *JudgeOutcomes) groups() [4]*map[string]int64 {
	return [4]*map[string]int64{&o.Valid, &o.Invalid, &o.Abstained, &o.Refused}
}

// CountStage adds one outcome to a group of JudgeOutcomes.
func CountStage(group *map[string]int64, stage string) { addStage(group, stage, 1) }

func addStage(group *map[string]int64, stage string, n int64) {
	if *group == nil {
		*group = map[string]int64{}
	}
	stage = JudgeStage(stage)
	(*group)[stage] = min(maxJudgeCount, (*group)[stage]+n)
}

func (o JudgeOutcomes) Clone() JudgeOutcomes {
	for _, group := range o.groups() {
		*group = maps.Clone(*group)
	}
	return o
}

// Restore reads counts back from a file: a stage this version does not name counts as JudgeOtherStage, and a count
// out of range is dropped. false: the counts do not say since when they run, or under which period.
func (o JudgeOutcomes) Restore(now time.Time) (JudgeOutcomes, bool) {
	if o.Since <= 0 || o.Since > now.Add(ClockSkew).Unix() || !hexID.MatchString(o.Period) {
		return JudgeOutcomes{}, false
	}
	for _, group := range o.groups() {
		var kept map[string]int64
		for stage, n := range *group {
			if n > 0 && n <= maxJudgeCount {
				addStage(&kept, stage, n)
			}
		}
		*group = kept
	}
	return o, true
}

func (o JudgeOutcomes) valid(measured int64) bool {
	if o.Since <= 0 || o.Since > measured+int64(ClockSkew/time.Second) || !hexID.MatchString(o.Period) {
		return false
	}
	for _, group := range o.groups() {
		for stage, n := range *group {
			if !judgeStageNames[stage] || n <= 0 || n > maxJudgeCount {
				return false
			}
		}
	}
	return true
}
