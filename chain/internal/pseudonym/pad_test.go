package pseudonym

import (
	"bytes"
	"testing"
	"unicode/utf8"
)

// mustPad is Pad for a payload the header can always name.
func mustPad(t *testing.T, payload []byte) []byte {
	t.Helper()
	frame, err := Pad(payload)
	if err != nil {
		t.Fatalf("Pad of %d bytes: %v", len(payload), err)
	}
	return frame
}

// The length field is four bytes: a payload it cannot name is refused, never written as its low four bytes
// (a frame of 4 GiB and one byte would otherwise announce a payload of one byte).
func TestFrameLengthRefusesWhatFourBytesCannotName(t *testing.T) {
	if n, err := frameLength(1<<32 - 1); err != nil || n != 1<<32-1 {
		t.Errorf("the largest length: %d %v", n, err)
	}
	for _, n := range []int64{1 << 32, 1<<32 + 1, -1} {
		if got, err := frameLength(n); err == nil {
			t.Errorf("frameLength(%d) = %d, accepted", n, got)
		}
	}
}

func TestStepLadder(t *testing.T) {
	for _, c := range []struct{ n, want int }{
		{0, 1 << 10}, {1, 1 << 10}, {1 << 10, 1 << 10}, {1<<10 + 1, 2 << 10},
		{3000, 4 << 10}, {1 << 20, 1 << 20}, {1<<20 + 1, 2 << 20}, {5<<20 - 1, 5 << 20}, {5 << 20, 5 << 20},
	} {
		if got := Step(c.n); got != c.want {
			t.Errorf("Step(%d) = %d, want %d", c.n, got, c.want)
		}
	}
}

// The point of the padding: two prompts of very different lengths in the same step give frames of
// the same length, and a length is never revealed within a step.
func TestPadHidesLengthWithinAStep(t *testing.T) {
	a, b := mustPad(t, []byte("hi")), mustPad(t, bytes.Repeat([]byte("x"), 900))
	if len(a) != len(b) || len(a) != 1<<10 {
		t.Fatalf("lengths %d and %d, want both %d", len(a), len(b), 1<<10)
	}
	c := mustPad(t, bytes.Repeat([]byte("x"), 1100))
	if len(c) != 2<<10 {
		t.Fatalf("1100 bytes give %d, want %d", len(c), 2<<10)
	}
}

// The header counts: a payload that fills the step minus the header fits, one more byte does not.
func TestPadStepEdge(t *testing.T) {
	if n := len(mustPad(t, make([]byte, 1<<10-HeaderLen))); n != 1<<10 {
		t.Errorf("exact fit: %d", n)
	}
	if n := len(mustPad(t, make([]byte, 1<<10-HeaderLen+1))); n != 2<<10 {
		t.Errorf("one byte over: %d", n)
	}
}

func TestPadRoundTrip(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("a"), []byte("hello, 世界"), bytes.Repeat([]byte("z"), 5000), make([]byte, 1<<20)} {
		got, err := Unpad(mustPad(t, payload))
		if err != nil || !bytes.Equal(got, payload) {
			t.Errorf("round trip of %d bytes: %v", len(payload), err)
		}
	}
}

// A legacy unpadded plaintext comes back unchanged: text never opens with the magic, because the
// magic is not valid UTF-8.
func TestUnpadLeavesLegacyTextAlone(t *testing.T) {
	if utf8.Valid(frameMagic[:]) {
		t.Fatal("the magic is valid UTF-8: a prompt could open with it")
	}
	for _, s := range []string{"", "x", "hello", "\xd7"[:0], "Good morning", "ׁ hebrew letter with the lead byte d7"} {
		got, err := Unpad([]byte(s))
		if err != nil || string(got) != s {
			t.Errorf("%q: %q %v", s, got, err)
		}
	}
}

func TestUnpadRefusesMalformedFrames(t *testing.T) {
	good := mustPad(t, []byte("payload"))
	overrun := append([]byte(nil), good...)
	overrun[2], overrun[3], overrun[4], overrun[5] = 0xFF, 0xFF, 0xFF, 0xFF
	dirty := append([]byte(nil), good...)
	dirty[len(dirty)-1] = 1
	offStep := append([]byte(nil), good[:1000]...)
	for name, f := range map[string][]byte{
		"length overruns the frame": overrun,
		"non-zero padding":          dirty,
		"size off the ladder":       offStep,
		"magic only":                {0xD7, 0x01},
		"truncated header":          {0xD7, 0x01, 0, 0},
	} {
		if _, err := Unpad(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
