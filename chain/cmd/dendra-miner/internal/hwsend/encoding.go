package hwsend

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func space(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// Check the depth and reject text that encoding/json would silently repair.
// The decoder checks the JSON grammar.
func validText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	depth, quoted := 0, false
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '"':
			quoted = !quoted
		case '\\':
			i++
			if i+5 <= len(b) && b[i] == 'u' {
				r, _ := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
				if utf16.IsSurrogate(rune(r)) {
					if i+11 > len(b) || b[i+5] != '\\' || b[i+6] != 'u' {
						return false
					}
					low, _ := strconv.ParseUint(string(b[i+7:i+11]), 16, 16)
					if utf16.DecodeRune(rune(r), rune(low)) == utf8.RuneError {
						return false
					}
					i += 10
				}
			}
		case '[', '{':
			if !quoted {
				depth++
				if depth > 900 {
					return false
				}
			}
		case ']', '}':
			if !quoted {
				depth--
			}
		}
	}
	return true
}

func object(b []byte) wire.Object {
	if !validText(b) {
		return nil
	}
	d, _ := wire.Parse(b)
	return d
}

func readJSON(path string) wire.Object {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return object(b)
}

// Integers must be JSON numbers without a fraction or exponent.
func integer(v any) (string, bool) {
	n, ok := v.(json.Number)
	return n.String(), ok && !strings.ContainsAny(n.String(), ".eE")
}

// Use the shortest round-tripping decimal. Integral readings retain their decimal point.
func decimal(f float64) json.Number {
	if a := math.Abs(f); a >= 1e16 || a != 0 && a < 1e-4 {
		return json.Number(strconv.FormatFloat(f, 'e', -1, 64))
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if f == math.Trunc(f) {
		s += ".0"
	}
	return json.Number(s)
}

// Reports are compact. Local files have one space after each separator.
func encode(v any, spaced bool) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil
	}
	src := b.Bytes()[:b.Len()-1]
	var dst []byte
	start := 0
	quoted := false
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c >= 0x7f:
			dst = append(dst, src[start:i]...)
			r, n := utf8.DecodeRune(src[i:])
			if r > 0xffff {
				hi, lo := utf16.EncodeRune(r)
				dst = escape(dst, hi)
				r = lo
			}
			dst = escape(dst, r)
			i += n - 1
			start = i + 1
		case !spaced:
		case c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == ':'):
			dst = append(dst, src[start:i+1]...)
			dst = append(dst, ' ')
			start = i + 1
		}
	}
	if dst == nil {
		return src
	}
	return append(dst, src[start:]...)
}

func escape(b []byte, r rune) []byte {
	const hex = "0123456789abcdef"
	return append(b, '\\', 'u', hex[r>>12], hex[r>>8&15], hex[r>>4&15], hex[r&15])
}
