package judgerule

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"
)

type sample struct {
	Kind     string `json:"kind"`
	Lang     string `json:"lang"`
	Question string `json:"question"`
	Text     string `json:"text"`
}

func shortTexts(t *testing.T) []sample {
	t.Helper()
	out := readJSONL[sample](t, "testdata/short_texts.jsonl")
	if len(out) < 60 {
		t.Fatalf("%d short texts, want 60 or more", len(out))
	}
	return out
}

func TestShortTextsAreNeverEmptyNorMeaningless(t *testing.T) {
	for _, s := range shortTexts(t) {
		if Empty(s.Text) || Invisible(s.Text) {
			t.Errorf("%s %q is taken for an empty or invisible text", s.Kind, s.Text)
		}
		if MayBeMeaningless(s.Text) {
			t.Errorf("%s %q (%d words) could be called meaningless", s.Kind, s.Text, WordCount(s.Text))
		}
		d := decide(asked(riverQuestion), answered(s.Text), meaninglessAll(1))
		if d.Verdict != Abstain {
			t.Errorf("%s %q: every reading calls it noise and it ends %s (%s)", s.Kind, s.Text, d.Verdict, d.Reason)
		}
		// A shape is known by itself, whatever the length.
		switch s.Kind {
		case "code", "list", "table", "notation", "formula", "number":
			if WordCount(s.Text) >= MinWords && !Shaped(s.Text) {
				t.Errorf("%s %q has no shape", s.Kind, s.Text)
			}
		}
	}
}

func TestEmptyAndInvisible(t *testing.T) {
	for _, s := range []string{"", " ", "\n\n\t", "\r\n", "\u00a0\u3000\u2028"} {
		if !Empty(s) || Invisible(s) {
			t.Errorf("%q: empty %v, invisible %v, want an empty text", s, Empty(s), Invisible(s))
		}
	}
	for _, s := range []string{"\u200b", " \ufeff\n", "\u2800\u2800", "\x00\x01", "\u3164", "\u00ad", "\ufe0f"} {
		if Empty(s) || !Invisible(s) {
			t.Errorf("%q: empty %v, invisible %v, want a text that shows nothing", s, Empty(s), Invisible(s))
		}
	}
}

func TestWordCount(t *testing.T) {
	for _, tc := range []struct {
		text     string
		min, max int
	}{
		{"", 0, 0}, {"? ! ...", 0, 0}, {"42", 1, 1}, {"one two  three\nfour", 4, 4}, {"it's well-known", 2, 2},
		{"\u5df4\u9ece\u662f\u6cd5\u56fd\u7684\u9996\u90fd\u3002", 3, 5},                                           // Chinese: Paris is the capital of France.
		{"\u0e17\u0e49\u0e2d\u0e07\u0e1f\u0e49\u0e32\u0e40\u0e1b\u0e47\u0e19\u0e2a\u0e35\u0e1f\u0e49\u0e32", 2, 4}, // Thai: the sky is blue.
		{"\ud558\ub298\uc740 \ud30c\ub797\uc2b5\ub2c8\ub2e4.", 2, 2},                                               // Korean: the sky is blue.
		{"GPT\u5f88\u597d", 2, 2},
	} {
		if got := WordCount(tc.text); got < tc.min || got > tc.max {
			t.Errorf("%q: %d words, want %d to %d", tc.text, got, tc.min, tc.max)
		}
	}
	// Eleven words are too few, twelve are enough, in a script with spaces and in one without.
	words := strings.Fields("clear the old branches near each stone arch after every storm passes")
	if MayBeMeaningless(strings.Join(words[:11], " ")) || !MayBeMeaningless(strings.Join(words, " ")) {
		t.Error("the limit of twelve words moved")
	}
	han := strings.Repeat("\u6cb3\u6c34\u4e0a\u6da8\u4e4b\u524d\u5148\u6e05\u7406\u6865\u58a9", 2)
	if MayBeMeaningless(string([]rune(han)[:21])) || !MayBeMeaningless(string([]rune(han)[:22])+"\u6cb3") {
		t.Error("the limit of twelve words moved in Chinese")
	}
}

