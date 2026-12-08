package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
)

func TestStatusReadsHourlyHealth(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "miner-health.last.json"), []byte(`{"schema":1,"rc":1,"ALERT":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := statusCLI([]string{"--file", filepath.Join(dir, "status.json"), "--hourly"}); got != exitStopped {
		t.Fatalf("status --hourly exit = %d, want %d", got, exitStopped)
	}
}

func TestHiveStatsReadsTheGoHourlyReport(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	doc := `{"schema":1,"rc":1,"generated_epoch":` + strconv.FormatInt(time.Now().Unix(), 10) + `,"schedule_period_s":3600,"summary":{"ok":3,"ko":1,"unmeasured":0,"checks":4},"ALERT":true}`
	script := "#!/bin/sh\nif [ \"$1\" = ps ]; then echo fixture; fi\nif [ \"$4\" = status ] && [ \"$5\" = --hourly ]; then echo '" + doc + "'; fi\n"
	if err := os.WriteFile(docker, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.Command("bash", "-c", `source ../../../deploy/hiveos/dendra/h-stats.sh; printf '%s' "$stats"`)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "health fail 0m ALERT") {
		t.Fatalf("HiveOS stats = %s (%v), want health fail 0m ALERT", out, err)
	}
}

func TestExitRequiresAnExplicitAction(t *testing.T) {
	run := verbs["exit"]
	if run == nil {
		t.Fatal("exit verb was not registered")
	}
	if got := run(nil); got != exitRefused {
		t.Fatalf("bare exit returned %d and should refuse", got)
	}
}

func TestHourlyHealthWritesAndSendsStandingAlert(t *testing.T) {
	s, err := config.Parse("miner.conf", []byte("alert_url=http://localhost:9292/alert\n"))
	if err != nil {
		t.Fatal(err)
	}
	path := hourlyHealthPath(filepath.Join(t.TempDir(), "status.json"))
	count := 0
	send := func(url string, body []byte) error {
		count++
		if url != s.AlertURL {
			t.Fatalf("alert URL = %q, want %q", url, s.AlertURL)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil || payload["ALERT"] != true || payload["checks"] != nil {
			t.Fatalf("alert payload = %s (%v)", body, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("alert sent before the local report: %v", err)
		}
		return errors.New("webhook unavailable")
	}
	r := &selftest.Report{Schema: 1, MinerID: "dm1bench", GeneratedEpoch: 123, Summary: map[string]int{"checks": 1}}
	for _, tc := range []struct {
		rc, wantRC, posts int
		alert             bool
	}{{selftest.ExitKO, 1, 1, true}, {selftest.ExitUnmeasured, 2, 1, true}, {selftest.ExitOK, 0, 1, false}} {
		r.RC = tc.rc
		r.Checks = []selftest.Result{{Name: "miner disk", State: selftest.KO}}
		err := recordHourlyHealth(path, s.AlertURL, r, send)
		if (err != nil) != (tc.rc == selftest.ExitKO) {
			t.Fatalf("record with rc %d returned %v", tc.rc, err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			RC     int  `json:"rc"`
			Period int  `json:"schedule_period_s"`
			Alert  bool `json:"ALERT"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.RC != tc.wantRC || doc.Period != 3600 || doc.Alert != tc.alert || count != tc.posts {
			t.Fatalf("report rc %d = %s (%v), posts = %d", tc.rc, raw, err, count)
		}
	}
}

