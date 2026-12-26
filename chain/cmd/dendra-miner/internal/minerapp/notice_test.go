//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoticePage(t *testing.T) {
	s := rig(t)
	dir := filepath.Join(s.install.root, "app-public")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	record := func(checked int, why, body string) string {
		reason, _ := json.Marshal(why)
		put(t, dir, "notice.json", fmt.Sprintf(`{"checked":%q,"error":%s,"body":%s}`, time.Now().UTC().AddDate(0, 0, checked).Format(time.RFC3339), reason, body))
		return exchange(s, "GET", "/", "", "", "", nil).Body.String()
	}
	if page := record(0, "", "null"); !strings.Contains(page, "No notice.") || strings.Contains(page, "Not read at") {
		t.Fatal("a site with nothing published is not an error")
	}
	if page := record(-3, "", "null"); !strings.Contains(page, "over two days ago") || strings.Contains(page, "No notice.") {
		t.Fatal("a stopped reader looks current")
	}
	if page := record(0, "bad\x1b[31m", "null"); !strings.Contains(page, "invalid characters") {
		t.Fatal("a control character reached the page")
	}
	stamp := func(days int) string { return time.Now().UTC().AddDate(0, 0, days).Format(time.RFC3339) }
	for _, c := range []struct {
		from, to        int
		text, why, want string
	}{
		{-1, 1, "Fixes are being deployed.", "", "Fixes are being deployed."},
		{-1, 1, "<b>data</b>", "", "&lt;b&gt;data&lt;/b&gt;"},
		{-1, 1, "", "", "No notice"},
		{-3, -2, "old bulletin", "", "No notice."},
		{1, 2, "old bulletin", "", "future"},
		{-1, 1, "still valid", "bad signature", "still valid"},
	} {
		put(t, dir, "notice.json", fmt.Sprintf(`{"checked":%q,"error":%q,"body":{"serial":1,"severity":"info","issued":%q,"expires":%q,"text":%q}}`, stamp(0), c.why, stamp(c.from), stamp(c.to), c.text))
		w := exchange(s, "GET", "/", "", "", "", nil)
		page := w.Body.String()
		if w.Code != 200 || !strings.Contains(page, c.want) || strings.Contains(page, "<b>data") || strings.Contains(page, "old bulletin") || !strings.Contains(page, c.why) {
			t.Fatalf("notice %q missing or unsafe (HTTP %d)", c.want, w.Code)
		}
	}
}

func TestNoticeForward(t *testing.T) {
	s := rig(t)
	input := `{"serial":8,"severity":"warning","text":"Fixes are being deployed."}`
	for _, url := range []string{"", "http://example.invalid", "https://127.0.0.1", "https://example.invalid/secret"} {
		put(t, s.access, "alerts.env", alertSetting+"="+url+"\n")
		calls := 0
		code := forwardNotice(s.install.root, strings.NewReader(input), func(_ context.Context, dest string, e alertEvent) error {
			calls++
			if dest != url || e.message() != "Fixes are being deployed." || e.ID != "dendra-notice-8" || e.State != "warning" {
				t.Fatal("wrong notice payload")
			}
			return nil
		})
		if url == "https://example.invalid/secret" {
			if code != 0 || calls != 1 {
				t.Fatal("delivery missing")
			}
		} else if calls != 0 || code != 3 {
			t.Fatal("unchecked destination")
		}
	}
}

func TestNoticeWithoutUpdateCron(t *testing.T) {
	s := rig(t)
	clone := t.TempDir()
	dir := filepath.Join(clone, "deploy", "mainnet-miner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, s.access, "kit-clone", clone)
	put(t, dir, "notice.py", "import pathlib, sys\npathlib.Path(sys.argv[1], 'visited').touch()\n")
	for _, auto := range []string{"1", "0"} {
		visited := filepath.Join(s.install.root, "visited")
		os.Remove(visited)
		put(t, s.install.root, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_AUTO_UPDATE="+auto+"\n")
		done := make(chan struct{})
		close(done)
		s.watchNotices(done)
		if _, err := os.Stat(visited); err != nil {
			t.Fatal("no visit with automatic updates", auto)
		}
	}
}

// The browser notification reads this route. It carries a text only while the last verified notice is current.
func TestNoticeForBrowser(t *testing.T) {
	s := rig(t)
	dir := filepath.Join(s.install.root, "app-public")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		return strings.TrimSpace(exchange(s, "GET", "/notice", "", "", "", nil).Body.String())
	}
	if got := read(); got != "{}" {
		t.Fatalf("no record: %s", got)
	}
	stamp := func(days int) string { return time.Now().UTC().AddDate(0, 0, days).Format(time.RFC3339) }
	digest := strings.Repeat("a", 64)
	const shown = `{"serial":"9007199254740993","severity":"warning","text":"Fixes are out."}`
	for _, c := range []struct {
		name, serial, severity, digest, text, why string
		from, to                                  int
		want                                      string
	}{
		{"current", "9007199254740993", "warning", digest, "Fixes are out.", "", -1, 1, shown},
		{"last check failed", "9007199254740993", "warning", digest, "Fixes are out.", "signature refused", -1, 1, shown},
		{"expired", "8", "info", digest, "old", "", -3, -2, "{}"},
		{"not issued yet", "8", "info", digest, "soon", "", 1, 2, "{}"},
		{"empty", "8", "info", digest, "", "", -1, 1, "{}"},
		{"no serial", "0", "info", digest, "text", "", -1, 1, "{}"},
		{"no verified digest", "8", "info", "", "text", "", -1, 1, "{}"},
		{"damaged digest", "8", "info", digest[1:] + "g", "text", "", -1, 1, "{}"},
		{"unknown severity", "8", "urgent", digest, "text", "", -1, 1, "{}"},
		{"too long", "8", "info", digest, strings.Repeat("a", 501), "", -1, 1, "{}"},
		{"control character", "8", "info", digest, `a\u001b[31m`, "", -1, 1, "{}"},
		{"text direction reversed", "8", "info", digest, `a\u202etxt`, "", -1, 1, "{}"},
	} {
		put(t, dir, "notice.json", fmt.Sprintf(`{"checked":%q,"error":%q,"digest":%q,"body":{"serial":%s,"severity":%q,"issued":%q,"expires":%q,"text":"%s"}}`,
			stamp(0), c.why, c.digest, c.serial, c.severity, stamp(c.from), stamp(c.to), c.text))
		if got := read(); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	for _, path := range []string{"/", "/?slot=0"} {
		if page := exchange(s, "GET", path, "", "", "", nil).Body.String(); strings.Count(page, `id="notice-alert"`) != 1 {
			t.Errorf("%s has no button for notice notifications", path)
		}
	}
}
