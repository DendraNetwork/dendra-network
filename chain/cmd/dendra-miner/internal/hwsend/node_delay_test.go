package hwsend

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNodeDelayInSignedRound(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "progress")
	if err := os.WriteFile(path, fmt.Appendf(nil, `{"at":%d,"lag_blocks":"300000","age_seconds":"301","eta_seconds":"67"}`, now.Unix()), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ on, reason, want string }{{"false", "disk", "disk"}, {"false", "/private/path", "?"}, {"true", "", ""}} {
		env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: t.TempDir(), "DENDRA_NODE_ENABLED": tc.on, "DENDRA_NODE_WHY": tc.reason, "DENDRA_NODE_PROGRESS": path}
		f := fake{healthCode: 200, health: mark, status: status(`"42"`, "false"), postCode: 200}
		res := OneRound("dm1abc", keydir(t, ""), env, f.deps(now))
		var body struct {
			Why     string `json:"node_why"`
			Network map[string]any
		}
		if res.Outcome() != Sent || len(f.signed) != 1 || len(f.posted) != 1 || json.Unmarshal(f.posted[0], &body) != nil || body.Why != tc.want {
			t.Fatalf("reason %q, got %q", tc.reason, f.posted)
		}
		if tc.on == "true" && (body.Network["node_lag_blocks"] != 300000.0 || body.Network["node_age_seconds"] != 301.0 || body.Network["node_eta_seconds"] != 67.0) {
			t.Fatalf("missing delay: %q", f.posted)
		}
	}
}
