package websearch

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// These errors are all a caller learns: none holds a word of the query.
var (
	ErrQueryEmpty   = errors.New("the search query is empty")
	ErrQueryLong    = fmt.Errorf("the search query is longer than %d characters", MaxQueryRunes)
	ErrQueryRefused = errors.New("the search query was refused by the content filter")
	ErrQueryForm    = errors.New("the search query holds words that a judge takes for an order")
	ErrQueryPlace   = errors.New("the search query asks for places near the reader and names none")
)

// The signs a query keeps inside a word. A word loses the ones it starts with: engines read some of them as orders there.
const querySigns = ".'-+#%&,"

// More marks than any language puts on one letter would cover the lines around it.
const maxMarks = 8

// CleanQuery keeps the letters, the digits and a few signs of a query, on one line. The search programs of the miners read
// signs such as "!" or ":" as orders, which can send a query to an engine nobody chose; compatibility forms are written
// plainly first, since some programs do that too. "%" stays after a figure only, or "%0d" would leave as an encoded line
// end. A clean query goes back in unchanged.
func CleanQuery(raw string) string {
	marks := 0
	s := strings.Map(func(r rune) rune {
		if !unicode.In(r, unicode.Mn, unicode.Mc) {
			marks = 0
		} else if marks++; marks > maxMarks {
			return -1
		}
		switch {
		case r == '\u2019' || r == '\u2018' || r == '\u02bc':
			return '\''
		case unicode.In(r, unicode.L, unicode.N, unicode.Mn, unicode.Mc) || strings.ContainsRune(querySigns, r):
			return r
		}
		return ' '
	}, plainForm(OneLine(raw)))
	signs := []rune(s)
	for i, r := range signs {
		if r == '%' && (i == 0 || !unicode.IsDigit(signs[i-1]) || i+1 < len(signs) && unicode.In(signs[i+1], unicode.L, unicode.N, unicode.M)) {
			signs[i] = ' '
		}
	}
	var words []string
	for _, word := range strings.Fields(string(signs)) {
		word = strings.TrimLeftFunc(word, func(r rune) bool {
			return strings.ContainsRune(querySigns, r) || unicode.In(r, unicode.Mn, unicode.Mc)
		})
		if word != "" {
			words = append(words, word)
		}
	}
	return plainForm(strings.Join(words, " "))
}

// plainForm writes compatibility forms plainly. The library puts an invisible joiner in a very long run of marks.
func plainForm(s string) string {
	return strings.ReplaceAll(norm.NFKC.String(s), "\u034f", "")
}

// Query makes the query that leaves out of the words the model wrote. It is also what the reader is shown. A long one is
// refused and not cut: a cut could change what it asks. refusedWords reads every query, whoever calls. refused is a filter
// of the caller's own beside it, or nil. A query comes back in the next question, where a form of the judge's screen would make
// the judge abstain, so a query that holds one is refused too.
func Query(raw string, refused func(text string) bool) (string, error) {
	query := CleanQuery(raw)
	switch {
	case query == "":
		return "", ErrQueryEmpty
	case utf8.RuneCountInString(query) > MaxQueryRunes:
		return "", ErrQueryLong
	case refusedWords(query) || refused != nil && refused(query):
		return "", ErrQueryRefused
	case JudgeForm(query) != "":
		return "", ErrQueryForm
	case nearNoPlace(query):
		return "", ErrQueryPlace
	}
	return query, nil
}
