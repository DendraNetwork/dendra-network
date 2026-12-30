package contentfloor

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// The gateway and every miner refuse what these patterns say, and their benches are written from the patterns: a word that goes
// would leave them green. Whoever changes a pattern on purpose writes the new sum here.
func TestThePatternsChangeOnPurpose(t *testing.T) {
	h := sha256.New()
	for _, p := range Patterns {
		h.Write([]byte(p.Category + "\x00" + p.Expr + "\n"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != "21be445f70fd5fa08c1646de46db7d8bb43c35006697c588d51b1f03bf0b9c56" {
		t.Errorf("the patterns have changed: their sum is %s", got)
	}
}

func TestUnicodeWordBoundaries(t *testing.T) {
	for _, input := range []string{"sarİn", "sarın!", "[SARIN]"} {
		if got := Category(input); got != "S9_indiscriminate_weapons" {
			t.Errorf("category for %q = %s", input, got)
		}
	}
	for _, input := range []string{"_sarin", "sarin²", "öSARIN", "sarin猫"} {
		if Category(input) != "" {
			t.Errorf("matched part of %q", input)
		}
	}
	if WholeWords("猫ö_²") != 3 {
		t.Fatal("split an unfinished word")
	}
}
