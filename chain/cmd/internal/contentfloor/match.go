package contentfloor

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Compiled applies the gateway's word boundaries to a built-in expression.
type Compiled struct {
	Category string
	re       *regexp.Regexp
}

var Builtins = compilePatterns()

func compilePatterns() []Compiled {
	var out []Compiled
	for _, p := range Patterns {
		re := regexp.MustCompile(`(?i)` + strings.ReplaceAll(p.Expr, `\b`, ""))
		out = append(out, Compiled{p.Category, re})
	}
	return out
}

// Category returns the first matching category, or an empty string when the text passes.
func Category(text string) string {
	text = foldI.Replace(text)
	for _, p := range Builtins {
		if p.matches(text) {
			return p.Category
		}
	}
	return ""
}

func wordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// Include dotted and dotless i in the case-insensitive patterns.
var foldI = strings.NewReplacer("İ", "i", "ı", "i")

func (p Compiled) MatchString(text string) bool {
	return p.matches(foldI.Replace(text))
}

func (p Compiled) matches(text string) bool {
	for _, span := range p.re.FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:span[0]])
		after, _ := utf8.DecodeRuneInString(text[span[1]:])
		if !wordRune(before) && !wordRune(after) {
			return true
		}
	}
	return false
}

// WholeWords is the length of the beginning of a text that no later word can change: up to the last sign that ends one.
// Checked further, a word cut in two could be refused for its first half. A script written without spaces is cut after
// any of its characters.
func WholeWords(text string) int {
	for end := len(text); end > 0; {
		r, size := utf8.DecodeLastRuneInString(text[:end])
		if !wordRune(r) || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar) {
			return end
		}
		end -= size
	}
	return 0
}
