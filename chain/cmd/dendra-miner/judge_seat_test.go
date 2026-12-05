package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

// The judge of `run` reads the memory decision its process publishes, never the daemon's file; the `judge`
// verb, with no channel, reads the file as before.
func TestJudgeDaemonMemoryReadsTheChannel(t *testing.T) {
	now := time.Now()
	status := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(status, []byte(fmt.Sprintf(`{"judge_memory": {"at": %d, "mode": "resident"}}`, now.Unix())), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_STATUS_FILE", status)
	c, err := judgeMemoryConfig()
	if err != nil {
		t.Fatal(err)
	}
	old := judgeMemoryChannel
	t.Cleanup(func() { judgeMemoryChannel = old })
	judgeMemoryChannel = nil
	if text(judgeDaemonMemory(c, now)["mode"]) != "resident" {
		t.Fatal("the judge verb no longer reads the daemon's file")
	}
	ch := &judgeseat.Memory{}
	judgeMemoryChannel = ch
	if judgeDaemonMemory(c, now) != nil {
		t.Fatal("an empty channel was replaced by the file")
	}
	if err := ch.Publish(map[string]any{"at": now.Unix(), "mode": "on-demand", "footprint_mb": int64(2049), "footprint_source": "file+kv"}); err != nil {
		t.Fatal(err)
	}
	d := judgeDaemonMemory(c, now)
	if n, ok := judgeWhole(d["footprint_mb"], false); text(d["mode"]) != "on-demand" || !ok || n != 2049 {
		t.Fatalf("decision %v", d)
	}
	if judgeDaemonMemory(c, now.Add(time.Hour)) != nil {
		t.Fatal("a stale decision of the channel was trusted")
	}
}

// The seat's memory guard publishes into the channel the judge reads: one step of the guard is a decision
// the judge trusts.
func TestJudgeSeatFeedsTheJudgeMemory(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models": []}`))
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models": [{"name": "judge:q4", "size": 2147483648}]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer engine.Close()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemAvailable: 8388608 kB\nActive(file): 1048576 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_JUDGE_ENDPOINT", engine.URL)
	t.Setenv("DENDRA_MEMWATCH_PROC_ROOT", root)
	t.Setenv("DENDRA_JUDGE_STATE_FILE", filepath.Join(root, "absent.json"))
	memory, judge := &judgeseat.Memory{}, &judgeseat.Judge{}
	judge.Started("judge:q4")
	task, mw := openJudgeSeat(judgeSeatOptions{id: "dm1x", dir: root, chain: &chaincli.Chain{}, role: true,
		epoch: &presence.Epoch{}, cli: &presence.KitCLI{}, memory: memory, judge: judge})
	if task == nil || mw == nil {
		t.Fatal("the judge role opened no memory guard")
	}
	mw.Step()
	old := judgeMemoryChannel
	t.Cleanup(func() { judgeMemoryChannel = old })
	judgeMemoryChannel = memory
	c, err := judgeMemoryConfig()
	if err != nil {
		t.Fatal(err)
	}
	d := judgeDaemonMemory(c, time.Now())
	if text(d["mode"]) != "on-demand" || text(d["footprint_source"]) != "file" {
		t.Fatalf("decision %v", d)
	}
	if _, off := openJudgeSeat(judgeSeatOptions{id: "dm1x", dir: root, chain: &chaincli.Chain{}, epoch: &presence.Epoch{},
		cli: &presence.KitCLI{}, memory: &judgeseat.Memory{}, judge: judge}); off != nil {
		t.Fatal("a process without the judge role runs a memory guard")
	}
}

func TestSeatReadsTheConfiguredRevealRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay-token")
	if err := os.WriteFile(path, []byte("test-token"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.ConfigureToken(path+".absent", "") })
	for _, c := range []struct {
		status int
		body   string
		want   judgeseat.Ready
	}{
		{404, `{"error":"not found"}`, judgeseat.ReadyYes},
		{403, `{"error":"forbidden"}`, judgeseat.ReadyNo},
		{503, `{"error":"unavailable"}`, judgeseat.ReadyUnknown},
		{404, `{"error":"route"}`, judgeseat.ReadyUnknown},
		{200, `{"client_eph_pk":"ab","nonce":"01","ct":"cd"}`, judgeseat.ReadyYes},
		{200, "not JSON", judgeseat.ReadyUnknown},
		{200, `{"status":"ok"}`, judgeseat.ReadyUnknown},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/reveal/judge-readiness" || r.Header.Get("X-Dendra-Token") != "test-token" {
				t.Error("wrong relay probe")
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		if err := relay.ConfigureToken(path, srv.URL); err != nil {
			t.Fatal(err)
		}
		task, _ := openJudgeSeat(judgeSeatOptions{relay: srv.URL, role: true, judge: &judgeseat.Judge{}})
		got, _ := task.Seat.Relay()
		srv.Close()
		if got != c.want {
			t.Errorf("status %d %s: readiness %v, want %v", c.status, c.body, got, c.want)
		}
	}
}
