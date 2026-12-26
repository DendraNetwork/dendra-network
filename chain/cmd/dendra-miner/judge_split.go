package main

import "slices"

type judgeSplitInput struct {
	prompt, answer, model string
	cap                   int
}

type judgeSplit struct {
	input    judgeSplitInput
	refs     []string
	notes    map[string]any
	readings []judgeTruth
	failures int
	stage    string
}

const judgeSplitUnmatched = "sc-diverge-unmatched"

// Keep the original error for memory handling and report a final abstention to the worker.
type judgeSplitFailed struct{ error }

func (e judgeSplitFailed) Unwrap() error { return e.error }

func (s *judgeSplit) started() bool { return len(s.refs) != 0 || s.stage != "" }

func (s *judgeSplit) failed(err error, c judgeConfig, resumable bool) (judgeResult, error) {
	stage := judgeErrorStage(err)
	if stage == errJudgeOutOfTime.stage {
		return judgeResult{}, err // cut from outside: it says nothing about the references
	}
	if stage == "context-full" {
		s.stage = stage
		return judgeResult{}, err
	}
	s.failures++
	if resumable && judgeRetry(stage) && s.failures < c.genRetries {
		return judgeResult{}, err
	}
	s.stage = judgeSplitUnmatched
	return judgeResult{}, judgeSplitFailed{err}
}

func (s *judgeSplit) resume(answer, prompt string, cap *int, c judgeConfig, f judgeCalls) (judgeResult, error) {
	if s.stage == "context-full" {
		return judgeResult{}, errJudgeContextFull
	}
	if s.stage == "" {
		for len(s.readings) < 2 {
			reading, err := f.compare(prompt, s.refs[len(s.readings)], answer)
			if err != nil {
				return s.failed(err, c, f.split != nil)
			}
			s.readings = append(s.readings, reading)
			s.failures = 0
		}
		first, second := s.readings[0], s.readings[1]
		switch {
		case first == judgeTrue && second == judgeTrue:
			s.stage = "sc-diverge"
		case first != judgeUnknown && second != judgeUnknown && first != second:
			// A single match needs an independent reference to corroborate it.
			if len(s.refs) == 2 {
				third, err := f.generate(prompt, cap, c.temperature)
				if err != nil {
					return s.failed(err, c, f.split != nil)
				}
				s.refs = append(s.refs, third)
				s.failures = 0
			}
			reading, err := f.compare(prompt, s.refs[2], answer)
			if err != nil {
				return s.failed(err, c, f.split != nil)
			}
			s.stage = judgeSplitUnmatched
			if reading == judgeTrue {
				s.stage = "sc-diverge"
			}
		default:
			s.stage = judgeSplitUnmatched
		}
	}
	trace := map[string]any{"stage": s.stage, "refs": append([]string{}, s.refs...), "n_gen": len(s.refs)}
	for k, v := range s.notes {
		trace[k] = v
	}
	return judgeResult{Verdict: judgeUnknown, Stage: s.stage, Trace: trace}, nil
}

const (
	judgeSplitMemoEntries = 64
	judgeSplitMemoBytes   = 192 * 1024
)

func (memo *judgeMemo) keepSplit(key [2]string, s *judgeSplit, err error) error {
	n := 0
	for _, ref := range s.refs {
		n += len(ref)
	}
	if n > judgeSplitMemoBytes {
		s.refs = nil
		if s.stage == "" {
			s.stage, err = judgeSplitUnmatched, judgeSplitFailed{err}
		}
	}
	if memo.splits == nil {
		memo.splits = make(map[[2]string]*judgeSplit)
	}
	if memo.splits[key] == nil {
		if len(memo.splitOrder) == judgeSplitMemoEntries {
			finished := slices.IndexFunc(memo.splitOrder, func(k [2]string) bool {
				return memo.splits[k].stage != ""
			})
			if finished < 0 && s.stage != "" {
				return err
			}
			oldest := max(finished, 0)
			delete(memo.splits, memo.splitOrder[oldest])
			memo.splitOrder = slices.Delete(memo.splitOrder, oldest, oldest+1)
		}
		memo.splitOrder = append(memo.splitOrder, key)
		memo.splits[key] = s
	}
	return err
}
