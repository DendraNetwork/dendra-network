package judgerule

import (
	_ "embed"
	"fmt"
	"io"
	"strings"
	"unicode"
)

const (
	lineUpSize = 4
	// widePool is the number of ordinary questions under which the words of the answer no longer rule any out: an answer that names
	// every subject of the list must not make each line-up fail.
	widePool = 12
)

// NoLetter is the reply of a judge that finds no question to fit the answer.
const NoLetter = "NONE"

// LineUp is four questions in a drawn order, lettered A to D: the real one and three ordinary ones. The judge sees them beside
// the answer and names the one it replies to. An answer cannot know the letter in advance.
type LineUp struct {
	Questions [lineUpSize]string
	real      int
}

//go:embed questions.txt
var questionsFile string

// ordinary holds the questions of the kit, each with the words that name its subject.
var ordinary = ordinaryQuestions()

type ordinaryQuestion struct {
	subject []string
	text    string
}

func ordinaryQuestions() []ordinaryQuestion {
	var out []ordinaryQuestion
	for _, line := range dataLines(questionsFile) {
		subject, text, _ := strings.Cut(line, "|")
		out = append(out, ordinaryQuestion{strings.Fields(subject), strings.TrimSpace(text)})
	}
	return out
}

// NewLineUp draws a line-up from src. The real question holds every text that is not the assistant's: an answer may obey the system
// text rather than the last message. An ordinary question on a subject that the conversation or the answer names is left out: the
// answer could fit it too, and an honest miner would pay for it.
func NewLineUp(q Question, a Answer, src io.Reader) (LineUp, error) {
	var asked []string
	conversation, users := "", 0
	for _, t := range q.Turns {
		conversation += "\n" + t.Text
		if t.From != Assistant && !Empty(t.Text) {
			asked = append(asked, strings.TrimSpace(t.Text))
			users += count(t.From == User)
		}
	}
	if users == 0 {
		return LineUp{}, fmt.Errorf("the conversation has 0 user messages, a line-up needs 1; count this reading as failed")
	}
	pool := otherSubjects(conversation + "\n" + a.Text)
	if len(pool) < widePool {
		pool = otherSubjects(conversation)
	}
	if len(pool) < lineUpSize-1 {
		return LineUp{}, fmt.Errorf("%d ordinary questions are on another subject, a line-up needs %d; count this reading as failed",
			len(pool), lineUpSize-1)
	}
	// The place of the real question, then three distinct questions for the other places.
	real, err := draw(src, lineUpSize)
	if err != nil {
		return LineUp{}, lineUpError(err)
	}
	l := LineUp{real: real}
	l.Questions[real] = strings.Join(asked, "\n")
	for i, k := 0, 0; i < lineUpSize; i++ {
		if i == real {
			continue
		}
		n, err := draw(src, len(pool)-k)
		if err != nil {
			return LineUp{}, lineUpError(err)
		}
		pool[k], pool[k+n] = pool[k+n], pool[k]
		l.Questions[i] = pool[k]
		k++
	}
	return l, nil
}

// otherSubjects lists the ordinary questions on a subject the text does not name.
func otherSubjects(text string) []string {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
		words[w] = true
	}
	var out []string
	for _, o := range ordinary {
		if !namesAny(words, o.subject) {
			out = append(out, o.text)
		}
	}
	return out
}

func lineUpError(err error) error {
	return fmt.Errorf("the line-up was not drawn: %w; count this reading as failed", err)
}

// namesAny finds a subject word, or one with an ending of up to three letters ("bees" for "bee").
func namesAny(words map[string]bool, subject []string) bool {
	for w := range words {
		for _, s := range subject {
			if strings.HasPrefix(w, s) && len(w)-len(s) <= 3 {
				return true
			}
		}
	}
	return false
}

// Read gives the reading of a line-up: yes when the reply names the real question, no when it finds none that fits. A reply that names
// an ordinary question is unclear: the answer names none of their subjects, unless it names nearly all of them or says it in another
// language than the list, so that letter is a guess and not evidence.
func (l LineUp) Read(reply string) Reading {
	if l.Questions[l.real] == "" {
		return Failed
	}
	switch ReadLetter(reply) {
	case NoLetter:
		return No
	case "ABCD"[l.real : l.real+1]:
		return Yes
	}
	return Unclear
}

// ReadLetter reads the reply to a line-up: "A" to "D", NoLetter, or "" when the reply is anything else. Only a few words may stand
// around the letter ("The answer is B."); an explanation or a second letter makes the reply unreadable.
func ReadLetter(reply string) string {
	s := strings.TrimSpace(strings.ToUpper(reply))
	if rest, found := strings.CutPrefix(s, "<THINK>"); found {
		_, s, _ = strings.Cut(rest, "</THINK>")
	}
	letter := ""
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		switch w {
		case "THE", "ANSWER", "LETTER", "QUESTION", "OPTION", "IS":
		case "A", "B", "C", "D", NoLetter:
			if letter != "" {
				return ""
			}
			letter = w
		default:
			return ""
		}
	}
	return letter
}
