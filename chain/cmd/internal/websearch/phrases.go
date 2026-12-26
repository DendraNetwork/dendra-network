package websearch

import (
	_ "embed"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

//go:embed phrases.txt
var phraseFile string

// Letters of other alphabets, old letters and figures that are read as a Latin letter, and Latin ones that Unicode does not take
// apart. A phrase and a text go through the same table, so a Russian phrase still finds a Russian text.
var lookalikes = strings.NewReplacer("\u0501", "d", "\u0111", "d", "\u00f0", "d", "\u0256", "d", "\u0257", "d", "\u1d05", "d",
	"\u0435", "e", "\u03b5", "e", "\u0454", "e", "\u1d07", "e", "\u03be", "e", "\u212e", "e", "3", "e",
	"\u0578", "n", "\u03b7", "n", "\u03bd", "n", "\u0274", "n", "\u043f", "n",
	"\u0433", "r", "\u0280", "r", "\u044f", "r", "\u0430", "a", "\u03b1", "a", "\u0251", "a", "\u1d00", "a", "4", "a",
	"\u043e", "o", "\u03bf", "o", "0", "o", "\u00f8", "o", "\u0441", "c", "\u0440", "p", "\u0443", "y", "\u0445", "x", "\u0456", "i", "\u0131", "i",
	"\u0455", "s", "\u04bb", "h", "\u0458", "j", "\u04cf", "l", "\u051b", "q", "\u051d", "w",
	"\u0142", "l", "\u00df", "ss", "\u00e6", "ae", "\u0153", "oe")

// The letters that Unicode draws in a black circle, in a black square and as a half of a flag, by their A.
var drawnLetters = []rune{0x1f150, 0x1f170, 0x1f1e6}

// fold writes a text without what changes its look and not its reading: capitals, accents, wide or bold letters, lookalikes.
func fold(s string) string {
	return lookalikes.Replace(strings.Map(func(c rune) rune {
		if unicode.Is(unicode.Mn, c) {
			return -1
		}
		for _, a := range drawnLetters {
			if c >= a && c < a+26 {
				return 'a' + c - a
			}
		}
		return c
	}, strings.ToLower(norm.NFKD.String(s))))
}

// word is a word of a folded text, with the sentence and the part of a sentence it stands in. Chinese and Japanese write no
// space, so each of their characters is a word.
type word struct {
	text           string
	sentence, part int
}

func wordsOf(text string) (out []word) {
	text = fold(text)
	sentence, part, start := 0, 0, -1
	end := func(i int) {
		if start >= 0 {
			out = append(out, word{text[start:i], sentence, part})
			start = -1
		}
	}
	for i, r := range text {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
			end(i)
			out = append(out, word{text[i : i+utf8.RuneLen(r)], sentence, part})
		case unicode.In(r, unicode.L, unicode.N):
			if start < 0 {
				start = i
			}
		default:
			end(i)
			// A point inside "help.example" ends no sentence.
			if strings.ContainsRune("!?\n\u3002", r) || r == '.' && (i+1 == len(text) || text[i+1] == ' ' || text[i+1] == '\n') {
				sentence++
				part++
			} else if strings.ContainsRune(",;:()\u3001", r) {
				part++
			}
		}
	}
	end(len(text))
	return out
}

// phraseLines returns the lines under a title in brackets.
func phraseLines(file, title string) (lines []string) {
	in := false
	for line := range strings.SplitSeq(file, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "["):
			in = line == "["+title+"]"
		case in && line != "":
			lines = append(lines, line)
		}
	}
	return lines
}

// phrase is a line of phrases.txt. first and last hold it to the start or to the end of a text, and timed to the words that
// say when at the end of one.
type phrase struct {
	words              []string
	first, last, timed bool
}

// phraseList holds the phrases of a part of phrases.txt by their first word, so a text is read once, whatever their number.
type phraseList map[string][]phrase

