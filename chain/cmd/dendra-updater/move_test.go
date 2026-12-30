package main

import (
	"os"
	"path/filepath"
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

func TestHeartbeatWrittenAtSince(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		want int
	}{
		{`{"written_at":200}`, 0}, {`{"written_at":99}`, 1}, {`{"written_at":100}`, 0}, {`{"written_at":150.7}`, 0},
		{`{"written_at":"300"}`, 0}, {`{"written_at":"1.5"}`, 3}, {`{"written_at":null}`, 3}, {`{"written_at":true}`, 1},
		{`{}`, 1}, {`[]`, 3}, {`"x"`, 3}, {`not json`, 3}, {`{"written_at":[1]}`, 3},
	} {
		if got := writtenAtSince([]byte(tc.doc), 100); got != tc.want {
			t.Errorf("%s gave %d, want %d", tc.doc, got, tc.want)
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
	// The original kit and later named projects can both survive on a miner's machine.
	for _, tc := range []struct{ folder, network, project string }{
		{"mainnet-miner", "mainnet", "dendra-miner-mainnet"},
		{"testnet-miner", "testnet", "dendra-miner"},
		{"custom", "testnet", "dendra-miner-testnet"},
	} {
		t.Run(tc.folder, func(t *testing.T) {
			repo := t.TempDir()
			dir := filepath.Join(repo, "deploy", tc.folder)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DENDRA_NETWORK="+tc.network+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			docker := `#!/bin/sh
case "$*" in
"ps -q --filter label=com.docker.compose.project=` + tc.project + ` --filter label=com.docker.compose.service=miner") echo installed-cid ;;
"exec installed-cid /usr/local/bin/dendra-miner status --json") echo '{"schema":1,"written_at":"2026-01-01T00:00:00Z"}' ;;
*) exit 1 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			t.Setenv("DENDRA_NETWORK", "other")
			t.Setenv("DENDRA_KIT_UPDATE_HEARTBEAT_WAIT_S", "0")
			r := &runner{k: &kit{Dir: dir, Repo: repo}, waitFn: func(time.Duration) {}}
			if got := r.waitHeartbeat(100); got != "fresh" {
				t.Fatalf("heartbeat for %s: %s", tc.project, got)
			}
		})
	}
}

func TestAmbiguousOrMissingNetworkRefusesThePass(t *testing.T) {
	k := &kit{Dir: t.TempDir()}
	t.Setenv("DENDRA_NETWORK", "mainnet")
	for _, line := range []string{"", "DENDRA_NETWORK=", "DENDRA_NETWORK=unknown", "DENDRA_NETWORK=mainnet\nDENDRA_NETWORK=mainnet"} {
		if err := os.WriteFile(k.env(), []byte(line+"\nDENDRA_KIT_RERUN=bash ./deploy/join.sh --miner\n"), 0600); err != nil {
			t.Fatal(err)
		}
		r := &runner{k: k}
		if result := r.underLock(); result.Code != codeRefused || result.Key != "network" {
			t.Fatalf("invalid record %q: %+v", line, result)
		}
	}
}
