package websearch

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Result is one page as the model reads it and as the envelope keeps it. Number is the one the model cites. Via is the web
// engine that gave it, or "" for an open source; the model is not told.
type Result struct {
	Number  int
	Title   string
	Address string
	Text    string
	Via     string
}

// The tags that engines read as control tokens: <|name|>, and the two forms with one bar, then the ones without a bar.
// They hold no space, so the space that replaces one cannot join two halves into another.
var engineTag = regexp.MustCompile(`<[|\x{ff5c}][^<>\s]{0,64}>|<[^<>\s]{1,64}[|\x{ff5c}]>` +
	`|(?i:</?(?:think|tool_call|tool_response|start_of_turn|end_of_turn|bos|eos)/?>)`)

// CleanText leaves only text a reader can see, on lines that end the same way, without engine tags.
func CleanText(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029:
			return '\n'
		case r == '\t' || unicode.Is(unicode.Zs, r):
			return ' '
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Co, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			return -1
		}
		return r
	}, s)
	return engineTag.ReplaceAllString(s, " ")
}

// OneLine is CleanText on one line, with single spaces.
func OneLine(s string) string { return strings.Join(strings.Fields(CleanText(s)), " ") }

// What a program that shows Markdown or HTML would load or open, and every address: with a scheme, after "//" or "www.", or
// a name followed by a path, a port, a query or a fragment, whatever writes the point and the slash. A bare name such as
// "node.js" or "Booking.com" is a word.
var addressForms = regexp.MustCompile(`(?i)!\[|\]\(|<img` +
	`|[a-z][a-z0-9+.-]*://\S*|https?:\S+|(?:javascript|vbscript|mailto|magnet):\S+|data:[a-z]+/\S*|www\.\S+` +
	`|//(?:[\pL\pN_-]+\.)+[\pL\pN_-]+\S*` +
	`|(?:[\pL\pN_-]+\.)+(?:[a-z]{2,}|xn--[a-z0-9-]+)\.?(?::\d|[/\\]|[?#]\S)\S*` +
	`|[a-z0-9-]+\x{3002}[a-z]{2,}[/\\]\S*|https?%3a%2f%2f\S*|\S*&(?:#0*(?:46|47|58)|#x0*(?:2e|2f|3a)|period|sol|colon);\S*` +
	`|localhost:\d\S*|[a-z][\pL\pN_-]*:\d{2,5}/[^\s\d]\S*|\[(?:[0-9a-f]{0,4}:){2,7}[0-9a-f.:]*\](?::\d|/)\S*` +
	`|\d{1,3}(?:\.\d{1,3}){3}(?::\d|/[^\s\d])\S*`)

// Two names of software, "Node.js/Express". No site has a name that ends with "js".
var scriptNames = regexp.MustCompile(`(?i)^[a-z0-9]+\.js/[a-z][a-z.]*[,;]?$`)

// A number between brackets at the start of a line is how ToolMessage names a source. A page that writes one could put its
// words under the name of another site.
var sourceNumber = regexp.MustCompile(`^[^\pL\pN]*[\[\x{ff3b}\x{3010}\x{3014}\x{27e6}]\s*\pN{1,3}\s*[\]\x{ff3d}\x{3011}\x{3015}\x{27e7}]+`)

// resultLine is OneLine without addressForms and without sourceNumber. A page could ask the model for a picture whose address
// holds the reader's words. Each piece leaves a space, so two halves cannot join into another.
func resultLine(s string) string {
	line := OneLine(s)
	for {
		next := OneLine(addressForms.ReplaceAllStringFunc(line, func(found string) string {
			if scriptNames.MatchString(found) {
				return found
			}
			return " "
		}))
		next = strings.TrimLeft(sourceNumber.ReplaceAllString(next, ""), " ")
		if next == line {
			return line
		}
		line = next
	}
}