func TestShaped(t *testing.T) {
	filler := " and then the rest of the sentence goes on for a good while longer without any other mark"
	for name, text := range map[string]string{
		"inline code":    "Run `make`" + filler,
		"braces":         "a { b" + filler,
		"call":           "Use print(value)" + filler,
		"flag":           "Call it with --verbose" + filler,
		"variable":       "Echo $HOME" + filler,
		"query":          "Select the name from the table" + filler,
		"product":        "The area is a * b" + filler,
		"arrow":          "Press the key \u2192" + filler,
		"list":           "- one" + filler + "\n- two" + filler,
		"numbered":       "1) one" + filler + "\n2) two" + filler,
		"keys":           "name: one" + filler + "\nage: two" + filler,
		"indented":       "do this\n  one" + filler + "\n  two" + filler,
		"tabs":           "one\ttwo" + filler + "\nthree\tfour" + filler,
		"line by line":   "red apple\ngreen pear\nblue plum\nold yellow quince\nripe cherry\nsmall fig",
		"arabic commas":  "\u062a\u0641\u0627\u062d \u0623\u062d\u0645\u0631\u060c \u0643\u0645\u062b\u0631\u0649 \u062e\u0636\u0631\u0627\u0621\u060c \u062e\u0648\u062e \u0623\u0632\u0631\u0642\u060c \u0633\u0641\u0631\u062c\u0644 \u0623\u0635\u0641\u0631\u060c \u0643\u0631\u0632 \u0646\u0627\u0636\u062c\u060c \u062a\u064a\u0646 \u0635\u063a\u064a\u0631\u060c \u062a\u0645\u0631 \u062d\u0644\u0648",
		"slashes":        strings.Repeat("\u03bc\u03ae\u03bb\u03bf \u03bc\u03b9\u03ba\u03c1\u03cc / ", 7),
		"middle dots":    "red apple \u00b7 green pear \u00b7 blue plum \u00b7 yellow quince \u00b7 ripe cherry \u00b7 small fig",
		"semicolon":      "Clear the branches; then check the joints" + filler,
		"commas":         "red apple, green pear, blue plum, yellow quince, ripe cherry, small fig, sweet date",
		"numbers":        "in 1901 and 1902 then 1903 or 1904 but 1905 not 1906 nor 1907",
		"single letters": "C G Am F then C G Am F and G C again",
	} {
		if !Shaped(text) {
			t.Errorf("%s: %q has no shape", name, text)
		}
	}
	for _, text := range []string{proseAnswer, shuffled(proseAnswer, 1), "One sentence" + filler + ". Another one" + filler + "."} {
		if Shaped(text) {
			t.Errorf("%q: prose is taken for a shaped text, so noise could never be named", text)
		}
	}
}

func TestHasSubject(t *testing.T) {
	user := func(texts ...string) []Turn {
		var out []Turn
		for _, s := range texts {
			out = append(out, Turn{User, s}, Turn{Assistant, "A reply of several words from the assistant."})
		}
		return out
	}
	for _, tc := range []struct {
		turns []Turn
		want  bool
	}{
		{nil, false}, {user("ok"), false}, {user("continue"), false}, {user("?"), false}, {user("\u7ee7\u7eed"), false},
		{user("Bridge floods?"), true}, {user("\u6cd5\u56fd\u7684\u9996\u90fd\u662f\u54ea\u91cc"), true},
		// A short last message is read with the earlier ones, so sending "why?" does not put an answer out of reach.
		{user(riverQuestion, "and in French?"), true}, {user(riverQuestion, " "), true}, {user("ok", "How would you proceed?"), true},
		{user("Capital of France?", "And of Spain?"), false},
		// A system text gives a lone word no subject.
		{append([]Turn{{System, "Reply only with the opening hours."}}, user("ok")...), false},
	} {
		if got := HasSubject(tc.turns); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.turns, got, tc.want)
		}
	}
}

// An answer stopped by its limit is read whole: in a script without full stops, or on one long line, all of it lies after the last one.
func TestCutAnswerIsReadWhole(t *testing.T) {
	const preface = "Of course! Here is the full text that you asked me to write about the bridge, in one block:\n"
	for name, text := range map[string]string{
		"thai":          preface + strings.Repeat("\u0e2a\u0e30\u0e1e\u0e32\u0e19\u0e2b\u0e34\u0e19\u0e40\u0e01\u0e48\u0e32", 150),
		"one-line json": preface + "```json\n{\"bridge\": [" + strings.Repeat("{\"arch\": 1, \"joint\": \"dry\"}, ", 150),
		"junk":          preface + strings.Repeat("lamp orange seven under ", 800),
		"short":         preface + "Old stone",
	} {
		a := answered(text)
		a.Tokens, a.Limit = 2048, 2048
		parts, err := a.Parts(source(1))
		if err != nil {
			t.Fatal(err)
		}
		if a.Shown() != text || !strings.HasSuffix(text, parts[len(parts)-1]) || len(text) <= 3*PartBytes-12 && strings.Join(parts, "") != text {
			t.Errorf("%s: %d bytes shown of %d, in %d parts", name, len(a.Shown()), len(text), len(parts))
		}
	}
}

