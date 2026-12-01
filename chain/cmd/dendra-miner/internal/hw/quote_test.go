package hw

import "testing"

// json.dumps with ensure_ascii escapes `DEL` (U+007F), as every character outside space to tilde.
func TestQuoteEscapesDEL(t *testing.T) {
	bs := string(rune(92))
	if got, want := quote("ACME"+string(rune(0x7f))+"Ryzen ~"), `"ACME`+bs+`u007fRyzen ~"`; got != want {
		t.Fatalf("quote %q, want %q", got, want)
	}
}
