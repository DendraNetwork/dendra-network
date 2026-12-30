package hw

import "testing"

func TestHardwareDetailBytes(t *testing.T) {
	d := Detail{At: 7, Machine: "a&b", Host: Host{CPUModel: "A\x7f\b\f\U00010400"}}
	const want = `{"schema":1,"at":7,"machine":"a&b","host":{"cpu_model":"A\u007f\b\f\ud801\udc00","cores_total":null,"cores_allocated":null,"ram_total_mb":null,"ram_allocated_mb":null,"ram_used_mb":null,"cpu_used_pct":null,"disk_free_mb":null,"kind":"","host_kind":""},"cards_state":"","cards_reason":"","cards":[]}`
	if got := string(d.JSON()); got != want {
		t.Errorf("hardware detail = %s", got)
	}
}
