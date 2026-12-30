package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryJoin(t *testing.T) {
	dir := t.TempDir()
	version := filepath.Join(dir, "version")
	if err := os.WriteFile(version, []byte("12"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_MEMTEST_DIR", dir)
	t.Setenv("DENDRA_KIT_VERSION_FILE", version)
	now := time.Now().UTC()
	tested := time.Date(now.Year(), now.Month(), now.Day()-1, 12, 0, 0, 0, time.UTC).Unix()
	for _, tc := range []struct {
		state string
		first int64
		want  string
	}{
		{"failed", 0, ""}, {"failed", tested - 60, "failed"}, {"passed", tested - 60, "passed"}, {"not_read", tested - 60, ""},
	} {
		body := fmt.Sprintf(`{"kit_version":12,"at":%d,"results":{"%s":{"state":%q,"bytes_tested":1234,"tested_at":%d,"first_failure_at":%d}}}`, now.Unix(), strings.Repeat("a", 64), tc.state, tested, tc.first)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		result := captureMinerStdout(t, statusCLI, []string{"--file", filepath.Join(dir, "absent"), "--json"})
		var doc struct {
			Blocks map[string]struct {
				State   string
				At      int64 `json:"tested_at"`
				Message string
			}
		}
		if err := json.Unmarshal([]byte(result), &doc); err != nil {
			t.Fatal(err)
		}
		notice := doc.Blocks["card_memory"]
		if notice.State != tc.want || tc.want != "" && (notice.At != tested || !strings.Contains(notice.Message, "1234")) {
			t.Errorf("%s: %+v", tc.want, notice)
		}
		monitor := captureMinerStdout(t, monitorCLI, nil)
		if strings.Contains(monitor, "1234") != (tc.want != "") {
			t.Errorf("monitor mismatch for %q", tc.want)
		}
	}
}
