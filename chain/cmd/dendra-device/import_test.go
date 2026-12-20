package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// BIP-39 English vector with 256 bits of zero entropy.
var vector24 = strings.Repeat("abandon ", 23) + "art"

func TestImportMnemonic(t *testing.T) {
	for _, source := range []string{"stdin", "terminal", "argument", "flag", "wrong length", "bad checksum", "read error", "too long", "environment"} {
		t.Run(source, func(t *testing.T) {
			c := newCLI(t)
			args := append([]string{"import"}, c.common()...)
			var output bytes.Buffer
			reads := 0
			e := &env{stdin: strings.NewReader(vector24 + "\n"), stdout: &output, stderr: &output, now: time.Now,
				isTerminal:    func() bool { return false },
				stdinTerminal: func() bool { return source == "terminal" },
				readSecret:    func(string) (string, error) { reads++; return vector24, nil },
				getenv:        func(string) string { return vector24 },
			}
			switch source {
			case "argument":
				args = append(args, vector24)
			case "flag":
				args = append(args, "--"+vector24)
			case "wrong length":
				e.stdin = strings.NewReader(pinned12)
			case "bad checksum":
				e.stdin = strings.NewReader(strings.Repeat("abandon ", 24))
			case "read error":
				e.stdin = io.MultiReader(strings.NewReader(vector24), brokenInput{})
			case "too long":
				e.stdin = strings.NewReader(vector24 + strings.Repeat(" ", 4096))
			case "terminal", "environment":
				e.stdin = strings.NewReader("")
			}
			ok := source == "stdin" || source == "terminal"
			code := run(args, e)
			if (code == 0) != ok || strings.Contains(output.String(), "abandon") || (reads == 1) != (source == "terminal") || reads > 1 {
				t.Fatalf("import status %d, secret reads %d", code, reads)
			}
			path := filepath.Join(c.home, "key.json")
			if !ok {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("refusal created a key")
				}
				return
			}
			key, addr, err := readKeyFile(path, goodPass)
			if err != nil {
				t.Fatal(err)
			}
			defer clearKey(key)
			want, err := keyFromPhrase(vector24)
			if err != nil || !bytes.Equal(key.Key, want.Key) || !strings.Contains(output.String(), addr) {
				t.Fatal("recovered account differs")
			}
			if run(args, e) == 0 {
				t.Fatal("import replaced a key")
			}
		})
	}
}

type brokenInput struct{}

func (brokenInput) Read([]byte) (int, error) { return 0, errors.New("input failed") }

func TestSpendingCommandsShareTheAccountLock(t *testing.T) {
	first, second := newCLI(t), newCLI(t)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*cli{first, second} {
		if _, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass); err != nil {
			t.Fatal(err)
		}
	}
	started, release := make(chan struct{}), make(chan struct{})
	runOne := func(c *cli, cmd string, serve memoryTransport) (int, string) {
		var log bytes.Buffer
		e := &env{configDir: first.configDir, stdin: strings.NewReader("question"), stdout: io.Discard, stderr: &log, httpClient: &http.Client{Transport: serve}, now: time.Now}
		args := append([]string{cmd}, c.common()...)
		args = append(args, "--info-url", "http://127.0.0.1/network-info.txt")
		if cmd == "ask" {
			args = append(args, "--max-dndr", "1")
		} else {
			args = append(args, "dev0123456789abcdef0123")
		}
		return run(args, e), log.String()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOne(first, "ask", func(w http.ResponseWriter, r *http.Request) { close(started); <-release; http.Error(w, "offline", 500) })
	}()
	defer func() { close(release); <-done }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first ask did not reach discovery")
	}
	for _, cmd := range []string{"ask", "settle"} {
		code, msg := runOne(second, cmd, func(w http.ResponseWriter, r *http.Request) {
			t.Error("a concurrent command reached the network")
			http.Error(w, "offline", 500)
		})
		if code == 0 || !strings.Contains(msg, "in use") {
			t.Errorf("%s did not report the busy account", cmd)
		}
	}
}

func TestDeviceProcessesLockTheSharedJournal(t *testing.T) {
	first, second := newCLI(t), newCLI(t)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	defer clearKey(key)
	for _, c := range []*cli{first, second} {
		if _, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass); err != nil {
			t.Fatal(err)
		}
	}
	journal := filepath.Join(first.home, "journal.log")
	if err := os.WriteFile(journal, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(journal, filepath.Join(second.home, "journal.log")); err != nil {
		t.Fatal(err)
	}
	buildDir := t.TempDir()
	binary := filepath.Join(buildDir, "dendra-device")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	// Link an in-process transport so the first process can wait at discovery
	// without opening a socket. Both processes run the normal CLI entry point.
	fixture := filepath.Join(buildDir, "transport.go")
	if err := os.WriteFile(fixture, []byte(`package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
)

type lockTestTransport struct{}

func (lockTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != "/owner/network-info.txt" {
		return nil, errors.New("a contender reached discovery")
	}
	fmt.Fprintln(os.Stderr, "owner reached discovery")
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func init() { http.DefaultTransport = lockTestTransport{} }
`), 0600); err != nil {
		t.Fatal(err)
	}
	pkg, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(pkg, "lock_test_transport.go"): fixture}})
	if err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(buildDir, "overlay.json")
	if err := os.WriteFile(overlayPath, overlay, 0600); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-p", "2", "-buildvcs=false", "-overlay", overlayPath, "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dendra-device: %v\n%s", err, out)
	}
	for _, verb := range []string{"ask", "settle"} {
		t.Run(verb, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			command := func(c *cli, verb, route string) *exec.Cmd {
				args := append([]string{verb}, c.common()...)
				args = append(args, "--info-url", "http://127.0.0.1"+route+"/network-info.txt")
				if verb == "ask" {
					args = append(args, "--max-dndr", "1")
				} else {
					args = append(args, "dev0123456789abcdef0123")
				}
				cmd := exec.CommandContext(ctx, binary, args...)
				config := filepath.Join(filepath.Dir(c.home), "config")
				cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "APPDATA="+config)
				cmd.Stdin = strings.NewReader("question")
				return cmd
			}
			owner := command(first, verb, "/owner")
			stderr, err := owner.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = owner.Process.Kill()
				_ = owner.Wait()
			}()
			log := bufio.NewScanner(stderr)
			if !log.Scan() || log.Text() != "owner reached discovery" {
				t.Fatalf("the first process did not reach discovery: %s (%v)", log.Text(), log.Err())
			}
			for _, verb := range []string{"ask", "settle"} {
				out, err := command(second, verb, "/contender").CombinedOutput()
				if err == nil || !strings.Contains(string(out), "in use") {
					t.Errorf("concurrent %s did not report the busy account: %v\n%s", verb, err, out)
				}
			}
		})
	}
}
