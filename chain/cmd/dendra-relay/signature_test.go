package main

// The relay must recognize all six signed headers and reject incomplete sets.

import (
	"strings"
	"testing"
)

func TestSignedHeaderSetIsComplete(t *testing.T) {
	// A duplicate name could silently drop a signed field.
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
	// The address is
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