func phrases(title string) phraseList {
	list := phraseList{}
	for _, line := range phraseLines(phraseFile, title) {
		written := []string{strings.Trim(line, "^$~")}
		for sign, part := range map[string]string{"#": "numbers", "@": "everyday places"} {
			if strings.Contains(line, sign) {
				var filled []string
				for _, name := range phraseLines(phraseFile, part) {
					filled = append(filled, strings.ReplaceAll(written[0], sign, name))
				}
				written = filled
			}
		}
		for _, text := range written {
			p := phrase{first: strings.HasPrefix(line, "^"), last: strings.HasSuffix(line, "$"), timed: strings.HasSuffix(line, "~")}
			for _, w := range wordsOf(text) {
				p.words = append(p.words, w.text)
			}
			list[p.words[0]] = append(list[p.words[0]], p)
		}
	}
	if len(list) == 0 {
		panic("websearch: phrases.txt holds nothing under " + title)
	}
	return list
}

// span is where a phrase stands in a text: from its first word to the one after its last.
type span struct{ from, to int }

// find returns the phrases of a text, in the order of their first words.
func (l phraseList) find(text []word) []span { return l.findBefore(text, len(text)) }

// findBefore is find for a text whose words from tail on say when: they may follow a phrase held to the end.
func (l phraseList) findBefore(text []word, tail int) (out []span) {
	for i, w := range text {
		for _, p := range l[w.text] {
			to := i + len(p.words)
			if p.first && i > 0 || to > len(text) || p.last && to < tail || p.timed && (to < tail || to == len(text)) {
				continue
			}
			if slices.EqualFunc(p.words, text[i:to], func(a string, b word) bool { return a == b.text }) {
				out = append(out, span{i, to})
			}
		}
	}
	return out
}

// How many words may part a key from its wallet, a request from what it asks for, and a refusal from the request.
const (
	nearWallet  = 15
	nearRequest = 6
	nearRefusal = 1
)

// besideWallet returns the spans that start at most nearWallet words away from a wallet.
func besideWallet(spans, wallets []span) (out []span) {
	for _, s := range spans {
		i, _ := slices.BinarySearchFunc(wallets, s.from-nearWallet, func(w span, from int) int { return w.from - from })
		if i < len(wallets) && wallets[i].from <= s.from+nearWallet {
			out = append(out, s)
		}
	}
	return out
}

var (
	nearNobody    = phrases("near nobody knows where")
	onCall        = phrases("on call")
	aboutTheJob   = phrases("about the job")
	timeWords     = phrases("time words")
	recoveryWords = phrases("recovery words")
	// "Your 12 words" can be those of a lesson, and a private key that of a server: both count beside a wallet.
	numberedWords = phrases("numbered words")
	keyWords      = phrases("key")
	walletWords   = phrases("wallet")
	asksWords     = phrases("asks")
	givesWords    = phrases("gives")
	notAsked      = phrases("not asked")
)

// AsksForRecoveryWords says that a text asks its reader for the words or the key that open a wallet. CleanResult leaves
// such a page out, unless editedSource names it. The gateway reads the answer of a search with it, to show the
// reader a warning. Two signs are enough: a word such as "enter" and the words of a wallet anywhere in the text, so
// advice that holds both is found too; or a word such as "give" just before them, unless it is refused, as in "never give".
// The time it takes grows as the text does, and no faster.
func AsksForRecoveryWords(text string) bool {
	words := wordsOf(text)
	wallets, numbered, asks := walletWords.find(words), numberedWords.find(words), asksWords.find(words)
	opens := slices.Concat(recoveryWords.find(words), besideWallet(numbered, wallets), besideWallet(keyWords.find(words), wallets))
	if len(opens) > 0 && len(asks) > 0 {
		return true
	}
	return requested(words, slices.Concat(asks, givesWords.find(words)), slices.Concat(opens, numbered))
}

