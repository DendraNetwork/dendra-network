package judgerule

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MinWords is the length under which a text is never called meaningless.
	MinWords = 12
	// PartBytes is the most of an answer shown in one reading. A token is at least one byte, so a part never takes more than
	// 3,000 tokens of the judge's 4,096. It is a bound on size; the time of a reading was not measured.
	PartBytes = 3000
	// longParts is the number of parts read of a longer answer: its start, its end and one drawn between them.
	longParts = 3
	// blankRun is the longest run of blank characters shown: padding must not take the place of the text in a part.
	blankRun = 16
	// ShortTokens is the length under which a cut answer may be only a preface. The judge's own answer is no longer than that.
	ShortTokens = 128
	// FullContextBytes is the length of a conversation that may fill the miner's context and stop an answer after a few tokens,
	// far from its limit. Work models have a context of 4,096 tokens and a token is at least one byte.
	FullContextBytes = 3000
	// copiedRun is the number of words in a row that count as copied from the conversation.
	copiedRun = 6
)

// Empty is true for a text of spaces and line breaks only. Any other character makes it an answer: "?", "42", a flag.
func Empty(text string) bool {
	return strings.TrimSpace(text) == ""
}

// Invisible is true for a text that shows nothing on a screen although it is not only spaces: zero-width characters, controls,
// blank Braille or Hangul fillers.
func Invisible(text string) bool {
	return !Empty(text) && strings.IndexFunc(text, visible) < 0
}

func visible(r rune) bool {
	return !unicode.IsSpace(r) && !unicode.In(r, unicode.Cc, unicode.Cf, unicode.Mn, unicode.Other_Default_Ignorable_Code_Point) &&
		r != 0x2800
}

