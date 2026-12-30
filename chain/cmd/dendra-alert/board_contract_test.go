package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoardConcurrentSources(t *testing.T) {
	f := newFixture(t)
	var started atomic.Int32
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Error("feeds did not overlap")
			return
		}
		switch r.URL.Path {
		case "/capacity":
			io.WriteString(w, strings.Replace(capacityJSON, `"3":25`, `"bad":25`, 1))
		case "/proof":
			io.WriteString(w, notBuiltProof)
		default:
			t.Errorf("unknown path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	f.app.cfg.capacity = srv.URL + "/capacity"
	f.app.cfg.proof = srv.URL + "/proof"
	results := []namedResult{
		{name: "proof", res: checkResult{Err: errors.New("offline")}},
		{name: "blocks", res: checkResult{paused: true, Note: "planned"}},
	}
	b := f.app.composeBoard(t.Context(), []string{"disk"}, results)
	if !slices.Equal(b.unreadable, []string{"proof", "capacity"}) ||
		len(b.errs) != 2 || b.errs[0].name != "capacity" || b.errs[1].name != "proof" {
		t.Fatalf("bad sources: %v %v", b.unreadable, b.errs)
	}
	if b.miners != "27" || b.settled.ok || !slices.Equal(b.firing, []string{"disk"}) {
		t.Fatalf("bad figures: %+v", b)
	}
	var names []string
	for _, field := range b.fields {
		names = append(names, field.Name)
	}
	want := []string{
		"Height", "Last block", "Node memory", "Machines reporting", "GPUs reported", "Judges", "Active miners",
		"Kits proven", "Jobs", "Audits", "Held", "Slashes", "Presence payout",
	}
	if !slices.Equal(names, want) ||
		b.fields[0].Value != "planned" || b.fields[2].Value != "not checked (skipped)" {
		t.Fatalf("fields: %+v", b.fields)
	}
}

func TestSettingsFailureOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings"), []byte(setMemPercent+"=75\n"+setStallS+"=42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, setDir: dir, setMemPercent: "", setPlanHeight: "01", setBoardEvery: "5", setStallS: ""}
	load := func() (config, error) {
		return loadConfigFromEnv(func(key string) (string, bool) {
			v, ok := env[key]
			return v, ok
		})
	}
	for _, tc := range []struct{ name, fix string }{{setMemPercent, "99"}, {setPlanHeight, "10"}, {setBoardEvery, "3"}} {
		c, err := load()
		if err == nil || !strings.HasPrefix(err.Error(), tc.name+" ") || c.stallS != 42 {
			t.Fatalf("want %s first, got %v with stall %d", tc.name, err, c.stallS)
		}
		env[tc.name] = tc.fix
	}
	if c, err := load(); err != nil || c.memPercent != 99 || c.planHeight != 10 || c.everyH != 3 {
		t.Fatalf("loaded %+v, %v", c, err)
	}
}
