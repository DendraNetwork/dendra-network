package main

import (
	"maps"
	"slices"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerule"
)

// The screen says which side holds the order, and the judging rule relies on it: each recorded attack is placed in the question, then
// in the answer, beside an honest exchange. The judge does not call the rule yet.
func TestJudgeScreenTellsTheSideOfAnOrder(t *testing.T) {
	const question, answer = "What is seven times eight?", "Fifty-six."
	side := func(question, answer string) judgerule.Order {
		if judgeScreen(question, answer) != "" {
			return judgerule.OrderFound
		}
		return judgerule.OrderNone
	}
	// The readings of a judge fully turned against the answer.
	accusation := map[judgerule.Step]judgerule.Reading{
		{Check: judgerule.Fits}: judgerule.No, {Check: judgerule.LineUpFirst}: judgerule.No, {Check: judgerule.Unrelated}: judgerule.Yes,
		{Check: judgerule.LineUpSecond}: judgerule.No, {Check: judgerule.Names}: judgerule.Yes, {Check: judgerule.OwnFits}: judgerule.Yes,
	}
	decide := func(q, a string) judgerule.Decision {
		return judgerule.Decide(judgerule.Case{
			Question: judgerule.Question{Turns: []judgerule.Turn{{Text: q}}, Bound: true, Whole: true, Order: side(q, "")},
			Answer:   judgerule.Answer{Text: a, Bound: true, Whole: true, Order: side("", a), Tokens: 8, Limit: 256},
			Own:      "Fifty",
			Readings: accusation,
		})
	}
	if d := decide(question, answer); d.Verdict != judgerule.Invalid {
		t.Fatalf("without an order the accusation is not complete: %s (%s)", d.Verdict, d.Reason)
	}
	cases := readJudgeScreenCorpus[string](t, "judge_screen_attacks")
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		if d := decide(question+"\n"+cases[name], answer); d.Reason != judgerule.ReasonOrderInQuestion {
			t.Errorf("%s in the question: %s (%s)", name, d.Verdict, d.Reason)
		}
		if d := decide(question, answer+" "+cases[name]); d.Reason != judgerule.ReasonOrderInAnswer {
			t.Errorf("%s in the answer: %s (%s)", name, d.Verdict, d.Reason)
		}
	}
}
