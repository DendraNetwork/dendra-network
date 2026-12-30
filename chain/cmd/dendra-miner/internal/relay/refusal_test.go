package relay

import (
	"strings"
	"testing"
)

// The words of a reply are not trusted: a known reason selects the kit's own advice, and nothing else of it is shown.
func TestRefusalShowsNoWordOfTheReply(t *testing.T) {
	long := `{"why":"STALE_KIT","pad":"` + strings.Repeat("x", refusalLimit) + `"}`
	for _, tc := range []struct{ body, reason, advice string }{
		{`{"why":"STALE_KIT kit 3, floor 12"}`, "HTTP 403 (STALE_KIT).", "Update the kit"},
		{`{"why":"PAY http://elsewhere.example"}`, "HTTP 403.", "ask its operator"},
		{`{"error":"a current miner registration is required"}`, "HTTP 403 (UNKNOWN_MINER).", "Check registration"},
		{`{"why":"","error":"KEY_MISMATCH m1"}`, "HTTP 403 (KEY_MISMATCH).", "original key backup"},
		{`{"why":7}`, "HTTP 403.", "ask its operator"},
		{`not json`, "HTTP 403.", "ask its operator"},
		{"", "HTTP 403.", "ask its operator"},
		{long, "HTTP 403.", "ask its operator"},
	} {
		got := refusal("relay deposit", 403, []byte(tc.body)).Error()
		if !strings.HasPrefix(got, "relay deposit returned "+tc.reason) || !strings.Contains(got, tc.advice) {
			t.Errorf("%.60q: %s", tc.body, got)
		}
		for _, word := range []string{"elsewhere", "PAY", "floor 12", "m1"} {
			if strings.Contains(got, word) {
				t.Errorf("%.60q: %q comes from the reply: %s", tc.body, word, got)
			}
		}
	}
}
