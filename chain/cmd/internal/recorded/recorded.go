// Package recorded reads the node replies kept for the compatibility tests, as text that anyone can review.
package recorded

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// Read returns the replies of a file by name. A line `== name` opens a reply, which ends with one line feed that
// is not part of it. A carriage return is written <CR>.
func Read(t testing.TB, path string) fstest.MapFS {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replies := fstest.MapFS{}
	for _, part := range strings.Split("\n"+strings.TrimSuffix(string(raw), "\n"), "\n== ")[1:] {
		name, body, found := strings.Cut(part, "\n")
		if _, twice := replies[name]; !found || twice {
			t.Fatalf("%s holds an incomplete or repeated reply %q", path, name)
		}
		replies[name] = &fstest.MapFile{Data: []byte(strings.ReplaceAll(body, "<CR>", "\r"))}
	}
	if len(replies) == 0 {
		t.Fatalf("%s holds no reply", path)
	}
	return replies
}
