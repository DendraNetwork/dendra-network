package main

// Translated from tests/test_relay_signature.py, the parts that bind the relay side. The writer
// module of the reference produces the headers by calling the signing binary; the binary and the
// key live on the miner, outside this command, so the producer cases are not translated and the
// honest-write verification they measure is held by carrier_test.go against the same wire shape.
// What the relay owns is the field set: six headers, named once, each load-bearing.

import (
	"strings"
	"testing"
)

func TestSignedHeaderSetIsComplete(t *testing.T) {
	// tests/test_relay_signature.py::test_every_header_the_relay_needs_is_produced and
	// test_an_unsigned_deposit_is_impossible_to_confuse_with_a_signed_one: producer and consumer
	// agree on the exact field set, six names, no duplicate that would silently drop a field.
	if len(signedHeaders) != 6 {
		t.Fatalf("the relay needs six headers, has %d", len(signedHeaders))
	}
	seen := map[string]bool{}
	for _, h := range signedHeaders {
		if seen[h] {
			t.Fatalf("a duplicated header name would silently drop a field: %s", h)
		}
		seen[h] = true
	}
	for _, want := range []string{headerMiner, headerHeight, headerPubkey, headerSig, headerAcct, headerSeq} {
		if !seen[want] {
			t.Fatalf("the header %s is missing from the set", want)
		}
	}
}

func TestTheAddressIsNotTransported(t *testing.T) {
	// tests/test_relay_signature.py::test_the_address_is_not_transported: the address is
	// recomputed from the key. The headers of an honest write carry no address field and no
	// address value anywhere: a value that can be recomputed is not a value to carry.
	k := newTestKey(t)
	body := []byte(`{"result":"ok"}`)
	headers := k.signCanonical(t, "res", "j1__dm1abc", body, "dm1abc", 77, "10", "160")
	for name, values := range headers {
		if strings.EqualFold(name, "X-Dendra-Address") {
			t.Fatalf("an address header would be a second place to lie")
		}
		for _, v := range values {
			if strings.Contains(v, k.address) {
				t.Fatalf("the header %s carries the address", name)
			}
		}
	}
}
