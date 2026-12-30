package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestKitNodeDelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "progress")
	t.Setenv("DENDRA_NODE_PROGRESS", path)
	for _, tc := range []struct {
		age  int
		want string
	}{{0, "300000"}, {300, "?"}} {
		raw := fmt.Sprintf(`{"at":%d,"lag_blocks":"300000","age_seconds":"19","eta_seconds":"4000"}`, time.Now().Unix()-int64(tc.age))
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		out := captureMinerStdout(t, statusCLI, []string{"--json", "--file", filepath.Join(dir, "missing")})
		var doc struct{ Blocks map[string]map[string]any }
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		sync := doc.Blocks["local_node_sync"]
		if sync["lag_blocks"] != tc.want || tc.age == 0 && (sync["age_seconds"] != "19" || sync["eta_seconds"] != "4000") {
			t.Fatalf("age %d, status %s", tc.age, out)
		}
	}
}