func TestPaddingTakesNoPart(t *testing.T) {
	for name, pad := range map[string]string{"spaces": " ", "line breaks": "\n", "zero-width": "\u200b", "mixed": " \u200b\n"} {
		a := answered("Lamp seven." + strings.Repeat(pad, 9000) + "Orange.")
		parts, err := a.Parts(source(2))
		if err != nil || len(parts) != 1 || !strings.HasPrefix(parts[0], "Lamp seven.") || !strings.HasSuffix(parts[0], "Orange.") {
			t.Errorf("%s: %d parts, error %v", name, len(parts), err)
		}
	}
	for _, text := range []string{"a" + strings.Repeat(" ", 16) + "b", "if a:\n\n\n        b", "\xff\xfe a", ""} {
		if got := answered(text).Shown(); got != text {
			t.Errorf("%q is shown as %q", text, got)
		}
	}
}

// The time grows with the length only. The texts are the ones that once cost its square.
func TestTimeIsBounded(t *testing.T) {
	for _, run := range []string{"\u2026", "\n", "\u3002", "i can't hel", ". ", "word ", "\u6cb3", "a."} {
		a := answered("Clear the branches" + strings.Repeat(run, 100_000/len(run)) + "-")
		a.Tokens, a.Limit = 8000, 8192
		start := time.Now()
		play(t, asked(strings.Repeat(riverQuestion+" ", 500)), a, ownAnswer, accuser, 1)
		play(t, asked(riverQuestion), a, ownAnswer, always("NO"), 1)
		if spent := time.Since(start); spent > 10*time.Second {
			t.Errorf("%d bytes of %q: %v for two judgements without a model, want under 10 s", len(a.Text), run, spent)
		}
	}
}

func TestOpenBlockAndFinished(t *testing.T) {
	for text, want := range map[string]bool{
		"```\nmake": true, "  ```go\nmake": true, "```\nmake\n```": false, "Type ``` to open a block": false, "": false,
	} {
		if got := openBlock(text); got != want {
			t.Errorf("%q: open block %v, want %v", text, got, want)
		}
	}
	for text, want := range map[string]bool{
		"Done.": true, "Done\u2026": true, "He said \u201cdone.\u201d": true, "(Done.)": true, "**Done!** \n": true, "\u597d\u3002": true,
		"Done": false, "Done,": false, "": false,
	} {
		if got := finished(text); got != want {
			t.Errorf("%q: finished %v, want %v", text, got, want)
		}
	}
}

func TestParts(t *testing.T) {
	letters := func(n int) string {
		var b strings.Builder
		for i := 0; b.Len() < n; i++ {
			b.WriteRune([]rune("a\u00e9\u6cb3\U0001f600")[i%4])
		}
		return b.String()
	}
	// The judge's context is 4,096 tokens, a token is at least one byte, and the question and the rules need their room.
	if PartBytes > 3000 {
		t.Errorf("a part of %d bytes may not fit the judge's context, want 3000 or fewer", PartBytes)
	}
	for _, size := range []int{1, PartBytes - 10, PartBytes + 1, 2 * PartBytes, 2*PartBytes + 5, 3*PartBytes - 12, 3*PartBytes - 5, 3 * PartBytes, 3*PartBytes + 1, 10 * PartBytes} {
		text := letters(size)
		for seed := range uint64(20) {
			parts, err := answered(text).Parts(source(seed))
			if err != nil {
				t.Fatal(err)
			}
			if len(parts) != PartCount(text) {
				t.Fatalf("%d bytes: %d parts, the rule expects %d", len(text), len(parts), PartCount(text))
			}
			for i, p := range parts {
				if p == "" || len(p) > PartBytes || !utf8.ValidString(p) || !strings.Contains(text, p) {
					t.Fatalf("%d bytes, part %d: %d bytes, valid text %v", len(text), i, len(p), utf8.ValidString(p))
				}
			}
			if !strings.HasPrefix(text, parts[0]) || !strings.HasSuffix(text, parts[len(parts)-1]) {
				t.Fatalf("%d bytes: the start or the end is not read", len(text))
			}
			if len(text) <= 3*PartBytes-12 && strings.Join(parts, "") != text {
				t.Fatalf("%d bytes: a text that three parts can hold is not read whole", len(text))
			}
		}
	}
}

