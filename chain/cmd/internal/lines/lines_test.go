package lines

import (
	"slices"
	"testing"
)

func TestMixedLineEndings(t *testing.T) {
	got := slices.Collect(Nonempty("\na\r\nb\rc\v\fd\x1ce\x1df\x1eg\u0085h\u2028i\u2029j\n"))
	if !slices.Equal(got, []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}) {
		t.Fatalf("lines = %q", got)
	}
}
