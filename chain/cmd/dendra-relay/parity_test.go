package main

import "testing"

func TestAuditZeroRetention(t *testing.T) {
	for _, raw := range []string{"0", "0.0", "1", " 42 "} {
		c := loadConfig(mapGetter{"DENDRA_RELAY_RETENTION": raw}.Get, ".")
		if c.retention != retentionFloor {
			t.Fatalf("explicit %s: got %.0f seconds, want %.0f", raw, c.retention, retentionFloor)
		}
	}
	if got := loadConfig(mapGetter{}.Get, ".").retention; got != retentionDefault {
		t.Fatalf("unset retention: %.0f", got)
	}
}
