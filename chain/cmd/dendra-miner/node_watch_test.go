package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cometbft/cometbft/blocksync"
)

func watchStatus(h int, at time.Time, catching bool) []byte {
	return fmt.Appendf(nil, `{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"%d","latest_block_time":%q,"catching_up":%t}}}`, h, at.Format(time.RFC3339Nano), catching)
}

func TestCutPeerRestart(t *testing.T) {
	pool := blocksync.NewBlockPool(99000, nil, nil)
	pool.SetPeerRange("complete", 1, 399000)
	pool.SetPeerRange("pruned", 186000, 399000)
	if pool.IsCaughtUp() {
		t.Fatal("the complete peer should still count")
	}
	pool.RemovePeer("complete")
	if !pool.IsCaughtUp() || pool.MaxPeerHeight() != 0 {
		t.Fatal("the cut did not reproduce the false signal")
	}
	var watch nodeWatch
	var restarts []int
	now := time.Now()
	for i := 0; i <= 60; i++ {
		at := now.Add(time.Duration(i) * time.Minute)
		p, restart := watch.observe("dendra", watchStatus(99000, now.Add(-time.Hour), !pool.IsCaughtUp()), watchStatus(399000+i, at, false), at)
		if p.Lag != fmt.Sprint(300000+i) || p.Age != fmt.Sprint(3600+60*i) || p.ETA != "?" {
			t.Fatal(p)
		}
		if restart != "" {
			restarts = append(restarts, i)
			if !strings.Contains(restart, p.Lag) || !strings.Contains(restart, p.Age) {
				t.Fatal(restart)
			}
		}
	}
	if fmt.Sprint(restarts) != "[3 9 21]" {
		t.Fatal(restarts)
	}
}

func TestSlowPeerAndUnknownHead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		step, lag int
		catching  bool
		age       time.Duration
		ref       string
		want      int
	}{
		{"slow catchup", 1, 300000, true, time.Hour, "ok", 0},
		{"rapid progress", 600, 300000, false, time.Hour, "ok", 0},
		{"crawl after cut", 90, 300000, false, time.Hour, "ok", 1},
		{"close", 0, 2, false, time.Hour, "ok", 0},
		{"fresh", 0, 300000, false, time.Second, "ok", 0},
		{"unread", 0, 300000, false, time.Hour, "missing", 0},
		{"wrong chain", 0, 300000, false, time.Hour, "foreign", 0},
		{"old reference", 0, 300000, false, time.Hour, "old", 0},
		{"syncing reference", 0, 300000, false, time.Hour, "syncing", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var watch nodeWatch
			count := 0
			for i := 0; i < 6; i++ {
				at := time.Unix(2000000000+60*int64(i), 0)
				ref := watchStatus(99000+tc.lag, at, tc.ref == "syncing")
				switch tc.ref {
				case "missing":
					ref = nil
				case "foreign":
					ref = []byte(strings.Replace(string(ref), "dendra", "other", 1))
				case "old":
					ref = watchStatus(399000, at.Add(-time.Hour), false)
				}
				p, msg := watch.observe("dendra", watchStatus(99000+i*tc.step, at.Add(-tc.age), tc.catching), ref, at)
				if msg != "" {
					count++
				}
				if tc.ref != "ok" && (p.Lag != "?" || p.ETA != "?") {
					t.Fatal(p)
				}
			}
			if count != tc.want {
				t.Fatal(count)
			}
		})
	}
}

func TestEstimateUsesClosingSpeed(t *testing.T) {
	var watch nodeWatch
	now := time.Now()
	for i, want := range []string{"?", "540", "?", "0"} {
		at := now.Add(time.Duration(i) * time.Minute)
		p, _ := watch.observe("dendra", watchStatus([]int{100, 220, 230, 1160}[i], at.Add(-time.Hour), true), watchStatus(1100+i*20, at, false), at)
		if p.ETA != want {
			t.Fatalf("step %d: %+v", i, p)
		}
	}
}

func TestInstallerNodeReason(t *testing.T) {
	read := func(name string) string {
		b, e := os.ReadFile("../../../deploy/mainnet-miner/" + name)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	script := read("install.sh")
	_, body, ok := strings.Cut(script, "node_reason(){")
	body, _, end := strings.Cut(body, "\n}")
	if !ok || !end || !strings.Contains(script, `"$(node_reason)"`) || !strings.Contains(read("docker-compose.yml"), `DENDRA_NODE_WHY: "${DENDRA_NODE_WHY:-}"`) {
		t.Fatal("the installer does not pass its decision to the miner")
	}
	for why, want := range map[string]string{"--no-node": "disabled", "g0 manages the node": "shared", "4 GiB free under /private/path, below the budget": "disk", "this machine has 42 MB of system memory, under the limit": "memory", "the declaration provides no genesis or bootstrap peers for this node": "declaration", "private": "?"} {
		cmd := exec.Command("bash", "-c", "node_reason(){"+body+"\n}\nnode_reason")
		cmd.Dir = t.TempDir()
		cmd.Env = []string{"NODE_MODE=off", "NODE_WHY=" + why}
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%s gave %q, %v", why, out, err)
		}
	}
}
