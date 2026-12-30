package kit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionFirstLine(t *testing.T) {
	dir := t.TempDir()
	for text, want := range map[string]int64{"17\n": 17, "17\r\n": 17, "17\r18\n": 17, "  17  \n19": 17, "+17": -1, "x": -1} {
		p := filepath.Join(dir, "v")
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		got := Version(p)
		if (want < 0) != (got == nil) || (got != nil && int64(*got) != want) {
			t.Fatalf("%q: %v", text, got)
		}
	}
	if Version(filepath.Join(dir, "absent")) != nil {
		t.Fatal("an absent file read as a version")
	}
}

func TestDormantPublishedPolicy(t *testing.T) {
	now := time.Unix(1780000000, 0)
	v := uint64(18)
	fetch := func(string) (string, error) { return "# kit\n  KIT_VERSION = 16 \nKIT_VERSION=18\rOTHER=1\nnoise", nil }
	st := StatusOf(&v, "https://n.example/info", fetch, now)
	if st.Latest == nil || *st.Latest != "18" || st.Behind == nil || *st.Behind {
		t.Fatal(st)
	}
	if f := Floor(st, now); f.Below == nil || *f.Below || f.Error != "" {
		t.Fatal(f)
	}
}

func TestStatusOf(t *testing.T) {
	v := uint64(17)
	fetch := func(text string, err error) func(string) (string, error) {
		return func(string) (string, error) { return text, err }
	}
	now := time.Unix(1780000000, 0)
	st := StatusOf(&v, "https://n.example/info", fetch("KIT_VERSION=18\nKIT_MIN=18\nKIT_DEADLINE=2026-01-01T00:00:00Z\n", nil), now)
	if st.Behind == nil || !*st.Behind || *st.Latest != "18" || *st.ReadAt != now.Unix() {
		t.Fatalf("%+v", st)
	}
	if b := Banner(st, "run the updater"); !strings.Contains(b, "kit 18 is published, this machine runs kit 17") ||
		!strings.Contains(b, "Update before 2026-01-01T00:00:00Z") {
		t.Fatal(b)
	}
	f := Floor(st, now)
	if f.InForce == nil || *f.InForce != 18 || f.Below == nil || !*f.Below {
		t.Fatalf("%+v", f)
	}
	if st := StatusOf(&v, "http://n.example/info", fetch("KIT_VERSION=18", nil), now); st.Behind != nil || st.ReadAt != nil {
		t.Fatal("a plain HTTP network-info was read")
	}
	if st := StatusOf(&v, "https://n.example/info", fetch("", errors.New("down")), now); st.Behind != nil ||
		!strings.HasPrefix(st.Why, "network-info unreadable") {
		t.Fatalf("%+v", st)
	}
	if st := StatusOf(nil, "https://n.example/info", fetch("KIT_VERSION=18", nil), now); st.Behind != nil || st.Latest == nil {
		t.Fatalf("an unread kit compared: %+v", st)
	}
	if st := StatusOf(&v, "", nil, now); st.Behind != nil || Banner(st, "") != "" {
		t.Fatal("no URL compared")
	}
}

func TestFloorOfThePublishedPolicy(t *testing.T) {
	v := uint64(17)
	text := func(s string) *string { return &s }
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		min, deadline string
		now           time.Time
		inForce       uint64
		below, err    bool
	}{
		{"", "", at, 0, false, false},
		{"18", "2026-01-01T00:00:00Z", at, 18, true, false},
		{"18", "2026-01-01T00:00:00Z", at.Add(-time.Second), 0, false, false},
		{"16", "2026-01-01T00:00:00Z", at, 16, false, false},
		{"18", "", at, 0, false, true},
		{"0", "2026-01-01T00:00:00Z", at, 0, false, true},
		{"018", "2026-01-01T00:00:00Z", at, 0, false, true},
		{"18", "2026-02-30T00:00:00Z", at, 0, false, true},
		{"18", "2026-01-01T24:00:00Z", at, 0, false, true},
	} {
		st := Status{Version: &v}
		if c.min != "" {
			st.Min = text(c.min)
		}
		if c.deadline != "" {
			st.Deadline = text(c.deadline)
		}
		f := Floor(st, c.now)
		if (f.Error != "") != c.err || (c.inForce == 0) != (f.InForce == nil) || (f.InForce != nil && *f.InForce != c.inForce) ||
			(!c.err && (f.Below == nil || *f.Below != c.below)) || (c.err && f.Below != nil) {
			t.Fatalf("%+v: %+v", c, f)
		}
	}
}

func TestBannerRequiresBothVersions(t *testing.T) {
	behind, latest, version := true, "20", uint64(19)
	st := Status{Behind: &behind, Latest: &latest}
	if got := Banner(st, "update"); got != "" {
		t.Fatal(got)
	}
	st.Version = &version
	if got := Banner(st, "update"); got != "[daemon] Update available: kit 20 is published, this machine runs kit 19.\n[daemon] Update: update" {
		t.Fatal(got)
	}
	st.Latest = nil
	if got := Banner(st, "update"); got != "" {
		t.Fatal(got)
	}
}

func TestUnreadPolicyCannotDisableTheFloor(t *testing.T) {
	now := time.Unix(1780000000, 0)
	v := uint64(17)
	for _, file := range []string{"", "maintenance", "KIT_VERSION=19\nKIT_MIN=!\nKIT_DEADLINE=bad value", "KIT_VERSION=19\nKIT_DEADLINE="} {
		st := StatusOf(&v, "https://n.example/info", func(string) (string, error) { return file, nil }, now)
		if f := Floor(st, now); f.Below != nil || f.Error == "" || st.Latest != nil {
			t.Errorf("invalid policy %q was readable: %+v", file, f)
		}
	}
}
