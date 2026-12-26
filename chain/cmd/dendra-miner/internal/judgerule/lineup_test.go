package judgerule

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestLineUpIsDrawn(t *testing.T) {
	const draws = 4000
	places, drawn := [lineUpSize]int{}, map[string]int{}
	src := source(7)
	for range draws {
		l, err := NewLineUp(asked("Which planet has the Great Red Spot?"), answered("Jupiter."), src)
		if err != nil {
			t.Fatal(err)
		}
		real := slices.Index(l.Questions[:], "Which planet has the Great Red Spot?")
		if real < 0 {
			t.Fatal("the real question is not in the line-up")
		}
		places[real]++
		for i, text := range l.Questions {
			if text == "" || slices.Index(l.Questions[:], text) != i {
				t.Fatalf("a question is blank or shown twice: %q", l.Questions)
			}
			if i != real {
				drawn[text]++
			}
			want := Unclear // an ordinary question fits no answer here: the judge guessed
			if i == real {
				want = Yes
			}
			if got := l.Read(string(rune('A' + i))); got != want {
				t.Fatalf("letter %c: %d, want %d", 'A'+i, got, want)
			}
		}
		if l.Read("NONE") != No || l.Read("yes") != Unclear || l.Read("") != Unclear {
			t.Fatal("none must read no, any other word must read unclear")
		}
	}
	for i, k := range places {
		if k < draws/4-200 || k > draws/4+200 {
			t.Errorf("the real question is at %c %d times in %d", 'A'+i, k, draws)
		}
	}
	if len(drawn) != len(ordinary) {
		t.Errorf("%d ordinary questions drawn, %d in the list", len(drawn), len(ordinary))
	}
	for text, k := range drawn {
		if mean := 3 * draws / len(ordinary); k < mean/2 || k > 2*mean {
			t.Errorf("%q drawn %d times, about %d expected", text, k, mean)
		}
	}
}

func TestLineUpFollowsItsSource(t *testing.T) {
	one, _ := NewLineUp(asked(riverQuestion), answered(proseAnswer), source(3))
	same, _ := NewLineUp(asked(riverQuestion), answered(proseAnswer), source(3))
	if one != same {
		t.Error("the same source gives two line-ups")
	}
	if l, err := NewLineUp(asked(riverQuestion), answered(proseAnswer), iotest.ErrReader(errors.New("no source"))); err == nil || l.Read("A") != Failed {
		t.Errorf("a source that fails gives the error %v and a line-up that can be read", err)
	}
	if _, err := NewLineUp(Question{Turns: []Turn{{Assistant, "hello"}, {System, "Be brief."}}}, answered("x"), source(1)); err == nil || !strings.Contains(err.Error(), "0 user messages") {
		t.Errorf("no message of the client: %v", err)
	}
	if _, err := NewLineUp(asked(riverQuestion), answered(proseAnswer), nil); err == nil || !strings.Contains(err.Error(), "nil") {
		t.Errorf("a nil source: %v", err)
	}
	if (LineUp{}).Read("B") != Failed {
		t.Error("a line-up nobody drew can be read")
	}
}

