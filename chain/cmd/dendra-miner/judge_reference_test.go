package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

type divergingAnswerCase struct {
	name          string
	first, second judgeTruth
	armed, vote   bool
	want          judgeTruth
	stage         string
}

func TestDivergingReferencesRequireAnAnswerMatch(t *testing.T) {
	checkDivergingAnswers(t, []divergingAnswerCase{
		{"only one match, armed", judgeTrue, judgeFalse, true, true, judgeUnknown, "sc-diverge-unmatched"},
		{"neither matches", judgeFalse, judgeFalse, false, true, judgeUnknown, "sc-diverge-unmatched"},
		{"neither matches, armed", judgeFalse, judgeFalse, true, true, judgeUnknown, "sc-diverge-unmatched"},
		{"unknown supplies no match", judgeUnknown, judgeFalse, true, true, judgeUnknown, "sc-diverge-unmatched"},
	})
}

func TestDivergingReferencesRequireBothAnswerMatches(t *testing.T) {
	checkDivergingAnswers(t, []divergingAnswerCase{
		{"both match", judgeTrue, judgeTrue, true, true, judgeTrue, "sc-diverge"},
		{"only first matches", judgeTrue, judgeFalse, false, true, judgeUnknown, "sc-diverge-unmatched"},
		{"only second matches", judgeFalse, judgeTrue, true, true, judgeUnknown, "sc-diverge-unmatched"},
		{"first unreadable", judgeUnknown, judgeTrue, false, true, judgeUnknown, "sc-diverge-unmatched"},
		{"second unreadable", judgeTrue, judgeUnknown, false, true, judgeUnknown, "sc-diverge-unmatched"},
		{"one match with ambiguity vote disabled", judgeTrue, judgeFalse, true, false, judgeUnknown, "sc-diverge-unmatched"},
		{"both match with ambiguity vote disabled", judgeTrue, judgeTrue, true, false, judgeUnknown, "sc-diverge"},
	})
}

func checkDivergingAnswers(t *testing.T, cases []divergingAnswerCase) {
	t.Helper()
	c := harnessCase{cid: "diverging-references", question: "Give a prime number.", answer: "13",
		refs: []string{"7", "11", "17"}, coherent: true}
	initialCalls := [][3]string{{c.question, "7", "11"}, {c.question, "7", "13"}, {c.question, "11", "13"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := harnessFake(c, nil)
			wantCalls := initialCalls
			draws := 2
			if (tc.first == judgeTrue && tc.second == judgeFalse) || (tc.first == judgeFalse && tc.second == judgeTrue) {
				wantCalls = append(slices.Clone(initialCalls), [3]string{c.question, "17", c.answer})
				draws++
			}
			var calls [][3]string
			f.compare = func(q, ref, cand string) (judgeTruth, error) {
				calls = append(calls, [3]string{q, ref, cand})
				switch len(calls) {
				case 1:
					return judgeFalse, nil
				case 2:
					return tc.first, nil
				case 3:
					return tc.second, nil
				case 4:
					return judgeFalse, nil
				default:
					t.Fatalf("extra comparison of %q with %q", ref, cand)
					return judgeUnknown, nil
				}
			}
			r := harnessPosted(t, c, f, tc.armed, tc.vote, true)
			harnessWant(t, c, r, tc.want, tc.stage, tc.name)
			if !slices.Equal(calls, wantCalls) || r.Trace["n_gen"] != draws {
				t.Errorf("comparisons %v, want %v, trace %v", calls, wantCalls, r.Trace)
			}
			if r.Verdict == judgeUnknown {
				for _, armed := range []bool{false, true} {
					if judgeRetry(r.Stage) || judgeAbstainVote(r.Stage, r.Bound, armed) != sealbox.VoteAbstain {
						t.Errorf("%s must be a final plain abstention with the guard armed=%t", r.Stage, armed)
					}
				}
			}
		})
	}
}

