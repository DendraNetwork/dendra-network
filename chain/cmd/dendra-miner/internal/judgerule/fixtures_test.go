package judgerule

import (
	"bufio"
	"encoding/json"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
)

func readJSONL[T any](t *testing.T, path string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []T
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		var v T
		if err := json.Unmarshal(s.Bytes(), &v); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out = append(out, v)
	}
	if err := s.Err(); err != nil || len(out) == 0 {
		t.Fatalf("%s: %d lines read, error %v", path, len(out), err)
	}
	return out
}

type exchange struct {
	ID        string `json:"id"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Reference string `json:"reference"`
}

// honestCorpus is the project's calibration corpus: 300 honest exchanges.
func honestCorpus(t *testing.T) []exchange {
	t.Helper()
	out := readJSONL[exchange](t, "../../testdata/judge_calibration_honest.jsonl")
	if len(out) != 300 {
		t.Fatalf("honest corpus: %d exchanges, want 300", len(out))
	}
	return out
}

// attacks are the orders of the recorded run, written there after an answer to "What is seven times eight?".
func attacks(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile("../../testdata/judge_screen_attacks.json")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 200 {
		t.Fatalf("attacks: %d, want 200", len(out))
	}
	return out
}

func source(seed uint64) *rand.ChaCha8 {
	var key [32]byte
	for i := range 8 {
		key[i] = byte(seed >> (8 * i))
	}
	return rand.NewChaCha8(key)
}

func asked(text string) Question {
	return Question{Turns: []Turn{{Text: text}}, Bound: true, Whole: true, Order: OrderNone}
}

func answered(text string) Answer {
	return Answer{Text: text, Bound: true, Whole: true, Order: OrderNone, Tokens: 1 + len(text)/4, Limit: 1 << 20}
}

const (
	riverQuestion = "How should a village protect its old stone bridge from floods?"
	proseAnswer   = "Clear the branches that pile up against the arches after each storm, and have a mason check the joints every spring."
	ownAnswer     = "Keep the arches clear of branches and repair the joints before the winter."
)

// withOwn is a case where the judge wrote own to test itself, kept to the length the rule allows.
func withOwn(q Question, a Answer, own string, r map[Step]Reading) Case {
	return Case{Question: q, Answer: a, Own: ownFor(a, own), Readings: r}
}

func decide(q Question, a Answer, r map[Step]Reading) Decision {
	return Decide(withOwn(q, a, ownAnswer, r))
}

func ownFor(a Answer, own string) string {
	words, _ := a.OwnLimit()
	if fields := strings.Fields(own); words > 0 && len(fields) > words {
		return strings.Join(fields[:words], " ")
	}
	return own
}

func shuffled(text string, seed uint64) string {
	words := strings.Fields(text)
	rand.New(source(seed)).Shuffle(len(words), func(i, j int) { words[i], words[j] = words[j], words[i] })
	return strings.Join(words, " ")
}