func TestHourlyHealthNotifiesOncePerCause(t *testing.T) {
	path := hourlyHealthPath(filepath.Join(t.TempDir(), "status.json"))
	posts := 0
	send := func(string, []byte) error {
		posts++
		return nil
	}
	disk := diskVerdict("miner state disk", 10<<30, 12, "free space")
	less := diskVerdict(disk.Name, 9<<30, 12, "free space")
	unknown := selftest.Result{Name: disk.Name, State: selftest.Unmeasured}
	recovered := diskVerdict(disk.Name, 12<<30, 12, "free space")
	node := diskVerdict("local node disk", 10<<30, 20, "free space")
	for _, step := range []struct {
		checks []selftest.Result
		posts  int
	}{
		{[]selftest.Result{disk}, 1},
		{[]selftest.Result{less}, 1},
		{[]selftest.Result{unknown}, 1},
		{[]selftest.Result{less}, 1},
		{[]selftest.Result{less, node}, 2},
		{[]selftest.Result{less}, 2},
		{[]selftest.Result{recovered}, 2},
		{[]selftest.Result{less}, 3},
	} {
		report := &selftest.Report{Checks: step.checks, RC: selftest.Aggregate(step.checks)}
		if err := recordHourlyHealth(path, "webhook", report, send); err != nil || posts != step.posts {
			t.Fatalf("checks %+v: %d posts, want %d (%v)", step.checks, posts, step.posts, err)
		}
	}
}

func TestUnreadHourlyAlertPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health")
	for _, old := range []string{"{", `{"rc":1}`, `{"ALERT":null}`} {
		if err := os.WriteFile(path, []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		err := recordHourlyHealth(path, "", &selftest.Report{RC: selftest.ExitUnmeasured}, nil)
		b, _ := os.ReadFile(path)
		if err == nil || string(b) != old {
			t.Errorf("unread prior alert overwritten: %q, err %v", b, err)
		}
	}
}

type healthTransport func(*http.Request) (*http.Response, error)

func (f healthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestHourlyCapacityInventoryIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, capacity.InventoryName)
	env := selftest.Env{config.CapacityURLEnv: "https://registry.example", "DENDRA_SIGN_KEY": "dm1bench"}
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = healthTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"nodes":[{"node_id":"rig-7","registered_onchain":true,"stale":false}]}`)), Header: make(http.Header)}, nil
	})
	for _, tc := range []struct{ inv, want string }{{`{"gpu_count":1,"node_id":"rig-7"}`, selftest.OK}, {"{", selftest.Unmeasured}} {
		if err := os.WriteFile(path, []byte(tc.inv), 0600); err != nil {
			t.Fatal(err)
		}
		opts := hourlyOptions(selftest.Options{Keydir: dir, NodeID: "dm1bench", Only: map[string]bool{"C8": true}}, env, &config.Network{Node: "https://signed.example"}, nil)
		r := selftest.Run(context.Background(), opts, env)
		if len(r.Checks) != 1 || r.Checks[0].State != tc.want {
			t.Errorf("inventory %q: C8 %+v", tc.inv, r.Checks)
		}
	}
}

func TestHourlySyncUsesSignedReference(t *testing.T) {
	const reference = "https://signed.example"
	const override = "https://custom.example"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\necho '{\"params\":{\"avail_deadline_blocks\":\"3\"}}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = healthTransport(func(r *http.Request) (*http.Response, error) {
		h := 42
		if r.URL.Host == "signed.example" {
			h = 52
		}
		b := fmt.Sprintf(`{"result":{"sync_info":{"latest_block_height":"%d","catching_up":false}}}`, h)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b)), Header: make(http.Header)}, nil
	})
	env := selftest.Env{config.NodeEnv: override}
	opts := hourlyOptions(selftest.Options{Keydir: t.TempDir(), Only: map[string]bool{"C2": true}}, env, &config.Network{Node: reference}, nil)
	r := selftest.Run(context.Background(), opts, env)
	if len(r.Checks) != 1 || r.Checks[0].State != selftest.KO || !strings.Contains(r.Checks[0].Measured, "10 block(s) behind") {
		t.Fatalf("C2 compared wrong heights: %+v", r.Checks)
	}
}

func TestDanglingHourlyAlertIsUnread(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "health")
	if err := os.Symlink(filepath.Join(dir, "offline"), path); err != nil {
		t.Fatal(err)
	}
	err := recordHourlyHealth(path, "", &selftest.Report{RC: selftest.ExitUnmeasured}, nil)
	if _, linkErr := os.Readlink(path); err == nil || linkErr != nil {
		t.Fatalf("unread alert link was replaced: %v, %v", err, linkErr)
	}
}
