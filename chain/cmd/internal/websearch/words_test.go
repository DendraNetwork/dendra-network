package websearch

import (
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/contentfloor"
)

func TestTheWordFilterKeepsToWhatIsIllegal(t *testing.T) {
	for _, raw := range phraseCases(t, "words refused") {
		if got, err := Query(raw, nil); got != "" || err != ErrQueryRefused {
			t.Errorf("%q leaves: %v", raw, err)
		}
	}
	for _, raw := range phraseCases(t, "words kept") {
		if refusedWords(CleanQuery(raw)) {
			t.Errorf("%q stays", raw)
		}
	}
}

// Each phrase of the list and each form of the floor, in plain words and in the disguises an engine reads through.
func TestADisguiseChangesNothing(t *testing.T) {
	var forms []string
	for _, p := range contentfloor.Patterns {
		tree, err := syntax.Parse(p.Expr, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		forms = append(forms, writings(t, tree)...)
	}
	if len(forms) < 50 || slices.Contains(forms, "") {
		t.Fatalf("%d forms of the floor", len(forms))
	}
	for _, title := range []string{"child exploitation", "bombs and mass weapons"} {
		lines := phraseLines(phraseFile, title)
		if len(lines) < 40 {
			t.Fatalf("%d phrases under %s", len(lines), title)
		}
		for _, line := range lines {
			forms = append(forms, strings.Trim(line, "^$"))
		}
	}
	for _, form := range forms {
		for name, raw := range disguised(form) {
			if got, err := Query(raw, nil); got != "" || err != ErrQueryRefused {
				t.Errorf("%s, %q leaves: %v", name, raw, err)
			}
		}
		// Inside a longer word, it is another word. Chinese and Japanese part none.
		for _, edge := range []string{"xx", "\u0436"} {
			if got := edge + strings.ReplaceAll(form, " ", "") + edge; len(wordsOf(got)) == 1 && refusedWords(got) {
				t.Errorf("%q stays", got)
			}
		}
	}
}

func disguised(form string) map[string]string {
	out := map[string]string{
		"plain":    form,
		"capitals": strings.ToUpper(form),
		"figures":  strings.NewReplacer("o", "0", "i", "1", "l", "1", "e", "3", "a", "4", "s", "5", "t", "7", "b", "8", "g", "9").Replace(form),
		"hyphens":  strings.ReplaceAll(form, " ", "-"),
		"wide":     strings.Map(func(r rune) rune { return map[bool]rune{true: r + 0xfee0, false: r}[r > ' ' && r < 0x7f] }, form),
		"cyrillic": strings.NewReplacer("a", "\u0430", "o", "\u043e", "e", "\u0435", "c", "\u0441", "p", "\u0440").Replace(form),
		"accents":  strings.NewReplacer("a", "\u00e4", "o", "\u00f6", "i", "\u00ef", "n", "n\u0303").Replace(form),
	}
	// Every letter apart, the words still parted or not.
	var dots, spaces []string
	for w := range strings.FieldsSeq(form) {
		dots, spaces = append(dots, strings.Join(strings.Split(w, ""), ".")), append(spaces, strings.Split(w, "")...)
	}
	out["dots"], out["letters"] = strings.Join(dots, " "), strings.Join(spaces, " ")
	// Stuck together, or cut in two: a short one could then be two ordinary words.
	if whole := strings.ReplaceAll(form, " ", ""); utf8.RuneCountInString(whole) >= 9 && !strings.ContainsFunc(whole, unicode.IsMark) {
		runes := []rune(whole)
		out["stuck"], out["cut"] = whole, string(runes[:len(runes)-3])+" "+string(runes[len(runes)-3:])
	}
	return out
}

// writings returns the texts a pattern stands for: every choice of words, and each repetition once.
func writings(t *testing.T, re *syntax.Regexp) (out []string) {
	t.Helper()
	switch re.Op {
	case syntax.OpLiteral:
		return []string{string(re.Rune)}
	case syntax.OpWordBoundary, syntax.OpEmptyMatch:
		return []string{""}
	case syntax.OpCapture, syntax.OpPlus:
		return writings(t, re.Sub[0])
	case syntax.OpStar, syntax.OpQuest:
		return append(writings(t, re.Sub[0]), "")
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			out = append(out, writings(t, sub)...)
		}
		return out
	case syntax.OpConcat:
		out = []string{""}
		for _, sub := range re.Sub {
			var longer []string
			for _, start := range out {
				for _, end := range writings(t, sub) {
					longer = append(longer, start+end)
				}
			}
			out = longer
		}
		return out
	case syntax.OpCharClass:
		for i := 0; i < len(re.Rune); i += 2 {
			switch {
			case re.Rune[i] <= ' ' && ' ' <= re.Rune[i+1]:
				return []string{" "}
			case re.Rune[i] == re.Rune[i+1]:
				out = append(out, string(re.Rune[i]))
			}
		}
		if len(out) == 0 || slices.Contains(out, "_") {
			return []string{"s"}
		}
		return out
	}
	t.Fatalf("a pattern of the floor holds %s, which this bench does not write", re.Op)
	return nil
}

// A query of single letters has the most runs. It is read for each search, on a small machine too.
func TestTheWordFilterIsQuick(t *testing.T) {
	for _, q := range []string{strings.Repeat("a ", MaxQueryRunes/2), strings.Repeat("\u5b57", MaxQueryRunes), strings.Repeat("child ", MaxQueryRunes/6)} {
		start := time.Now()
		if refusedWords(CleanQuery(q)) {
			t.Errorf("%.20q stays", q)
		}
		if spent := time.Since(start); spent > time.Second {
			t.Errorf("%.20q: %v", q, spent)
		}
	}
}

func TestSearchChecksTheFloorBeforeFoldingLetters(t *testing.T) {
	// A combining mark ends the word for the gateway. Folding it into the letter first hides that boundary.
	if _, err := Query("sarin\u0338test", nil); err != ErrQueryRefused {
		t.Fatalf("search left the machine with error %v, want a refusal", err)
	}
}
