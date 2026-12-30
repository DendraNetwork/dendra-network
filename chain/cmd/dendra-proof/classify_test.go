package main

import (
	"strings"
	"testing"
)

// The states the chain writes, then states no code writes that a reader could still meet. The answer that integrators copy
// reads the same states: dendra/onchain-staging/dendra_verify_snippet_guard.py.
func TestClassifyEveryState(t *testing.T) {
	for state, want := range map[string]string{
		"open":                          "",
		"open+paid+optimistic":          "",
		"open+paid+optimistic+disputed": "audit_pending",
		"open+paid+optimistic+disputed+resolved+clawed+quorum":       "resolved_by_quorum",
		"open+paid+optimistic+disputed+resolved+vindicated+quorum":   "resolved_by_quorum",
		"open+paid+optimistic+disputed+resolved+adjudicated":         "resolved_by_adjudication",
		"open+paid+optimistic+disputed+resolved+unwound":             "resolved_unwound",
		"open+paid+optimistic+disputed+resolved":                     "resolved_unmarked",
		"open+paid+optimistic+resolved+unwound":                      "undisputed_unwound",
		"open+paid+optimistic+resolved+clawed":                       "",
		"open+paid+optimistic+disputed+resolved+noquorum":            "resolved_no_quorum",
		"open+paid+optimistic+disputed+resolved+vindicated+noquorum": "resolved_no_quorum",
		"open+paid+optimistic+disputed+resolved+clawed+noquorum":     "resolved_no_quorum",
	} {
		if got := classify(strings.Split(state, "+")); got != want {
			t.Errorf("%s: class %q, want %q", state, got, want)
		}
	}
}