// validVia accepts "" and the short name of a web engine.
func validVia(via string) bool {
	return len(via) <= MaxViaBytes && strings.Trim(via, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// cutWords shortens a text to n bytes, at the end of a word when it holds several.
func cutWords(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if space := strings.LastIndexByte(s[:cut+1], ' '); space > 0 {
		cut = space
	}
	return strings.TrimRight(s[:cut], " ")
}

// CleanResults keeps the first MaxResults results that CleanResult keeps, and numbers them from 1.
func CleanResults(found []Result, refused func(text string) bool) []Result {
	var out []Result
	for _, r := range found {
		if len(out) == MaxResults {
			break
		}
		if r, ok := CleanResult(r, refused); ok {
			r.Number = len(out) + 1
			out = append(out, r)
		}
	}
	return out
}

// CleanResult returns a result that fits in MaxResultBytes once quoted, under the number it came with, or false when it has
// no web address, a domain that holds a form of the judge, nothing left to read, a false claim to be Dendra's, a request for the
// words of a wallet outside the edited sources, a Via that is no name, or a text that refused says no to. A nil refused refuses
// nothing. A result that comes out goes back in unchanged.
func CleanResult(r Result, refused func(text string) bool) (Result, bool) {
	address, ok := WebAddress(r.Address)
	// Some addresses are longer once written, or hold a name that cannot be read again: an envelope would refuse them.
	if again, stable := WebAddress(address); !ok || !stable || again != address || !validVia(r.Via) {
		return Result{}, false
	}
	// The model and the juror read the domain too, on a line of its own.
	source := "[1] " + SourceDomain(address)
	if JudgeForm(source) != "" {
		return Result{}, false
	}
	const quoting = len("| \n")
	room := MaxResultBytes - quoting - len(source)
	// Each line is cut, then screened: a cut can give a line the ending that a form looks for.
	take := func(line string, limit int) string {
		line = cutWords(resultLine(line), min(limit, room-quoting))
		if line == "" || JudgeForm(line) != "" {
			return ""
		}
		room -= quoting + len(line)
		return line
	}
	title := take(cutWords(r.Title, maxRawResult), MaxTitleBytes)
	var lines []string
	for line := range strings.SplitSeq(CleanText(cutWords(r.Text, maxRawResult)), "\n") {
		if line = take(line, MaxResultBytes); line != "" {
			lines = append(lines, line)
		}
	}
	clean := Result{Number: r.Number, Title: title, Address: address, Text: strings.Join(lines, "\n"), Via: r.Via}
	text := title + "\n" + clean.Text
	// A page about a crime must not have the whole question refused by the filter that reads the next prompt.
	if title+clean.Text == "" || FalseDendra(clean) || !editedSource(address) && AsksForRecoveryWords(text) || refused != nil && refused(text) {
		return Result{}, false
	}
	return clean, true
}

// ToolMessage is what the model reads after a search. The miner sends it to its engine, and the juror writes it again from
// the round in the envelope: the two are the same bytes. Each result is cleaned again, so a miner cannot put in the
// envelope what a search could not have given. Each part has its own line: a title followed by a bracket or a dash could
// make a form that neither has alone.
func ToolMessage(r Round) string {
	var lines []string
	for _, result := range r.Results[:min(len(r.Results), MaxResults)] {
		result, ok := CleanResult(result, nil)
		if !ok {
			continue
		}
		lines = append(lines, fmt.Sprintf("[%d] %s", result.Number, SourceDomain(result.Address)))
		for _, part := range []string{result.Title, result.Text} {
			if part != "" {
				lines = append(lines, part)
			}
		}
	}
	switch {
	case r.Outcome == OutcomeFailed:
		lines = []string{"The search could not be done. Answer from what you know and say that you could not check it."}
	case len(lines) == 0:
		lines = []string{"No result was found."}
	}
	return "Result of web_search:\n| " + strings.ReplaceAll(strings.Join(lines, "\n"), "\n", "\n| ")
}
