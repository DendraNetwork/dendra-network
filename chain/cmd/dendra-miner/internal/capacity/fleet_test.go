package capacity

import (
	"encoding/json"
	"testing"
)

func TestFleetSlot(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n","gpu_count":1}`)
	for _, label := range []string{"g0", "g2", "g02", "g", "g64", "two", ""} {
		env := map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity", "DENDRA_CARD_LABEL": label}
		posted := 0
		d := deps(t, &posted)
		var body map[string]any
		d.Post = func(_ string, b []byte, _ map[string]string) (int, string, string) {
			posted++
			if err := json.Unmarshal(b, &body); err != nil {
				t.Fatal(err)
			}
			return 200, "", "{}"
		}
		r := OneRound("dm1x", dir, env, d)
		if label == "g0" || label == "g2" {
			if posted != 1 || body["slot"] != label[1:] || (body["host_share"] == "secondary") != (label == "g2") {
				t.Errorf("%q: %v %v", label, r, body)
			}
		} else if posted != 0 || r.Outcome() != BadSlot {
			t.Errorf("%q posted: %v", label, r)
		}
	}
}
