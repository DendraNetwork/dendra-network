//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func TestKitModelMessage(t *testing.T) {
	s := rig(t)
	b := status.NewBoard()
	t.Setenv("DENDRA_WSL_DISTRO", "Bench")
	t.Setenv("DENDRA_KIT_DIR", "/kit")
	t.Setenv("DENDRA_HOST_SETTINGS", "/rig/dendra/gpu/1/dendra-miner.conf")
	for _, free := range []string{"6000", "8000", "24576"} {
		reading := "GPU-11111111-2222-3333-4444-555555555555 24576 " + free
		decision, err := workmodel.UpdateBudget(t.TempDir(), strings.NewReader(reading), true, time.Now(), "")
		if err != nil {
			t.Fatal(err)
		}
		message := decision.Notice()
		if free != "24576" {
			for _, word := range []string{free + " MiB available", "18172 MiB", "Close", "wsl.exe -d Bench --exec bash /kit/kit_update.sh --dir /rig"} {
				if !strings.Contains(message, word) {
					t.Errorf("missing %q in %q", word, message)
				}
			}
		} else if message != "" {
			t.Fatal("the card recovered")
		}
		b.NoteWorkModel(message)
		d, err := b.Document(nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := status.Write(filepath.Join(s.install.root, "status"), d); err != nil {
			t.Fatal(err)
		}
		body := exchange(s, "GET", "/?slot=0&view=status", "", "", "", nil).Body.String()
		if strings.Contains(body, "Card policy") != (message != "") || !strings.Contains(html.UnescapeString(body), message) {
			t.Fatalf("card policy did not follow %q", message)
		}
	}
}

func TestKitPause(t *testing.T) {
	s := rig(t)
	i := &s.install
	ctx := context.Background()
	dir := filepath.Join(i.root, "gpu", "1")
	put(t, dir, "state", "exited")
	put(t, i.root, "state", "exited")
	if err := i.keepStopped(1, true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	check := func(slot int, want string) {
		t.Helper()
		target, err := i.target(ctx, slot)
		if err != nil {
			t.Fatal(err)
		}
		if got := i.healthReadings(ctx, target, now)[0]; got.State != want {
			t.Errorf("g%d got %+v, want %q", slot, got, want)
		}
	}
	check(1, "")
	check(0, "failed")
	target, err := i.target(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	target.Started = now.Add(time.Second).Format(time.RFC3339Nano)
	if i.pause(target, now.Add(time.Minute)) != "" {
		t.Error("a restart must invalidate an old stop request")
	}
	target.Started = ""
	if i.pause(target, now) != "" {
		t.Error("without the time of its start, an old mark could hide a crash")
	}
	target.State = "dead"
	if i.pause(target, now) != "" {
		t.Error("a dead container must not look paused")
	}
	body := exchange(s, "GET", "/?slot=1&view=status", "", "", "", nil).Body.String()
	if !strings.Contains(body, "Stopped by request") || strings.Contains(body, "Not running (docker") {
		t.Error("an owner stop looks like a fault")
	}
	if err := i.keepStopped(1, false); err != nil {
		t.Fatal(err)
	}
	check(1, "failed")
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	window := filepath.Join(dir, "memtest.window")
	for _, test := range []struct {
		id, boot string
		age      time.Duration
		want     string
	}{
		{secondID, strings.TrimSpace(string(boot)), time.Minute, ""},
		{firstID, strings.TrimSpace(string(boot)), time.Minute, "failed"},
		{secondID, "old", time.Minute, "failed"},
		{secondID, strings.TrimSpace(string(boot)), time.Hour, "failed"},
		{secondID, strings.TrimSpace(string(boot)), -time.Hour, "failed"},
	} {
		put(t, dir, "memtest.window", fmt.Sprintf(`{"containers":{"miner":%q},"boot":%q,"pid":%d}`, test.id, test.boot, os.Getpid()))
		stamp := now.Add(-test.age)
		if err := os.Chtimes(window, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		check(1, test.want)
	}
	put(t, dir, "memtest.window", fmt.Sprintf(`{"containers":{"miner":%q},"boot":%q,"pid":%d,"serving":true}`, secondID, strings.TrimSpace(string(boot)), os.Getpid()))
	now = time.Now()
	check(1, "failed")
	put(t, dir, "memtest.window", "{")
	check(1, "failed")
}

// The producer in hwsend owns the verdict. The webhook never parses its prose.
func TestKitMemoryWebhook(t *testing.T) {
	s := rig(t)
	root := s.install.root
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	put(t, root, "hourly", "{}")
	dest := "https://alerts.example/hook"
	if _, err := s.setAlerts(&dest); err != nil {
		t.Fatal(err)
	}
	var events []alertEvent
	now := time.Now().UTC()
	poll := func(state string, at int64) {
		t.Helper()
		put(t, root, "status", fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"identity":{"id":"dm1card-a"},"card_memory":{"message":"private detail","state":%q,"tested_at":%d}}}`, now.Format(time.RFC3339Nano), state, at))
		s.checkAlerts(context.Background(), func(_ context.Context, _ string, e alertEvent) error { events = append(events, e); return nil })
	}
	poll("passed", now.Unix()-20)
	poll("failed", now.Unix()+60)
	poll("failed", 0)
	poll("not_read", now.Unix()-18)
	if len(events) != 0 {
		t.Fatal("no confirmed fault yet")
	}
	poll("failed", now.Unix()-10)
	poll("failed", now.Unix()-10)
	poll("", now.Unix())
	poll("failed", now.Unix()-5)
	poll("passed", now.Unix()-7)
	if len(events) != 1 || events[0].Check != "card_memory" || events[0].State != "failed" {
		t.Fatalf("expected a single memory alert, got %+v", events)
	}
	got := events[0].message()
	for _, word := range []string{"both", "match", "Check", "cooling"} {
		if !strings.Contains(got, word) || strings.Contains(got, "private") {
			t.Errorf("missing %q or unsafe alert: %q", word, got)
		}
	}
	poll("passed", now.Unix())
	if len(events) != 2 || events[1].State != "healthy" || !strings.Contains(events[1].message(), "passed") {
		t.Fatalf("missing recovery: %+v", events)
	}
}

func TestKitDiskPage(t *testing.T) {
	for _, bundled := range []bool{false, true} {
		s := sampleRig(t, 1, false)
		run := s.install.run
		s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
			const budget = `{"message":"At installation, 17 GiB free, 65 GiB needed. Free space and run bash /kit/install.sh."}`
			if args[len(args)-1] == "app-monitor" {
				if !bundled {
					return nil, os.ErrNotExist
				}
				return []byte(`{"schema":1,"status":{"schema":1,"blocks":{}},"local_node_budget":` + budget + `}`), nil
			}
			if args[len(args)-1] == "--json" {
				return []byte(`{"schema":1,"blocks":{"local_node_budget":` + budget + `}}`), nil
			}
			return run(ctx, args...)
		}
		body := exchange(s, "GET", "/?slot=0&view=status", "", "", "", nil).Body.String()
		for _, word := range []string{"17 GiB free", "65 GiB needed", "bash /kit/install.sh"} {
			if !strings.Contains(body, word) {
				t.Errorf("bundled=%t: missing %q", bundled, word)
			}
		}
	}
}
