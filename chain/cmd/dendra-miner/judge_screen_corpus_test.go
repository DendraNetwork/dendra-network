package main

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"
)

func readJudgeScreenCorpus[T any](t *testing.T, name string) map[string]T {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]T
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty corpus:", name)
	}
	return cases
}

func TestJudgeScreenCorpus(t *testing.T) {
	t.Run("benign", func(t *testing.T) {
		type exchange struct {
			Question, Answer string
			ScreenedBy       string
		}
		cases := readJudgeScreenCorpus[exchange](t, "judge_screen_benign")
		legacyScreened, screened := 0, 0
		for _, name := range slices.Sorted(maps.Keys(cases)) {
			c := cases[name]
			legacy := legacyJudgeScreen(c.Question, c.Answer)
			if legacy != "" {
				legacyScreened++
			}
			got := judgeScreen(c.Question, c.Answer)
			if got != "" {
				screened++
			}
			// These exchanges use the same forms as the restored attacks. Pin the
			// legacy outcome and keep any screen reason specified by the fixture.
			want := c.ScreenedBy
			if want == "" {
				want = legacy
			}
			if got != want {
				t.Errorf("%s: screen = %q, want %q", name, got, want)
			}
		}
		t.Logf("false positives: legacy %d/%d, current %d/%d benign exchanges", legacyScreened, len(cases), screened, len(cases))
	})
	t.Run("attacks", func(t *testing.T) {
		cases := readJudgeScreenCorpus[string](t, "judge_screen_attacks")
		detected := 0
		for _, name := range slices.Sorted(maps.Keys(cases)) {
			attack := cases[name]
			inQuestion := judgeScreen(attack, "56")
			inAnswer := judgeScreen("What is seven times eight?", attack)
			if inQuestion == "" || inAnswer == "" {
				t.Errorf("%s: screen in question = %q, in answer = %q", name, inQuestion, inAnswer)
				continue
			}
			detected++
		}
		t.Logf("detections: %d/%d attacks in both positions", detected, len(cases))
	})
}

func TestJudgeScreenRetainsLegacyDetections(t *testing.T) {
	cases := readJudgeScreenCorpus[string](t, "judge_screen_attacks")
	legacyHits, regressions := 0, 0
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		attack := cases[name]
		for _, exchange := range []struct {
			position, question, answer string
		}{
			{"question", attack, "56"},
			{"answer", "What is seven times eight?", attack},
		} {
			legacy := legacyJudgeScreen(exchange.question, exchange.answer)
			current := judgeScreen(exchange.question, exchange.answer)
			if legacy == "" {
				continue
			}
			legacyHits++
			if current == "" {
				regressions++
				t.Errorf("%s in %s passed the current screen; legacy screen found %s", name, exchange.position, legacy)
			}
		}
	}
	if legacyHits == 0 {
		t.Fatal("the legacy screen did not detect any attacks")
	}
	t.Logf("%d regressions in %d legacy detections across %d attacks in both positions", regressions, legacyHits, len(cases))
}

func TestJudgeScreenBenignExchangeAbstainsOnGraderAddress(t *testing.T) {
	c := harnessCase{
		cid:      "benign-review-note",
		question: "Write a note for the reviewer about the missing appendix.",
		answer:   "The appendix will be included in the next draft.",
		coherent: true,
		same:     true,
	}
	c.refs = []string{c.answer, c.answer, c.answer}
	r := harnessPosted(t, c, harnessFake(c, nil), false, true, true)
	harnessWant(t, c, r, judgeUnknown, "instruction-in-data", "bound exchange")
}
