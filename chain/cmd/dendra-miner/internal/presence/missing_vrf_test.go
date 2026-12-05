package presence

import (
	"strings"
	"testing"
	"time"
)

func TestMissingVRFKeyIsReported(t *testing.T) {
	var lines []string
	var note map[string]any
	p := &Prover{ID: "bench", Log: func(line string) { lines = append(lines, line) }, Note: func(_ string, fields map[string]any) { note = fields }}
	for range 2 {
		p.Pass(time.Now(), true, nil)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "VRF key") || note["why"] != "no VRF key is open" {
		t.Fatalf("missing VRF diagnostics = %q, %v", lines, note)
	}
}
