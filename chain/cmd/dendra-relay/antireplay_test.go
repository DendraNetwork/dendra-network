package main

// Translated from test_relay_antireplay.py: the central property, then the known blind spot.
// (1) a captured message re-submitted is refused with no chain head; (2) same writer, same height,
// different messages (the case that justifies >=); (3) the high-water is per key; (4) the window
// falls away when degraded; (5) a refusal consumes nothing; (6) digest retention; (7) malformed
// input is a named refusal; (8) inconsistent construction; (9) the regime is observable;
// (10) provenance of the height.

import (
	"crypto/sha256"
	"strconv"
	"strings"
	"testing"
)

// antireplayClock is the injected clock of the suite.
type antireplayClock struct{ t float64 }

func newAntireplayClock() *antireplayClock { return &antireplayClock{t: 1000.0} }

func (c *antireplayClock) now() float64 { return c.t }

func (c *antireplayClock) advance(d float64) { c.t += d }

// digOf is the digest helper of the suite.
func digOf(x string) []byte {
	sum := sha256.Sum256([]byte(x))
	return sum[:]
}

// sealedOf builds a sealed height the way production does: read back out of a real canonical
// message, never typed by hand. The shortcut SealedHeight(n) would compile and test the wrong
// path, since building a height without a message is what the rule forbids.
func sealedOf(t *testing.T, n uint64) SealedHeight {
	t.Helper()
	message, err := canonicalMessage("k", "key", []byte("body"), "m1", n)
	if err != nil {
		t.Fatal(err)
	}
	h, err := sealHeight(message)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

var (
	k1 = append([]byte{0x02}, bytesOf(0x11, 32)...)
	k2 = append([]byte{0x02}, bytesOf(0x22, 32)...)
)

func bytesOf(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func headOf(h uint64) *uint64 { return &h }

func TestReplayRefusedWithoutChain(t *testing.T) {
	// test_relay_antireplay.py (1).
	h := newAntireplayClock()
	a, err := newAntireplay(h.now, 600, 200)
	if err != nil {
		t.Fatal(err)
	}
	v1 := a.verify(k1, sealedOf(t, 100), digOf("m1"), nil)
	if !v1.accepted || v1.regime != regimeDegraded {
		t.Fatalf("first deposit: accepted=%v regime=%s", v1.accepted, v1.regime)
	}
	v2 := a.verify(k1, sealedOf(t, 100), digOf("m1"), nil)
	if v2.accepted || v2.reason != reasonReplay {
		t.Fatalf("the exact replay was not refused with the replay reason: %+v", v2)
	}
	v3 := a.verify(k1, sealedOf(t, 99), digOf("m1"), nil)
	if v3.accepted {
		t.Fatalf("the replay at a lower height was accepted")
	}
}

func TestSameHeightDifferentMessages(t *testing.T) {
	// test_relay_antireplay.py (2): five distinct messages at one height, then the refusals.
	b, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	for i := 0; i < 5; i++ {
		if v := b.verify(k1, sealedOf(t, 500), digOf("reveal"+strconv.Itoa(i)), nil); !v.accepted {
			t.Fatalf("message %d at height 500 refused: %s", i, v.reason)
		}
	}
	if b.acceptedDegraded != 5 {
		t.Fatalf("the high-water blocked later messages at the same height: degraded=%d", b.acceptedDegraded)
	}
	if v := b.verify(k1, sealedOf(t, 500), digOf("reveal2"), nil); v.accepted {
		t.Fatalf("replaying the third was accepted")
	}
	if v := b.verify(k1, sealedOf(t, 499), digOf("fresh"), nil); v.reason != reasonHeightRegression {
		t.Fatalf("going back to 499: %s, want HEIGHT_REGRESSION", v.reason)
	}
}

func TestHighWaterIsPerKey(t *testing.T) {
	// test_relay_antireplay.py (3).
	c, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	if v := c.verify(k1, sealedOf(t, 1000), digOf("a"), nil); !v.accepted {
		t.Fatalf("K1 at 1000 refused")
	}
	if v := c.verify(k2, sealedOf(t, 10), digOf("b"), nil); !v.accepted {
		t.Fatalf("K2 at 10 refused: K1's high-water does not concern it")
	}
	if v := c.verify(k1, sealedOf(t, 10), digOf("c"), nil); v.reason != reasonHeightRegression {
		t.Fatalf("K1 at 10: %s", v.reason)
	}
}

func TestNominalVersusDegraded(t *testing.T) {
	// test_relay_antireplay.py (4): the window, and only the window, depends on the head.
	d, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	vn := d.verify(k1, sealedOf(t, 1000), digOf("x"), headOf(1000))
	if !vn.accepted || vn.regime != regimeNominal {
		t.Fatalf("inside the window: %+v", vn)
	}
	if v := d.verify(k1, sealedOf(t, 1001), digOf("y"), headOf(5000)); v.reason != reasonTooOld {
		t.Fatalf("too old: %s", v.reason)
	}
	if v := d.verify(k1, sealedOf(t, 9000), digOf("z"), headOf(1000)); v.reason != reasonTooFarAhead {
		t.Fatalf("too far ahead: %s", v.reason)
	}
	vd := d.verify(k1, sealedOf(t, 9000), digOf("z"), nil)
	if !vd.accepted || vd.regime != regimeDegraded {
		t.Fatalf("the same write with an unknown head must pass degraded: %+v", vd)
	}
	if v := d.verify(k1, sealedOf(t, 9000), digOf("z"), nil); v.accepted {
		t.Fatalf("its replay stayed accepted")
	}
}

func TestRefusalConsumesNothing(t *testing.T) {
	// test_relay_antireplay.py (5).
	e, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	e.verify(k1, sealedOf(t, 100), digOf("p"), headOf(100))
	e.verify(k1, sealedOf(t, 9999), digOf("q"), headOf(100)) // refused: too far ahead
	if v := e.verify(k1, sealedOf(t, 101), digOf("r"), headOf(100)); !v.accepted {
		t.Fatalf("after a TOO_FAR_AHEAD refusal, a normal write was refused")
	}
	if v := e.verify(k1, sealedOf(t, 102), digOf("s"), headOf(100)); !v.accepted {
		t.Fatalf("the high-water jumped to 9999")
	}
}

func TestDigestRetention(t *testing.T) {
	// test_relay_antireplay.py (6): the retention must equal the store's.
	hh := newAntireplayClock()
	f, _ := newAntireplay(hh.now, 600, 200)
	f.verify(k1, sealedOf(t, 100), digOf("old"), nil)
	hh.advance(601)
	if v := f.verify(k2, sealedOf(t, 100), digOf("old"), nil); !v.accepted {
		t.Fatalf("past the retention, the digest was not forgotten")
	}
	if v := f.verify(k1, sealedOf(t, 99), digOf("after"), nil); v.reason != reasonHeightRegression {
		t.Fatalf("K1's high-water was forgotten: %s", v.reason)
	}
}

func TestAntireplayMalformedInput(t *testing.T) {
	// test_relay_antireplay.py (7): a named refusal, never an exception. The bare-height and
	// boolean cases of the suite cannot be typed here: provenance is the SealedHeight type itself.
	g, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	if v := g.verify(nil, sealedOf(t, 1), digOf("a"), nil); v.reason != reasonMalformedReplay {
		t.Fatalf("empty key: %s", v.reason)
	}
	if v := g.verify(k1, sealedOf(t, 1), bytesOf(0, 31), nil); v.reason != reasonMalformedReplay {
		t.Fatalf("31-byte digest: %s", v.reason)
	}
	if reasonUnsealedHeight == reasonMalformedReplay {
		t.Fatalf("a provenance reason and a shape reason share one word")
	}
}

func TestAntireplayConstruction(t *testing.T) {
	// test_relay_antireplay.py (8): inconsistent construction is refused.
	if _, err := newAntireplay(newAntireplayClock().now, 0, 200); err == nil {
		t.Fatalf("zero retention accepted")
	}
	if _, err := newAntireplay(newAntireplayClock().now, 600, 0); err == nil {
		t.Fatalf("zero window accepted")
	}
	if _, err := newAntireplay(newAntireplayClock().now, 600, -1); err == nil {
		t.Fatalf("negative window accepted")
	}
}

func TestRegimeIsObservable(t *testing.T) {
	// test_relay_antireplay.py (9): the regime is returned and counted.
	z, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	z.verify(k1, sealedOf(t, 100), digOf("n1"), headOf(100))
	z.verify(k1, sealedOf(t, 101), digOf("n2"), headOf(100))
	z.verify(k2, sealedOf(t, 100), digOf("d1"), nil)
	z.verify(k2, sealedOf(t, 100), digOf("d1"), nil) // replay
	if z.acceptedNominal != 2 || z.acceptedDegraded != 1 {
		t.Fatalf("counters: nominal=%d degraded=%d", z.acceptedNominal, z.acceptedDegraded)
	}
	if z.refusals[reasonReplay] != 1 {
		t.Fatalf("refusals: %v", z.refusals)
	}
	r := z.summary()
	for _, part := range []string{"nominal=", "degraded=", "writers=", "refusals["} {
		if !strings.Contains(r, part) {
			t.Fatalf("summary line is missing %q: %s", part, r)
		}
	}
}

func TestSealingRereadsTheHeight(t *testing.T) {
	// test_relay_antireplay.py (10b): sealing reads the height from the bytes; the caller's belief
	// enters nowhere. The bare-int and string cases of the suite are the compile-time guard here:
	// a value that did not go through sealHeight cannot reach verify.
	message, err := canonicalMessage("req", "job7__m1", []byte("charge"), "m1", 4242)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := sealHeight(message)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(hs) != 4242 {
		t.Fatalf("sealed height %d, want 4242", uint64(hs))
	}
	message2, _ := canonicalMessage("req", "job7__m1", []byte("charge"), "m1", 7)
	h7, err := sealHeight(message2)
	if err != nil || uint64(h7) != 7 {
		t.Fatalf("a message carrying 7 must seal 7")
	}
	if _, err := sealHeight(message2[:len(message2)-3]); err == nil {
		t.Fatalf("a truncated message sealed a height")
	}
	// Honesty: the type can be forged with a conversion. It makes the mistake visible, never
	// impossible, and the guard still accepts it as the suite measures.
	w, _ := newAntireplay(newAntireplayClock().now, 600, 200)
	if v := w.verify(k1, SealedHeight(9), digOf("forge"), nil); !v.accepted {
		t.Fatalf("a hand-forged sealed height was refused")
	}
}
