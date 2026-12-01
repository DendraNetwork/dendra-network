package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSelftestVectors(t *testing.T) {
	var out bytes.Buffer
	if c := selftest(&out, nil, checkVector); c != codeOK {
		t.Fatalf("selftest on the real verifier: %d\n%s", c, out.String())
	}
	// A verifier that accepts every release: each vector that must be refused is named as failing.
	var bad bytes.Buffer
	if c := selftest(&bad, nil, func([]byte, string, string, []byte, revocationSet, int64, int64, int64, int64) string { return "" }); c != codeRefused {
		t.Fatalf("selftest on an accept-all verifier: %d", c)
	}
	for _, name := range []string{"key outside the file", "a byte changed", "ecdsa key", "option other than namespaces=", "a revoked tag", "a higher epoch", "names an ecdsa key", "signed only by a revoked key"} {
		if !strings.Contains(bad.String(), name) || !strings.Contains(bad.String(), "FAIL") {
			t.Errorf("the accept-all verifier is not caught on %q:\n%s", name, bad.String())
		}
	}
	lines := strings.Count(bad.String(), "FAIL vector")
	if lines != 8 {
		t.Errorf("an accept-all verifier fails %d vectors, want 8:\n%s", lines, bad.String())
	}
}
