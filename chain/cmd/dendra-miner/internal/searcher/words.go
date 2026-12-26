package searcher

import (
	_ "embed"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var letterForms = strings.NewReplacer("ß", "ss", "ø", "o", "ł", "l", "đ", "d", "æ", "ae", "\u0153", "oe", "ı", "i")

// Fold writes a text the way names and words are compared: small letters, no accents, one space between words. The list of
// places was written with it too.
func Fold(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Mn, r):
			return -1
		case unicode.In(r, unicode.L, unicode.N, unicode.Mc):
			return r
		}
		return ' '
	}, norm.NFKD.String(strings.ToLower(s)))
	return strings.Join(strings.Fields(norm.NFC.String(letterForms.Replace(s))), " ")
}

// joined says that a word is of a script that puts no space between words, or, in Korean, that glues endings to them. It is
// then looked for anywhere in a text.
func joined(word string) bool {
	return strings.ContainsFunc(word, func(r rune) bool {
		return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
	})
}

//go:embed words.txt
var wordLists string

// The lists of words.txt.
var (
	smallWords   = listed("say nothing of the subject")
	timeWords    = listed("time")
	weatherWords = listed("weather")
	newsWords    = listed("news")
	placeBefore  = listed("before a place")
)

func listed(title string) map[string]bool {
	out := map[string]bool{}
	_, rest, _ := strings.Cut(wordLists, "\n["+title+"]\n")
	list, _, _ := strings.Cut(rest, "\n[")
	for w := range strings.FieldsSeq(Fold(list)) {
		out[w] = true
	}
	return out
}

// subject lists the words of a query that say what it is about, folded: those of none of the lists.
func subject(query string, but ...map[string]bool) (out []string) {
	for w := range strings.FieldsSeq(Fold(query)) {
		if !slices.ContainsFunc(but, func(list map[string]bool) bool { return list[w] }) && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// firstLetters is what is compared of a word: "floods" and "flooding" are about the same thing.
func firstLetters(w string) string {
	for i := range w {
		if utf8.RuneCountInString(w[:i]) == 5 {
			return w[:i]
		}
	}
	return w
}

// about counts the words that the beginning of a text holds. Nothing further is used of it, and a stranger's text can grow
// eleven times once folded.
func about(text string, words []string) (n int) {
	text = Fold(text[:min(len(text), 8<<10)])
	starts := map[string]bool{}
	for w := range strings.FieldsSeq(text) {
		starts[firstLetters(w)] = true
	}
	for _, w := range words {
		if starts[firstLetters(w)] || joined(w) && strings.Contains(text, w) {
			n++
		}
	}
	return n
}

// matching keeps the texts that hold at least half of the words, the ones that hold most first, and most of them at most.
// Without a word to look for, the question is about the news of the day: the first texts are kept.
func matching(texts, words []string, most int) []string {
	type scored struct {
		text string
		n    int
	}
	var kept []scored
	for _, t := range texts {
		if n := about(t, words); 2*n >= len(words) {
			kept = append(kept, scored{t, n})
		}
	}
	slices.SortStableFunc(kept, func(a, b scored) int { return b.n - a.n })
	var out []string
	for _, k := range kept[:min(len(kept), most)] {
		out = append(out, k.text)
	}
	return out
}
