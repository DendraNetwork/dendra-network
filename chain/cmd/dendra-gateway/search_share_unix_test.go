//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The shared folder belongs to another container, and the public gateway reads it while it holds its lock. What stands
// there can cost the counts of the workload gateway, never an answer of this one.
func TestTheSharedFolderCannotBlockTheGateway(t *testing.T) {
	elsewhere := t.TempDir()
	workload := newShareBench(t, webSearchSources, elsewhere)
	workload.forOthers = true
	workload.answered("new1", true, noProof, "text-a")
	good := filepath.Join(elsewhere, shareFile)
	for name, c := range map[string]struct {
		put  func(path string) error
		read bool
	}{
		"the file itself": {func(path string) error { return os.WriteFile(path, []byte(readFile(t, good)), 0644) }, true},
		"a named pipe":    {func(path string) error { return syscall.Mkfifo(path, 0644) }, false},
		"a named pipe that a writer holds open": {func(path string) error {
			if err := syscall.Mkfifo(path, 0644); err != nil {
				return err
			}
			writer, err := os.OpenFile(path, os.O_RDWR, 0)
			if err == nil {
				t.Cleanup(func() { writer.Close() })
			}
			return err
		}, false},
		"a link to a good file": {func(path string) error { return os.Symlink(good, path) }, false},
		"a link to a pipe": {func(path string) error {
			pipe := filepath.Join(filepath.Dir(path), "pipe")
			if err := syscall.Mkfifo(pipe, 0644); err != nil {
				return err
			}
			return os.Symlink(pipe, path)
		}, false},
		"a folder": {func(path string) error { return os.Mkdir(path, 0755) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			public := newShareBench(t, webSearchSources, t.TempDir())
			public.workloadDir = t.TempDir()
			if err := c.put(filepath.Join(public.workloadDir, shareFile)); err != nil {
				t.Fatal(err)
			}
			answer := make(chan string, 1)
			go func() {
				kind, _ := public.announced("text-a")
				answer <- kind
			}()
			select {
			case kind := <-answer:
				if (kind != "") != c.read {
					t.Errorf("the search is announced as %q, want the counts read: %v", kind, c.read)
				}
				if said := strings.Contains(public.log.String(), "cannot be read"); said == c.read {
					t.Errorf("the journal says that the counts cannot be read: %v\n%s", said, public.log.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the gateway still waits on the shared folder, with its lock held")
			}
		})
	}
}