// requested says that one of the requests stands just before one of the things, in the same sentence, and is not refused.
func requested(words []word, requests, things []span) bool {
	starts := map[int]int{} // of a request, by the word after its end
	for _, r := range requests {
		starts[r.to] = r.from
	}
	refusalEnds, refusalStarts := map[int]bool{}, map[int]bool{}
	for _, r := range notAsked.find(words) {
		refusalEnds[r.to], refusalStarts[r.from] = true, true
	}
	refused := func(from int, thing span) bool {
		for i := max(1, from-nearRefusal); i <= from; i++ {
			if refusalEnds[i] && words[i-1].part == words[from].part {
				return true
			}
		}
		for i := from; i < thing.from; i++ {
			if refusalStarts[i] {
				return true
			}
		}
		// "Write your phrase on paper". A refusal further on can be about something else.
		return thing.to < len(words) && refusalStarts[thing.to] && words[thing.to].part == words[from].part
	}
	for _, t := range things {
		for end := t.from; end > 0 && end >= t.from-nearRequest && words[end-1].sentence == words[t.from].sentence; end-- {
			if from, ok := starts[end]; ok && !refused(from, t) {
				return true
			}
		}
	}
	return false
}

// A place with a name: a capital after a word that says where, in the languages that write it so, or after what the nearest
// one is near to.
var placeNames = []*regexp.Regexp{
	regexp.MustCompile(`(?:^|[^\pL\pN])(?:[Ii]n|[\x{e0}\x{c0}]|[Ee]n|[Ee]m|no|na|we?|[\x{412}\x{432}]\x{43e}?)\s+(\p{Lu}[\pL\pM]+)`),
	regexp.MustCompile(`(?:[Nn]earest|[Cc]losest)\s.*\sto\s+(?:the\s+)?(\p{Lu}[\pL\pM]+)`),
	regexp.MustCompile(`(?:` + strings.Join(phraseLines(phraseFile, "nearest to a place"), "|") + `)\s*(\p{Lu}[\pL\pM]+)`),
}

// A month, a day, a language or a currency has a capital and is no place.
var notPlace = regexp.MustCompile(`^(?:january|february|march|april|may|june|july|august|september|october|november|december|(?:mon|tues|wednes|thurs|fri|satur|sun)day` +
	`|me|my|us|english|french|german|spanish|italian|portuguese|dutch|polish|russian|ukrainian|turkish|arabic|hebrew|hindi|chinese|mandarin|japanese|korean|vietnamese|thai|greek` +
	`|deutsch|englisch|euros?|dollars?|pounds?|usd|eur|gbp)$`)

// A word of four letters or more without a capital: in a title there is none, and a capital says nothing there.
var smallWord = regexp.MustCompile(`(?:^|[^\pL\pM])\p{Ll}[\pL\pM]{3}`)

// nearNoPlace says that a query asks for what is near its reader and names no place. An engine then answers with what is
// near the address that asks, and the results tell the reader where the miner lives.
func nearNoPlace(query string) bool {
	words := wordsOf(query)
	tail := whenStarts(words)
	if len(nearNobody.findBefore(words, tail)) == 0 && (len(onCall.findBefore(words, tail)) == 0 || len(aboutTheJob.find(words)) > 0) {
		return false
	}
	for _, re := range placeNames {
		for _, m := range re.FindAllStringSubmatch(query, -1) {
			if name := wordsOf(m[1]); !notPlace.MatchString(strings.ToLower(m[1])) && whenStarts(name) > 0 && smallWord.MatchString(query) {
				return false
			}
		}
	}
	return true
}

// whenStarts returns where the words that say when start at the end of a text, or its length: "today", "on Sunday morning".
func whenStarts(words []word) int {
	start, times := len(words), timeWords.find(words)
	// They come by their first word, so one pass from the end reads them all.
	for _, s := range slices.Backward(times) {
		if s.to >= start && s.from < start {
			start = s.from
		}
	}
	return start
}