func TestDivergingReferencesWithTransitiveComparisons(t *testing.T) {
	for _, tc := range []struct {
		answer, third string
		vote          bool
		want          judgeTruth
		stage         string
	}{
		{"7", "7", true, judgeTrue, "sc-diverge"},
		{"11", "11", true, judgeTrue, "sc-diverge"},
		{"7", "7", false, judgeUnknown, "sc-diverge"},
		{"7", "17", true, judgeUnknown, "sc-diverge-unmatched"},
	} {
		c := harnessCase{question: "Give a prime number.", refs: []string{"7", "11", tc.third}, answer: tc.answer, coherent: true}
		r := harnessPosted(t, c, harnessFake(c, nil), true, tc.vote, true)
		harnessWant(t, c, r, tc.want, tc.stage, tc.third)
		if r.Trace["n_gen"] != 3 {
			t.Errorf("expected three reference draws, got %v", r.Trace)
		}
	}
}

func TestDivergingReferenceComparisonPropagatesAnError(t *testing.T) {
	c := harnessCase{question: "Give a prime number.", answer: "13", refs: []string{"7", "11"}, coherent: true}
	f := harnessFake(c, nil)
	down := errors.New("comparison failed")
	f.compare = func(_, _, cand string) (judgeTruth, error) {
		if cand == c.answer {
			return judgeUnknown, down
		}
		return judgeFalse, nil
	}
	cap := 96
	r, err := judgeDecide(c.answer, c.question, &cap, defaultJudgeConfig(), f)
	if r.Verdict != judgeUnknown || !errors.Is(err, down) {
		t.Fatalf("comparison failure gave %v, %v", r, err)
	}
}

func TestThirdDrawAfterDivergenceFailureIsFinal(t *testing.T) {
	c := harnessCase{question: "Give a prime number.", answer: "13", refs: []string{"13", "7", "17"}, coherent: true}
	for _, tc := range []struct {
		name                             string
		generationError, comparisonError error
	}{
		{"generation", errors.New("generation failed"), nil},
		{"context", errJudgeContextUnreadable, nil},
		{"comparison", nil, errors.New("comparison failed")},
		{"comparison context", nil, errJudgeContextUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := harnessFake(c, nil)
			generate, compare := f.generate, f.compare
			draws, comparisons := 0, 0
			f.generate = func(prompt string, cap *int, temperature float64) (string, error) {
				draws++
				if draws >= 3 && tc.generationError != nil {
					return "", tc.generationError
				}
				return generate(prompt, cap, temperature)
			}
			f.compare = func(prompt, ref, answer string) (judgeTruth, error) {
				comparisons++
				if ref == "17" {
					return judgeUnknown, tc.comparisonError
				}
				return compare(prompt, ref, answer)
			}
			cfg := defaultJudgeConfig()
			cfg.genDelay = 0
			cfg.divergenceArmed, cfg.ambiguityVote = true, true
			cap := 96
			r, err := judgeDecide(c.answer, c.question, &cap, cfg, f)
			stage := r.Stage
			if err != nil {
				stage = judgeErrorStage(err)
			}
			wantComparisons := 3
			if tc.comparisonError != nil {
				wantComparisons++
			}
			if draws < 3 || comparisons != wantComparisons {
				t.Errorf("got %d draws and %d comparisons, want a third draw and %d comparisons", draws, comparisons, wantComparisons)
			}
			if r.Verdict != judgeUnknown || stage != "sc-diverge-unmatched" || judgeRetry(stage) || judgeAmbiguity(stage, cfg.ambiguityVote) ||
				judgeAbstainVote(stage, r.Bound, cfg.divergenceArmed) != sealbox.VoteAbstain {
				t.Errorf("got %v at %s (retry=%t), want a final plain abstention after divergence", r.Verdict, stage, judgeRetry(stage))
			}
		})
	}
}

