// Package lines reads kit files and command output with mixed line endings.
package lines

import (
	"iter"
	"strings"
)

// Nonempty skips blank records, including the gap between a carriage return and a newline.
func Nonempty(s string) iter.Seq[string] {
	return strings.FieldsFuncSeq(s, func(r rune) bool {
		return strings.ContainsRune("\n\r\v\f\x1c\x1d\x1e\u0085\u2028\u2029", r)
	})
}