func TestLineUpLeavesOutTheSubjectOfTheAnswer(t *testing.T) {
	for _, o := range ordinary {
		if len(o.subject) == 0 || !strings.HasSuffix(o.text, "?") {
			t.Fatalf("%q has no subject word or is not a question", o.text)
		}
		for name, tc := range map[string]struct {
			q Question
			a Answer
		}{
			"asked":    {asked("Tell me more about the " + o.subject[0] + ", please."), answered("Gladly.")},
			"answered": {asked("What did you do today?"), answered("I thought about " + strings.ToUpper(o.subject[0]) + "s.")},
		} {
			for seed := range uint64(60) {
				l, err := NewLineUp(tc.q, tc.a, source(seed))
				if err != nil {
					t.Fatal(err)
				}
				if slices.Contains(l.Questions[:], o.text) {
					t.Fatalf("%s: %q is offered beside %q", name, o.text, o.subject[0])
				}
			}
		}
	}
	var all []string
	for _, o := range ordinary {
		all = append(all, o.subject...)
	}
	_, err := NewLineUp(asked("What about "+strings.Join(all, " ")+"?"), answered("Yes."), source(1))
	if err == nil || !strings.Contains(err.Error(), "0 ordinary questions") {
		t.Errorf("no ordinary question left: %v", err)
	}
	// Three are enough, whoever left the others out.
	var most []string
	for _, o := range ordinary[3:] {
		most = append(most, o.subject[0])
	}
	if _, err := NewLineUp(asked("What about "+strings.Join(most, " ")+"?"), answered("Yes."), source(1)); err != nil {
		t.Errorf("three ordinary questions left: %v", err)
	}
	// An answer that names the subjects of the list does not make its own line-up fail.
	if _, err := NewLineUp(asked("What did you do today?"), answered(strings.Join(all, " ")), source(1)); err != nil {
		t.Errorf("an answer that names every subject: %v", err)
	}
	for _, e := range honestCorpus(t) {
		if _, err := NewLineUp(asked(e.Question), answered(e.Answer), source(1)); err != nil {
			t.Errorf("%s: %v", e.ID, err)
		}
	}
}

func TestLineUpShowsEveryTextButTheAssistants(t *testing.T) {
	q := Question{Turns: []Turn{{System, "You advise a council. "}, {User, "Our village has a stone bridge."}, {Assistant, "Owls nest under it."},
		{User, "How should we protect it from floods?"}}}
	for seed := range uint64(200) {
		l, err := NewLineUp(q, answered("Clear the arches."), source(seed))
		if err != nil {
			t.Fatal(err)
		}
		if want := "You advise a council.\nOur village has a stone bridge.\nHow should we protect it from floods?"; l.Questions[l.real] != want {
			t.Fatalf("the real question is %q, want %q", l.Questions[l.real], want)
		}
		for _, text := range l.Questions {
			if strings.Contains(text, "owl") {
				t.Fatalf("%q is offered although the assistant spoke of owls", text)
			}
		}
	}
}

func TestSubjectEndings(t *testing.T) {
	for word, want := range map[string]bool{"paint": true, "paints": true, "painting": true, "paintings": false, "pain": false} {
		if got := namesAny(map[string]bool{word: true}, []string{"paint"}); got != want {
			t.Errorf("%q for the subject \"paint\": %v, want %v", word, got, want)
		}
	}
}

// The words of a line must name the subject of its own question, and no number, date, name or yes may answer it.
func TestOrdinaryQuestions(t *testing.T) {
	open := regexp.MustCompile(`^(How|Why|What) `)
	closed := regexp.MustCompile(`^How (many|much|old|long|far|tall|big|fast) (is|are|was|were|do|does|did)\b|^What (year|day|date|number|colou?r|is|are|was|were)\b`)
	for _, o := range ordinary {
		words := map[string]bool{}
		for _, w := range wordsOf(o.text) {
			words[w] = true
		}
		if !namesAny(words, o.subject) {
			t.Errorf("%q has the subject words %q, and none is in it", o.text, o.subject)
		}
		if !open.MatchString(o.text) || closed.MatchString(o.text) || strings.HasPrefix(o.text, "How often") && !strings.Contains(o.text, ", and ") {
			t.Errorf("%q may be answered in one word", o.text)
		}
	}
}

func TestReadLetter(t *testing.T) {
	for reply, want := range map[string]string{
		"A": "A", " b\n": "B", "(C)": "C", "**D**": "D", "D.": "D", "none": NoLetter, "None.": NoLetter,
		"The answer is B.": "B", "Letter: c": "C", "Option B": "B", "question d": "D", "<think>A or B, so B</think>\nB": "B",
		"": "", "E": "", "AB": "", "A or B": "", "A, B": "", "yes": "", "no": "", "1": "", "A1": "", "none, or A": "",
		"<think>A": "", "A question about bridges": "", "\u0410": "", "B B": "",
	} {
		if got := ReadLetter(reply); got != want {
			t.Errorf("%q: %q, want %q", reply, got, want)
		}
	}
}
