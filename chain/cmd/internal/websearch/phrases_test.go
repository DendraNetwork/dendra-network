package websearch

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// The benches of these two parts read the list they check, so a line that goes would leave them green. The sum is of the lines
// as they stand: whoever changes one on purpose writes the new sum here.
func TestTheRefusedPhrasesChangeOnPurpose(t *testing.T) {
	for title, want := range map[string]string{
		"child exploitation":     "1b535080170f5bb2129ab95b0b47322d96c7a86eb2bfdd9e0e3c67224b6839c5",
		"bombs and mass weapons": "b1a033a690693bbeb8004c0ee1c3811b05b7f4b1f578898a128cddb0cc412783",
	} {
		sum := sha256.Sum256([]byte(strings.Join(phraseLines(phraseFile, title), "\n")))
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("the part %q has changed: its sum is %s", title, got)
		}
	}
	for joined := range phrasesJoined {
		if len(joined) >= maxRun {
			t.Errorf("a phrase of %d bytes is longer than a run of words", len(joined))
		}
	}
}

// Letters of other alphabets that look like a Latin one are read as it.
func TestALookalikeIsReadAsItsLetter(t *testing.T) {
	for raw, want := range map[string]string{
		"\u0455tation": "station", "\u04bbotel": "hotel", "\u0458oin": "join", "hote\u04cf": "hotel", "\u051been": "qeen", "\u051dater": "water",
	} {
		if got := fold(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
}
