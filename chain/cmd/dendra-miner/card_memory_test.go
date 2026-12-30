package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardMemoryStatus(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("version", "12")
	write("status", `{"schema":1,"blocks":{}}`)
	t.Setenv("DENDRA_KIT_VERSION_FILE", filepath.Join(dir, "version"))
	t.Setenv("DENDRA_MEMTEST_DIR", dir)
	for _, tc := range []struct {
		state string
		first int
		kit   int
		want  string
	}{
		{"failed", 0, 12, ""}, {"failed", 1699999999, 12, "warranty"}, {"passed", 1699999999, 12, "passed on retry"}, {"failed", 1699999999, 11, ""},
	} {
		write("result.json", fmt.Sprintf(`{"kit_version":%d,"at":1700000000,"results":{"%s":{"state":%q,"bytes_tested":123456,"first_failure_at":%d,"tested_at":1700000000,"index":3}}}`, tc.kit, strings.Repeat("a", 64), tc.state, tc.first))
		for _, flag := range [][]string{nil, {"--json"}} {
			out := captureMinerStdout(t, statusCLI, append([]string{"--file", filepath.Join(dir, "status")}, flag...))
			if tc.want == "warranty" {
				for _, part := range []string{"Card 3", "123456 bytes", "cooling", "overclock", "another slot", "warranty"} {
					if !strings.Contains(out, part) {
						t.Fatalf("missing %s in %s", part, out)
					}
				}
			} else if strings.Contains(out, "warranty") || !strings.Contains(out, tc.want) {
				t.Fatal(out)
			}
		}
	}
}
