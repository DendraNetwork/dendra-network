//go:build linux

package minerapp

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDumpPagesForTheBrowserCheck writes the rendered pages and the two assets under DENDRA_PAGES_DIR, for the
// six-width browser check run from outside the repository. It does nothing when the variable is unset.
func TestDumpPagesForTheBrowserCheck(t *testing.T) {
	dir := os.Getenv("DENDRA_PAGES_DIR")
	if dir == "" {
		t.Skip("DENDRA_PAGES_DIR is not set")
	}
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, view := range []string{"status", "earnings", "logs", "updates", "stake"} {
		write(view+".html", exchange(s, "GET", "/?slot=1&view="+view, "", "", "", nil).Body.String())
	}
	putStake(t, s, owner, false, "0", "0")
	write("stake-owner.html", exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String())
	for _, name := range []string{"app.css", "app.js"} {
		write(name, exchange(s, "GET", "/"+name, "", "", "", nil).Body.String())
	}
}
