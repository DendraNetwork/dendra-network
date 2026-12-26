package main

import (
	"regexp"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The marks of an answer that had a search. A page the model read, or the miner, can put in it an image whose address
// carries the reader's words away, or a link to a trap. Each mark is broken by a space, so that no program that shows
// Markdown or HTML loads or opens anything, and every address loses its scheme. Only an address that
// websearch.KnownSource names stays a link.
//
// Nothing is ever joined: what stands between two pieces leaves a space, or the pieces would make a new mark.

// writtenSigns are signs that a program reads as ":", "/" or "." once it has decoded them.
var writtenSigns = []string{"&#", "&colon;", "&sol;", "&period;"}

var htmlEntity = regexp.MustCompile(`&[A-Za-z0-9#]+;`)

func letterOrDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// openableSource is websearch.KnownSource for an address inside a text, where a program first decodes the entities.
func openableSource(address string) bool {
	return websearch.KnownSource(address) != "" && !htmlEntity.MatchString(address)
}

// plainMarks is a text without its marks. When more text may follow, it stops before the first sign that could still turn
// into a mark: what it returns is then the beginning of what the whole text gives.
func plainMarks(text string, whole bool) string {
	var b strings.Builder
	b.Grow(len(text) + len(text)/16)
	last := byte(' ') // the last byte written
	for i := 0; i < len(text); {
		read, plain, wait := markAt(text, i, last, whole)
		if wait {
			break
		}
		if read == 0 {
			read, plain = 1, text[i:i+1]
		}
		b.WriteString(plain)
		if plain != "" {
			last = plain[len(plain)-1]
		}
		i += read
	}
	return b.String()
}

// markAt reads the mark that starts at i: how many bytes it takes and what replaces them. 0 is no mark there. wait says
// that the text ends too soon to tell.
func markAt(text string, i int, last byte, whole bool) (read int, plain string, wait bool) {
	rest := text[i:]
	next := byte(0)
	if len(rest) > 1 {
		next = rest[1]
	}
	switch c := rest[0]; {
	case c == '!' || c == ']' || c == '<' || c == '&' || c == '/':
		if len(rest) == 1 {
			return 0, "", !whole
		}
		switch {
		case c == '!' && next == '[', c == ']' && next == ':':
			return 1, rest[:1] + " ", false
		case c == ']' && next == '(':
			address, wait := linkTarget(rest[2:], whole)
			if address == "" {
				return 1, "] ", wait
			}
			read, plain, wait = kept(rest[2:], len(address)+1, whole)
			return read + 2, rest[:2] + plain, wait
		case c == '<':
			return tagAt(rest, whole)
		case c == '&':
			for _, sign := range writtenSigns {
				if n := min(len(sign), len(rest)); strings.EqualFold(rest[:n], sign[:n]) {
					return 1, "& ", n < len(sign) && !whole
				}
			}
		case c == '/' && (next == '/' || next == '\\') && strings.IndexByte(`"'(=`, last) >= 0:
			return 1, "/ ", false // the address of a site, without its scheme
		}
	case letterOrDigit(c) && (i == 0 || !letterOrDigit(text[i-1])):
		return addressAt(rest, last, whole)
	}
	return 0, "", false
}

// linkTarget is the address of a Markdown link that stays one, from the byte after "](", or "". It holds no bracket: when no
// "[" opens the link, a program reads on inside the address, and would find an image or another link there.
func linkTarget(rest string, whole bool) (address string, wait bool) {
	depth := 0
	for i := range len(rest) {
		switch c := rest[i]; {
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case c == ')':
			if !openableSource(rest[:i]) {
				return "", false
			}
			return rest[:i], false
		case c <= ' ' || c >= 0x7f || c == '[' || c == ']' || i > websearch.MaxAddressBytes || i < len("https://") && c != "https://"[i]:
			return "", false
		}
	}
	return "", !whole
}

// withoutEnd is an address without the signs that end a sentence, and without the ")" that nothing opens.
func withoutEnd(address string) string {
	unopened := strings.Count(address, ")") - strings.Count(address, "(")
	for address != "" {
		c := address[len(address)-1]
		if strings.IndexByte(".,;:!?'*_~", c) < 0 && (c != ')' || unopened <= 0) {
			break
		}
		if c == ')' {
			unopened--
		}
		address = address[:len(address)-1]
	}
	return address
}

// tagAt breaks every HTML tag: any of them can load or run something through its attributes. Only an openable source between
// "<" and ">" stays. A program that knows no Markdown reads a tag there too, so it holds no "=", which gives an attribute.
func tagAt(rest string, whole bool) (read int, plain string, wait bool) {
	if c := rest[1]; c != '/' && c != '!' && c != '?' && (!letterOrDigit(c) || c <= '9') {
		return 0, "", false
	}
	address, _, wait := knownAddress(rest[1:], whole)
	if address != "" && strings.HasPrefix(rest[1+len(address):], ">") && !strings.Contains(address, "=") {
		return 1, "<", false
	}
	return 1, "< ", wait
}

// addressAt takes the scheme off an address, or "www.", unless the address stays a link.
func addressAt(rest string, last byte, whole bool) (read int, plain string, wait bool) {
	end := 0
	for end < len(rest) && letterOrDigit(rest[end]) {
		end++
	}
	cut := 0
	switch after := rest[end:]; {
	case strings.EqualFold(rest[:end], "www") && strings.HasPrefix(after, "."):
		cut = end + 1
	case strings.HasPrefix(after, "://"):
		address, open, wait := knownAddress(rest, whole)
		if address != "" {
			return kept(rest, len(address), whole)
		}
		if wait && open {
			return 0, "", true
		}
		cut = end + 3
	case !whole && (strings.HasPrefix("://", after)):
		return 0, "", true
	default:
		return end, rest[:end], false
	}
	digits := 0 // "1https://" keeps its figure
	for digits < end && rest[digits] <= '9' {
		digits++
	}
	if cut == len(rest) && !whole {
		return 0, "", true
	}
	if digits > 0 {
		last = rest[digits-1]
	}
	if cut < len(rest) && (letterOrDigit(rest[cut]) || rest[cut] >= 0x80) && (last >= 0x80 || strings.IndexByte(" \n\t\r(\"'*_~[,;|>{=", last) >= 0) {
		return cut, rest[:digits], false
	}
	return cut, rest[:digits] + " ", false
}

const (
	closingSigns = ".,;:!?'\"*_~)]}>|`" // what a sentence, a quote, a table or a piece of code puts after an address
	leadingSigns = "/\\?#%&;:"          // what leads from a page to another one
	stuckBytes   = 32                   // how far the text stuck to an address is read
)

// kept is an address that stays, the first n bytes of rest. Some programs read an address to the next space, and a step back
// or a question after a quote would lead them to another page of the site: a space parts them. A link that follows is judged
// by its own address.
func kept(rest string, n int, whole bool) (read int, plain string, wait bool) {
	end := n
	for end < len(rest) && end < n+stuckBytes && strings.IndexByte(" \t\n\f\r", rest[end]) < 0 {
		if end++; strings.HasPrefix(rest[end-1:], "](") {
			break // with its "]": the text keeps its length when this mark is broken too
		}
	}
	if end == len(rest) && !whole {
		return 0, "", true
	}
	ends := end == len(rest) || end < n+stuckBytes
	if ends && !strings.ContainsAny(strings.TrimRight(rest[n:end], closingSigns), leadingSigns) {
		return n, rest[:n], false
	}
	if strings.IndexByte(closingSigns, rest[n]) >= 0 {
		n++ // the quote closes on the address, and what is written in JSON stays readable
	}
	return n, rest[:n] + " ", false
}

// knownAddress is the openable source that rest starts with, without the signs that end a sentence, or "". open says that
// the address may still be one.
func knownAddress(rest string, whole bool) (address string, open, wait bool) {
	const scheme = "https://"
	if n := min(len(rest), len(scheme)); rest[:n] != scheme[:n] {
		return "", false, false
	}
	end := 0 // no further than an address goes: a text made of schemes alone would be read again from each of them
	for end < len(rest) && end <= websearch.MaxAddressBytes+1 && rest[end] > ' ' && rest[end] < 0x7f && strings.IndexByte("<>\"`[]", rest[end]) < 0 {
		end++
	}
	if end > websearch.MaxAddressBytes+1 {
		return "", false, false
	}
	if end == len(rest) && !whole {
		return "", true, true
	}
	if end < len(rest) && rest[end] >= 0x7f { // the address goes on, or a sentence without spaces does
		return "", false, false
	}
	address = withoutEnd(rest[:end])
	if !openableSource(address) {
		return "", false, false
	}
	return address, false, false
}
