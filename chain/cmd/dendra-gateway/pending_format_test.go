package main

import (
	"encoding/json"
	"testing"
)

// Only a record with neither nonce field is a v1.0.5 journal. A record that names
// NonceRequired, even as false, was written after v1.0.5, so its answer must still pass the
// prompt nonce check instead of the v1.0.5 route.
func TestPendingFormatDetection(t *testing.T) {
	for _, tc := range []struct {
		record string
		v105   bool
	}{
		{`{"Job":"j"}`, true},
		{`{"Job":"j","PromptNonce":null}`, false},
		{`{"Job":"j","NonceRequired":false}`, false},
		{`{"Job":"j","NonceRequired":null}`, false},
		{`{"Job":"j","NonceRequired":true}`, false},
		{`{"Job":"j","PromptNonce":"AQEBAQEBAQEBAQEB"}`, false},
	} {
		var p pendingResult
		if err := json.Unmarshal([]byte(tc.record), &p); err != nil {
			t.Fatalf("%s: %v", tc.record, err)
		}
		if p.fromV105 != tc.v105 {
			t.Fatalf("%s: read as v1.0.5 = %v, want %v", tc.record, p.fromV105, tc.v105)
		}
		if p.submission().fromV105 != tc.v105 {
			t.Fatalf("%s: the submission lost the record format", tc.record)
		}
	}
}
