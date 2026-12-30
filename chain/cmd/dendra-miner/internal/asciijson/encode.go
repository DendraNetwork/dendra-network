// Package asciijson preserves the string encoding used in kit files and signed reports.
package asciijson

import (
	"encoding/json"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Quote leaves printable ASCII, including <, > and &, intact except for JSON delimiters.
func Quote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // A string written to a builder cannot fail.
	return ASCII(strings.TrimSuffix(b.String(), "\n"))
}

// ASCII escapes nonprintable text in encoded JSON without changing existing escapes or numbers.
func ASCII(raw string) string {
	var b strings.Builder
	const hex = "0123456789abcdef"
	unit := func(r rune) {
		b.WriteString(`\u`)
		b.WriteByte(hex[r>>12])
		b.WriteByte(hex[r>>8&15])
		b.WriteByte(hex[r>>4&15])
		b.WriteByte(hex[r&15])
	}
	start := 0
	for i := 0; i < len(raw); {
		if raw[i] < 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		b.WriteString(raw[start:i])
		if r > 0xffff {
			hi, lo := utf16.EncodeRune(r)
			unit(hi)
			unit(lo)
		} else {
			unit(r)
		}
		i += size
		start = i
	}
	if start == 0 {
		return raw
	}
	b.WriteString(raw[start:])
	return b.String()
}
