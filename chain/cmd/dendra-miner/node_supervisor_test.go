//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNodeChildThatIgnoresItsStop(t *testing.T) {
	old := nodeStopGrace
	nodeStopGrace = 100 * time.Millisecond
	t.Cleanup(func() { nodeStopGrace = old })
	dir := t.TempDir()
	log, child := filepath.Join(dir, "calls"), filepath.Join(dir, "child")
	script := "#!/bin/sh\ntrap '' 15\necho start >> \"$1\"\nwhile :; do sleep 0.02; done\n"
	if err := os.WriteFile(child, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	done := make(chan error, 1)
	hung := false // said once: a slow second child has not written its line yet
	go func() {
		done <- watchChild(ctx, child, []string{"dendrad", log}, []string{"PATH=/usr/bin:/bin"}, tick.C, func() string {
			switch b, _ := os.ReadFile(log); string(b) {
			case "start\n":
				if !hung {
					hung = true
					return "the first child hangs"
				}
			case "start\nstart\n":
				cancel()
			}
			return ""
		})
	}()
	select {
	case err := <-done:
		if b, _ := os.ReadFile(log); err != nil || string(b) != "start\nstart\n" {
			t.Fatalf("expected a second child, got %q, %v", b, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a child that ignores its stop signal blocks the watch")
	}
}

func TestNodeChildRestart(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	child := filepath.Join(dir, "child")
	script := `#!/bin/sh
trap 'echo stop >> "$1"; exit 0' 15
echo start >> "$1"
while :; do sleep 0.02; done
`
	if err := os.WriteFile(child, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	check := func() string {
		b, _ := os.ReadFile(log)
		switch string(b) {
		case "start\n":
			return "the first child stalled"
		case "start\nstop\nstart\n":
			cancel()
		}
		return ""
	}
	if err := watchChild(ctx, child, []string{"dendrad", log}, []string{"PATH=/usr/bin:/bin"}, tick.C, check); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	if string(data) != "start\nstop\nstart\nstop\n" {
		t.Fatalf("expected one clean restart, got %q", data)
	}
}
