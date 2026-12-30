package websearch

import (
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/contentfloor"
)

// A query leaves with the address of a miner's home, so one that asks for what is manifestly illegal stays there. The subjects
// are those of the gateway: an adult, rude, medical, political or controversial search goes. floorWords refuses here what the
// gateway refuses; two parts of phrases.txt say the same things in the other languages of the chat. Those phrases also stop some
// searches about law, news and games that the gateway lets pass.
var (
	floorWords    = floorPatterns(`(?:^| )(?:`, `)(?:$| )`, "l", "i")
	floorJoined   = floorPatterns(`^(?:`, `)$`, "l", "i", `[\s-]+`, "", `\s+`, "", `\s*`, "")
	phrasesJoined = joinPhrases("child exploitation", "bombs and mass weapons")
)

// Figures written for a letter, beyond those of lookalikes. "1" stands for two letters, so the two are read as one, here and in
// the patterns of the floor.
var letterFigures = strings.NewReplacer("1", "i", "l", "i", "5", "s", "7", "t", "8", "b", "9", "g")

const (
	// maxRun is where a run of words ends, in bytes. It is longer than any phrase.
	maxRun = 100
	// minRun is for the patterns of the floor. Two ordinary words side by side can make a short one, so below this length a run
	// counts only when it is one word, or letters one by one.
	minRun = 9
)

// The French word of the news, which the gateway lets pass. Without its accent it would be the English pattern.
var frenchNews = regexp.MustCompile(`(?i)p\x{e9}dophil\pL*`)

func floorPatterns(before, after string, changes ...string) (out []*regexp.Regexp) {
	change := strings.NewReplacer(changes...)
	for _, p := range contentfloor.Patterns {
		out = append(out, regexp.MustCompile(before+change.Replace(p.Expr)+after))
	}
	return out
}

// joinPhrases returns the phrases of some parts of phrases.txt by what they make when written as one word.
func joinPhrases(titles ...string) map[string][]phrase {
	joined := map[string][]phrase{}
	for _, title := range titles {
		for _, list := range phrases(title) {
			for _, p := range list {
				key := letterFigures.Replace(strings.Join(p.words, ""))
				joined[key] = append(joined[key], p)
			}
		}
	}
	return joined
}

// queryWords returns the words of a query with the disguises of their letters taken away.
func queryWords(query string) (out []string) {
	for _, w := range wordsOf(query) {
		out = append(out, letterFigures.Replace(w.text))
	}
	return out
}

// run is some words of a query in a row, written as one.
type run struct {
	text        string
	pieces      int
	letters     bool // each piece is a single letter
	first, last bool // it starts the query, it ends it
}

// runs gives every run of words, so that a word cut in pieces, dotted or stuck to the next one is read whole.
func runs(words []string) iter.Seq[run] {
	return func(yield func(run) bool) {
		for from := range words {
			r := run{letters: true, first: from == 0}
			for to := from; to < len(words) && len(r.text) < maxRun; to++ {
				r.text += words[to]
				r.pieces++
				r.letters = r.letters && utf8.RuneCountInString(words[to]) == 1
				r.last = to == len(words)-1
				if !yield(r) {
					return
				}
			}
		}
	}
}

// refusedWords says that a query asks for what is manifestly illegal, in plain words or in disguised ones that a search engine
// would still understand.
func refusedWords(query string) bool {
	if contentfloor.Category(query) != "" {
		return true
	}
	for r := range runs(queryWords(query)) {
		for _, p := range phrasesJoined[r.text] {
			if (r.first || !p.first) && (r.last || !p.last) {
				return true
			}
		}
	}
	words := queryWords(frenchNews.ReplaceAllString(query, " "))
	if text := strings.Join(words, " "); matchesAny(floorWords, text) {
		return true
	}
	for r := range runs(words) {
		if (r.pieces == 1 || r.letters || len(r.text) >= minRun) && matchesAny(floorJoined, r.text) {
			return true
		}
	}
	return false
}

func matchesAny(patterns []*regexp.Regexp, text string) bool {
	for _, re := range patterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
