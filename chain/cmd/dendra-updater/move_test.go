package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHeartbeatUnreadWithoutDocker: on a host without docker the heartbeat is not measured (unread), as
// kit_update.sh::wait_heartbeat answers it, never absent; the join's own code then decides.
func TestHeartbeatUnreadWithoutDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DENDRA_KIT_UPDATE_HEARTBEAT_WAIT_S", "20")
	waits := 0
	k := &kit{Dir: t.TempDir()}
	if err := os.WriteFile(k.env(), []byte("DENDRA_NETWORK=mainnet\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &runner{k: k, waitFn: func(time.Duration) { waits++ }}
	if got := r.waitHeartbeat(0); got != "unread" {
		t.Fatalf("without docker: %q, want unread", got)
	}
	if waits != 2 {
		t.Fatalf("the bounded wait polled %d times, want 2 (every 10 s up to 20 s)", waits)
	}
}

// TestHeartbeatReaderAgainstScript: the daemon's status document read by the Python lines of
// kit_update.sh::heartbeat_fresh and by writtenAtSince.
func TestHeartbeatReaderAgainstScript(t *testing.T) {
	needTools(t, "python3")
	_, src := kitUpdateScript(t)
	s := string(src)
	i := strings.Index(s, "python3 -I -c '\nimport json, sys")
	if i < 0 {
		t.Fatal("the heartbeat reader of kit_update.sh changed shape")
	}
	body := s[i+len("python3 -I -c '"):]
	body = body[:strings.Index(body, "' \"$doc\" \"$1\"")]
	docs := []string{
		`{"written_at": 200}`, `{"written_at": 99}`, `{"written_at": 100}`, `{"written_at": 150.7}`,
		`{"written_at": "300"}`, `{"written_at": "1.5"}`, `{"written_at": null}`, `{"written_at": true}`,
		`{}`, `[]`, `"x"`, `not json`, `{"written_at": [1]}`,
	}
	for _, d := range docs {
		c := exec.Command("python3", "-I", "-c", body, d, "100")
		c.Run()
		if got, want := writtenAtSince([]byte(d), 100), c.ProcessState.ExitCode(); got != want {
			t.Errorf("%s: script %d, here %d", d, want, got)
		}
	}
}

// TestStatusWrittenSince: the Go miner's state document counts as fresh only with schema 1 and an RFC 3339
// written_at at or after the move; any other shape is unread, never fresh.
func TestStatusWrittenSince(t *testing.T) {
	for _, c := range []struct {
		doc  string
		want int
	}{
		{`{"schema": 1, "written_at": "1970-01-01T00:03:20Z"}`, 0},
		{`{"schema": 1, "written_at": "1970-01-01T00:01:40Z"}`, 0},
		{`{"schema": 1, "written_at": "1970-01-01T00:01:39.5Z"}`, 1},
		{`{"schema": 1, "written_at": 200}`, 3},
		{`{"schema": 1, "written_at": "200"}`, 3},
		{`{"schema": 2, "written_at": "1970-01-01T00:03:20Z"}`, 3},
		{`{"written_at": "1970-01-01T00:03:20Z"}`, 3},
		{`{"schema": 1, "unread": "no document"}`, 3},
		{`not json`, 3},
	} {
		if got := statusWrittenSince([]byte(c.doc), 100); got != c.want {
			t.Errorf("%s: %d, want %d", c.doc, got, c.want)
		}
	}
}

func TestHeartbeatOfInstalledNetwork(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DENDRA_NETWORK=mainnet\n"), 0600); err != nil {
		t.Fatal(err)
	}
	docker := `#!/bin/sh
case "$*" in
"ps -q --filter label=com.docker.compose.project=dendra-miner-mainnet --filter label=com.docker.compose.service=miner") echo mainnet-cid ;;
"exec mainnet-cid /usr/local/bin/dendra-miner status --json") echo '{"schema":1,"written_at":"2026-01-01T00:00:00Z"}' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DENDRA_NETWORK", "testnet")
	t.Setenv("DENDRA_KIT_UPDATE_HEARTBEAT_WAIT_S", "0")
	r := &runner{k: &kit{Dir: dir}, waitFn: func(time.Duration) {}}
	if got := r.waitHeartbeat(100); got != "fresh" {
		t.Fatalf("mainnet heartbeat: %s", got)
	}
}

func TestAmbiguousOrMissingNetworkRefusesThePass(t *testing.T) {
	k := &kit{Dir: t.TempDir()}
	t.Setenv("DENDRA_NETWORK", "mainnet")
	for _, line := range []string{"", "DENDRA_NETWORK=", "DENDRA_NETWORK=unknown", "DENDRA_NETWORK=mainnet\nDENDRA_NETWORK=testnet"} {
		if err := os.WriteFile(k.env(), []byte(line+"\nDENDRA_KIT_RERUN=bash ./deploy/join.sh --miner\n"), 0600); err != nil {
			t.Fatal(err)
		}
		r := &runner{k: k}
		if result := r.underLock(); result.Code != codeRefused || result.Key != "network" {
			t.Fatalf("invalid record %q: %+v", line, result)
		}
	}
}