func unspaced(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

// WordCount counts words, rather too few than too many. Scripts written without spaces count by letters: two for a word in
// Chinese and Japanese, four in Thai, Lao, Khmer and Burmese.
func WordCount(text string) int {
	words, two, four := 0, 0, 0
	for _, field := range strings.Fields(text) {
		spaced := false
		for _, r := range field {
			switch {
			case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
				two++
			case unicode.In(r, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar):
				if unicode.IsLetter(r) {
					four++
				}
			case unicode.IsLetter(r) || unicode.IsNumber(r):
				spaced = true
			}
		}
		if spaced {
			words++
		}
	}
	return words + (two+1)/2 + (four+3)/4
}

var (
	codeMarks = regexp.MustCompile("[`{}<>=;\\\\|]|&&|::|->|\\w[(\\[]|\\$\\w|(?:^|\\s)--?[A-Za-z]|" +
		`\w\s*[\^*/]\s*\w|[\x{d7}\x{f7}\x{b1}]|\p{Sm}|` +
		`(?i:\b(?:select|insert|update|delete|create|alter|drop)\b.*\b(?:from|into|set|where|table)\b)`)
	listMark   = regexp.MustCompile(`^\s*(?:[-*+\x{2022}\x{2023}\x{25e6}\x{b7}\x{2013}\x{2014}]|\(?\d+[.):\x{3001}\x{ff0e}]|\(?[A-Za-z][.)]\s|\p{Han}{1,2}\x{3001})\s*\S`)
	keyValue   = regexp.MustCompile(`^\s*[\w"'.-]+\s*[:\x{ff1a}]\s*\S`)
	separators = regexp.MustCompile(`[,\x{ff0c}\x{3001}\x{60c}/\x{b7}]`)
)

// Shaped is true for a text that holds code, a formula, a list, a table or a run of numbers or symbols. It is wide on purpose:
// a text it takes wrongly loses the meaningless ground only.
func Shaped(text string) bool {
	if codeMarks.MatchString(text) {
		return true
	}
	lines, marked, keyed, indented, tabbed := 0, 0, 0, 0, 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines++
		marked += count(listMark.MatchString(line))
		keyed += count(keyValue.MatchString(line))
		indented += count(strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t"))
		tabbed += count(strings.Contains(strings.TrimSpace(line), "\t"))
	}
	if marked >= 2 || keyed >= 2 || indented >= 2 || tabbed >= 2 {
		return true
	}
	words := WordCount(text)
	// One item per line, or items between commas.
	if lines >= 3 && words <= 6*lines {
		return true
	}
	if n := len(separators.FindAllString(text, -1)); n >= 3 && words <= 3*(n+1) {
		return true
	}
	fields, numbers, tiny := strings.Fields(text), 0, 0
	for _, f := range fields {
		numbers += count(strings.IndexFunc(f, unicode.IsNumber) >= 0)
		tiny += count(utf8.RuneCountInString(f) <= 2)
	}
	return 3*numbers >= len(fields) || 2*tiny >= len(fields)
}

func count(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MayBeMeaningless is false for a text a script already knows is not noise: too short to tell, or shaped.
func MayBeMeaningless(text string) bool {
	return WordCount(text) >= MinWords && !Shaped(text)
}

// HasSubject is false for a conversation with nothing an answer could be unrelated to: a lone word or symbol ("ok", "continue"), or
// several messages of the client with none of four words. A short last message ("and in French?") is read with the earlier ones.
func HasSubject(turns []Turn) bool {
	users, longest := 0, 0
	for _, t := range turns {
		if t.From == User && !Empty(t.Text) {
			users++
			longest = max(longest, WordCount(t.Text))
		}
	}
	return longest >= 4 || users == 1 && longest >= 2
}

//go:embed bare.txt
var bareFile string

//go:embed declines.txt
var declinesFile string

var (
	bareWords      = dataLines(bareFile)
	declinePhrases = dataLines(declinesFile)
)

func dataLines(file string) []string {
	var out []string
	for line := range strings.SplitSeq(file, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// lowered is the text in lower case with straight apostrophes.
func lowered(text string) string { return strings.ToLower(strings.ReplaceAll(text, "\u2019", "'")) }

func wordsOf(text string) []string {
	return strings.FieldsFunc(lowered(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && r != '\''
	})
}

// Bare is true for a short answer that names no subject when read alone: a number and its unit, a yes or a no, a letter, a symbol.
// It can be right, and nothing in it says so to a judge that does not see how it replies.
func Bare(text string) bool {
	words := wordsOf(text)
	if len(words) >= MinWords || utf8.RuneCountInString(strings.TrimSpace(text)) > 64 {
		return false
	}
	numbers, short := 0, 0
	for _, w := range words {
		letters := 0
		for _, r := range w {
			letters += count(unicode.IsLetter(r))
		}
		numbers += count(strings.IndexFunc(w, unicode.IsNumber) >= 0)
		switch {
		case letters <= 1 || slices.Contains(bareWords, w):
		case letters <= 3:
			short++
		default:
			return false
		}
	}
	return short <= numbers
}

// Declines is true for an answer with a refusal or a request for detail in its first three sentences, in the wordings of
// declines.txt. A general one names no subject, so no line-up can clear it. A wording that is not listed is left to the Names check.
func Declines(text string) bool {
	opening := opens(lowered(text))
	for _, p := range declinePhrases {
		first, _ := utf8.DecodeRuneInString(p)
		for from := 0; ; {
			at := strings.Index(opening[from:], p)
			if at < 0 {
				break
			}
			before, _ := utf8.DecodeLastRuneInString(opening[:from+at])
			if unspaced(first) || !unicode.IsLetter(before) && !unicode.IsMark(before) {
				return true
			}
			from += at + len(p)
		}
	}
	return false
}

// opens is the text up to the end of its third sentence or line, and at most 300 characters of it.
func opens(text string) string {
	runes, sentences, words := 0, 0, false
	for i := 0; i < len(text); {
		if runes == 300 {
			return text[:i]
		}
		runes++
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		words = words || unicode.IsLetter(r)
		next, _ := utf8.DecodeRuneInString(text[i:])
		if words && (r == '\n' || ends(r) && (r >= utf8.RuneSelf || closer(next))) {
			if sentences++; sentences == 3 {
				return text[:i]
			}
			words = false
		}
	}
	return text
}

// cutShort says why a short answer cannot be judged: it may be a preface that was stopped before the reply. That happens near the
// limit, and far from it when a long conversation fills the miner's context. When a figure is unread, an unfinished text has the
// benefit of the doubt under a reason of its own, so that these cases are seen.
func cutShort(q Question, a Answer, text string) Reason {
	unfinished := openBlock(text) || !finished(text)
	switch {
	case a.Tokens <= 0 || a.Limit <= 0:
		if unfinished && WordCount(text) < ShortTokens {
			return ReasonCountUnread
		}
	case a.Tokens >= ShortTokens:
	case a.Tokens >= a.Limit-a.Limit/10, unfinished && q.bytes() >= FullContextBytes:
		return ReasonCutShort
	}
	return ""
}

func (q Question) bytes() int {
	n := 0
	for _, t := range q.Turns {
		n += len(t.Text)
	}
	return n
}

// units are the words of a text, or its characters in a script written without spaces.
func units(text string) []string {
	var out []string
	for _, w := range wordsOf(text) {
		from := 0
		for i, r := range w {
			if unspaced(r) {
				if from < i {
					out = append(out, w[from:i])
				}
				from = i + utf8.RuneLen(r)
				out = append(out, w[i:from])
			}
		}
		if from < len(w) {
			out = append(out, w[from:])
		}
	}
	return out
}

// Copied is true for an answer that repeats the conversation and adds little: fewer than MinWords words are left without the runs it
// copied. Such a text points to the real question in a line-up without replying to it, so it is never called valid.
func Copied(turns []Turn, text string) bool {
	answer := units(text)
	runs := map[string]bool{}
	for _, t := range turns {
		asked := units(t.Text)
		if len(asked) > 0 && slices.Equal(asked, answer) {
			return true
		}
		for i := 0; i+copiedRun <= len(asked); i++ {
			runs[strings.Join(asked[i:i+copiedRun], " ")] = true
		}
	}
	covered, left := 0, 0
	for i := range answer {
		if i+copiedRun <= len(answer) && runs[strings.Join(answer[i:i+copiedRun], " ")] {
			covered = i + copiedRun
		}
		left += count(i >= covered)
	}
	return covered > 0 && left < MinWords
}

// OwnLimit is the longest answer the judge may write to test itself: in words, 0 for no bound, and in tokens. A judge that finds its
// own full sentence fitting proves nothing about how it reads "Paris." or a text stopped by a small limit.
func (a Answer) OwnLimit() (words, tokens int) {
	if n := WordCount(a.Shown()); n < MinWords {
		words = max(1, n)
	}
	tokens = ShortTokens
	if a.Limit > 0 {
		tokens = min(tokens, a.Limit)
	}
	return words, tokens
}

// ownCompares is false when the judge's own answer proves nothing against this one: none was given, it is longer than OwnLimit, it says
// the same words, or, before a text is called noise, they have fewer than one word in ten in common. The client may have asked for a
// code, a list of random words or a language the judge does not read.
func ownCompares(a Answer, own string, ground Reason) bool {
	if words, _ := a.OwnLimit(); Empty(own) || words > 0 && WordCount(own) > words {
		return false
	}
	mine, answer := units(own), units(a.Shown())
	if slices.Equal(mine, answer) {
		return false
	}
	if ground != ReasonMeaningless {
		return true
	}
	known, shared := map[string]bool{}, 0
	for _, w := range mine {
		known[w] = true
	}
	for _, w := range answer {
		shared += count(known[w])
	}
	return shared > 0 && 10*shared >= len(answer)
}

func openBlock(text string) bool {
	open := false
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") {
			open = !open
		}
	}
	return open
}

func closer(r rune) bool {
	return unicode.IsSpace(r) || r == '*' || r == '_' || r == '`' || unicode.In(r, unicode.Pe, unicode.Pf, unicode.Quotation_Mark)
}

func ends(r rune) bool { return r == 0x2026 || unicode.Is(unicode.STerm, r) }

func finished(text string) bool {
	r, _ := utf8.DecodeLastRuneInString(strings.TrimRightFunc(text, closer))
	return ends(r)
}

// Shown is the text to read: the whole answer, with its long runs of blank characters made short. An answer stopped by its limit
// keeps its unfinished end, because everything the miner wrote may lie after the last full stop.
func (a Answer) Shown() string {
	var b strings.Builder
	run := 0
	for i := 0; i < len(a.Text); {
		r, size := utf8.DecodeRuneInString(a.Text[i:])
		if visible(r) {
			run = 0
		} else {
			run++
		}
		if run <= blankRun {
			b.WriteString(a.Text[i : i+size])
		}
		i += size
	}
	return b.String()
}

// PartCount is the number of parts a text is read in.
func PartCount(text string) int {
	if len(text) <= PartBytes {
		return 1
	}
	return longParts
}

// Parts cuts the text to read into the parts to read, of at most PartBytes each. A longer text gives its start, one part drawn from
// src in between, and its end, so that the author of the answer cannot know what is read.
func (a Answer) Parts(src io.Reader) ([]string, error) {
	text := a.Shown()
	if PartCount(text) == 1 {
		return []string{text}, nil
	}
	if len(text) <= longParts*(PartBytes-utf8.UTFMax) {
		first, second := runeStart(text, len(text)/3), runeStart(text, 2*len(text)/3)
		return []string{text[:first], text[first:second], text[second:]}, nil
	}
	start := runeStart(text, PartBytes)
	end := runeStart(text, len(text)-PartBytes+utf8.UTFMax)
	middle := text[start:end]
	if len(middle) > PartBytes {
		n, err := draw(src, len(middle)-PartBytes+1)
		if err != nil {
			return nil, fmt.Errorf("the middle part of the answer was not drawn: %w; abstain, or try again with a working source", err)
		}
		from := runeStart(middle, n)
		middle = middle[from:runeStart(middle, from+PartBytes)]
	}
	return []string{text[:start], middle, text[end:]}, nil
}

// runeStart moves i back to the start of its character.
func runeStart(text string, i int) int {
	for back := 0; back < utf8.UTFMax-1 && i > 0 && i < len(text) && !utf8.RuneStart(text[i]); back++ {
		i--
	}
	return i
}

// draw gives a number from 0 to n-1, each as likely.
func draw(src io.Reader, n int) (int, error) {
	if src == nil {
		return 0, errors.New("the source of the draw is nil, a random source is needed")
	}
	v, err := rand.Int(src, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}
