//go:build linux

package minerapp

import (
	"strconv"
	"strings"
	"testing"
)

func TestSplitRefundLookups(t *testing.T) {
	const addr = "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0"
	var calls int
	query := func(args ...string) map[string]any {
		calls++
		if args[0] != "jobs" || args[1] != "get-job" || args[2] != strconv.Itoa(calls) {
			t.Fatalf("unexpected lookup %v", args)
		}
		job := map[string]any{"job_id": args[2], "client": addr, "miner_id": "m"}
		return map[string]any{"job": job}
	}
	var events []payEvent
	for n := 1; n <= 13; n++ {
		e := payEvent{"audit_retention_unwound", map[string]string{"job_id": strconv.Itoa(n), "refunded": "500000"}}
		events = append(events, e, e)
	}
	var g group
	summary := addPayments(&g, events[:24], true, "m", addr, addr, query)
	if calls != 12 || summary.Fields[3] != (field{"Returned to clients", "12 DNDR"}) {
		t.Fatal(calls, summary)
	}
	calls = 0
	summary = addPayments(&g, events, true, "m", addr, addr, query)
	if calls != 12 || summary.Fields[3] != (field{"Returned to clients", "Not read"}) {
		t.Fatal(calls, summary)
	}
}

func TestSplitHistoricalEarnings(t *testing.T) {
	s := rig(t)
	for _, tc := range []struct{ height, label, value string }{
		{"", "Payment destination", payee},
		{"048", "Payment destination at this block", payee},
		{"49", "Payment destination at this block", "Not read"},
	} {
		r := exchange(s, "GET", "/?slot=1&view=earnings&height="+tc.height, "", "", "", nil)
		if !strings.Contains(r.Body.String(), tc.label+"</dt><dd>"+tc.value+"</dd>") {
			t.Fatalf("height %q lacks %s for %s", tc.height, tc.value, tc.label)
		}
		if tc.height != "" && strings.Contains(r.Body.String(), "Change payment destination") {
			t.Fatal("historical view offers a payout change")
		}
	}
}