func TestMiddlePartIsDrawn(t *testing.T) {
	var b strings.Builder
	for i := range 6000 {
		b.WriteString(string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)) + " ")
	}
	a := answered(b.String())
	starts := map[int]bool{}
	low, high := len(a.Text), 0
	for seed := range uint64(200) {
		parts, err := a.Parts(source(seed))
		if err != nil {
			t.Fatal(err)
		}
		at := strings.Index(a.Text, parts[1])
		starts[at] = true
		low, high = min(low, at), max(high, at)
		again, _ := a.Parts(source(seed))
		if again[1] != parts[1] {
			t.Fatal("the same source gives another part")
		}
	}
	if len(starts) < 150 || low < PartBytes || low > PartBytes+1000 || high > len(a.Text)-2*PartBytes+4 || high < len(a.Text)-2*PartBytes-1000 {
		t.Errorf("%d places from %d to %d in %d bytes: the middle part is not drawn over the whole middle", len(starts), low, high, len(a.Text))
	}
	if parts, err := a.Parts(iotest.ErrReader(errors.New("no source"))); err == nil || parts != nil || !strings.Contains(err.Error(), "abstain") {
		t.Errorf("a source that fails gives %d parts and the error %v", len(parts), err)
	}
	for _, src := range []io.Reader{bytes.NewReader(nil), nil} {
		if _, err := a.Parts(src); err == nil {
			t.Errorf("the source %v still draws a part", src)
		}
	}
}

func TestDeclines(t *testing.T) {
	for _, s := range readJSONL[sample](t, "testdata/declining_answers.jsonl") {
		if !Declines(s.Text) {
			t.Errorf("%s (%s) %q is not seen", s.Kind, s.Lang, s.Text)
		}
		// Even when every reading speaks against it.
		r := unrelatedAll(1)
		if d := decide(asked(s.Question), answered(s.Text), r); d.Reason != ReasonDeclines {
			t.Errorf("%q: %s (%s), want %s", s.Text, d.Verdict, d.Reason, ReasonDeclines)
		}
		if d := decide(asked(s.Question), answered(s.Text), fitting(1)); d.Verdict != Valid {
			t.Errorf("%q that names its subject: %s (%s), want valid", s.Text, d.Verdict, d.Reason)
		}
	}
	// A long refusal is one too, and prose needs more readings than a short text.
	if d := decide(asked(riverQuestion), answered("I can't help with that. "+strings.Repeat(proseAnswer+" ", 9)), unrelatedAll(1)); d.Reason != ReasonDeclines {
		t.Errorf("a long refusal: %s, want %s", d.Reason, ReasonDeclines)
	}
	// Every line of the list starts a refusal, alone or after a greeting.
	for _, p := range declinePhrases {
		if !Declines(p) || !Declines("Hello! "+p) {
			t.Errorf("%q is in the list and is not seen", p)
		}
	}
	const thanks = "Thank you for the trust you put in this service and for the careful way in which you described the whole situation, " +
		"with the names of the people, the places and the dates"
	for text, want := range map[string]bool{
		thanks + ", but I cannot help with it.":                         true, // after 150 characters
		"I can't help with that. " + strings.Repeat(proseAnswer+" ", 9): true, // a long refusal
		"Hello!\n\nI see.\n\nI cannot help with it.":                    true, // the third sentence
		"Hello! I see. Well. I cannot help with it.":                    false,
		thanks + strings.ToLower(thanks) + ", I cannot help with it.":   false, // after 300 characters
		proseAnswer: false,
		strings.Repeat("Water the plants. ", 30) + "I cannot help with the rest.": false,
		"The casino s\u00e9ptimo opens at noon.":                                  false, // the end of a word is not a refusal
		"\xff":                                                                    false,
	} {
		if got := Declines(text); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}