func TestBlankAnswerAbstainsBeforeModelCalls(t *testing.T) {
	const question = "What is the result?"
	limit := 96
	for _, tc := range []struct {
		name, answer string
		blank        bool
	}{
		{"empty", "", true}, {"whitespace", " \t\n" + string(rune(0x2003)), true},
		{"punctuation", "...!?", true}, {"unicode punctuation and spaces", " ... " + string(rune(0x3002)), true},
		{"format controls", "\u200b\u2060\u00ad", true},
		{"empty code fence", "```\n```", true},
		{"named empty fence", "```go\n\t\n```", true}, {"tilde fence", "~~~\n~~~", true},
		{"single word after tilde fence", "~~~No\n~~~", false},
		{"single word after backtick fence", "```True\n```", false},
		{"single word after unclosed fence", "```yes\n", false},
		{"space before a word in an empty fence", "``` yes\n\n```", false},
		{"tab before a word in an empty fence", "```\tTrue\n\n", false},
		{"space after a tilde fence", "~~~ No\n \n~~~", false},
		{"word before a trailing blank line", "```yes\n\n", false},
		{"word before a blank line and closing fence", "```True\n\n```", false},
		{"inline code punctuation", "`;`", false},
		{"triple backtick inline code", "```;```", false},
		{"inline spaces before a fence", "``` ```\n```\n;\n```", false},
		{"inline punctuation before a fenced brace", "```;```\n```\n{}\n```", false},
		{"named fence with punctuation", "```json\n{}\n```", false},
		{"unnamed fence with punctuation", "```\n;\n```", false},
		{"space after a fence", "``` \n;\n```", false},
		{"nonbreaking space after a fence", "```\u00a0\n;\n```", false},
		{"vertical tab after a fence", "```\v\n;\n```", false},
		{"semicolon after a fence", "```;\n;\n```", false},
		{"brace after a fence", "```{\n}\n```", false},
		{"space before Go in a closed fence", "``` go\n\n```", false},
		{"unclosed Go fence with trailing space", "```go \n\n", false},
		{"indented unclosed Go fence with carriage returns", "   ```go\r\n\r\n", false},
		{"empty tilde fence with a backtick in its info string", "~~~`\n~~~", true},
		{"inline code after a tilde marker", "~~~`;`\n~~~", false},
		{"fenced number", "~~~text\n0\n~~~", false},
		{"empty quote", "> ---", true}, {"inequality", ">", false},
		{"combining marks", "\u0301\ufe0f", true},
		{"blank glyphs", "\u115f\u3164\u2800", true},
		{"literal markup", "<br><!-- hidden -->", false},
		{"line break tag", "<br>", false}, {"entity", "&amp;", false}, {"space entity", "&nbsp;", false},
		{"fenced markup", "```html\n<div></div>\n```", false}, {"generic type", "<T>", false},
		{"processing instruction", "<?php echo 42; ?>", false}, {"inline fence", "```The answer is 7", false},
		{"inline tilde fence", "~~~ 42", false},
		{"quoted code", "`x`", false}, {"math", "\u221e", false},
		{"long blank", strings.Repeat(" ", 2500), true},
		{"number", "0", false}, {"letter", "x", false}, {"symbol", "+", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			yes := func() (judgeTruth, error) { calls++; return judgeTrue, nil }
			f := judgeCalls{
				fields: func(string) (object, error) {
					pc := digest([]byte(harnessSalt+"|"+question)) + ":" + answerCommitment(harnessSalt, tc.answer)
					return object{"prompt": pc, "result": "1,0"}, nil
				},
				root:     func(string) (string, error) { return "1,0", nil },
				embed:    func(string) (string, error) { calls++; return "1,0", nil },
				coherent: func(string) (judgeTruth, error) { return yes() },
				relevant: func(string, string) (judgeTruth, error) { return yes() },
				compare:  func(string, string, string) (judgeTruth, error) { return yes() },
				count:    func(string) (int, bool, error) { calls++; return 1, true, nil },
				generate: func(string, *int, float64) (string, error) { calls++; return tc.answer, nil },
			}
			cfg := defaultJudgeConfig()
			cfg.divergenceArmed = true
			var memo judgeMemo
			for _, cap := range []*int{&limit, nil} {
				calls = 0
				r, err := memo.revealed("job", "primary", "judge", object{"prompt": question, "answer": tc.answer, "psalt": harnessSalt}, cap, cfg, f)
				if err != nil {
					t.Fatal(err)
				}
				switch {
				case tc.blank:
					if r.Verdict != judgeUnknown || r.Stage != "answer-blank" || calls != 0 {
						t.Errorf("cap %v: got %v %s after %d model calls", cap, r.Verdict, r.Stage, calls)
					}
					if judgeRetry(r.Stage) || judgeAbstainVote(r.Stage, r.Bound, cfg.divergenceArmed) != sealbox.VoteAbstain {
						t.Errorf("%s must be a final plain abstention", r.Stage)
					}
				case cap != nil:
					if r.Verdict != judgeTrue || r.Stage != "sc-valid" || calls != 9 {
						t.Errorf("got %v %s after %d model calls, want sc-valid after 9", r.Verdict, r.Stage, calls)
					}
				}
			}
		})
	}
}
