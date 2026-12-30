//go:build linux

package minerapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEarningPanel(t *testing.T) {
	s := rig(t)
	now := time.Now().UTC()
	fixture := func(blocks string, stamp time.Time) string {
		return fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{%s}}`, stamp.Format(time.RFC3339), blocks)
	}
	for _, tc := range []struct {
		name, blocks, hourly, want string
		offset                     time.Duration
	}{
		{"unregistered", `"registration":{"state":"deferred"}`, "", "Registration has not completed.", 0},
		{"node behind", `"identity":{"id":"dm1card-a"}`, `{"id":"C2","state":"ko"}`, "The node has not caught up.", 0},
		{"engine", `"identity":{"id":"dm1card-a"}`, `{"id":"C7","state":"ko"}`, "The engine failed its answer test.", 0},
		{"disk", `"jobs":{"last_failure":{"at":%d,"reason":"write: no space left on device"}}`, "", "The miner ran out of disk space.", 0},
		{"clock", "", "", "The miner status is dated in the future.", 3 * time.Minute},
		{"kit", `"kit":{"status":{"kit_behind":true,"kit_read_at":%d}}`, "", "A newer kit is available.", 0},
		{"port", `"p2p":{"checked_at":%d,"inbound_status":"outbound only"}`, "", "Peers could not connect to your node.", 0},
		{"judge", `"judge":{"role":"off"}`, "", "Judging is off.", 0},
		{"unread", "", "", "Current earnings are unconfirmed.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := tc.blocks
			if strings.Contains(blocks, "%d") {
				blocks = fmt.Sprintf(blocks, now.Unix())
			}
			put(t, s.install.root, "status", fixture(blocks, now.Add(tc.offset)))
			put(t, s.install.root, "hourly", fmt.Sprintf(`{"miner_id":"dm1card-a","generated_epoch":%d,"checks":[%s]}`, now.Unix(), tc.hourly))
			page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
			for _, want := range []string{"Earning status", tc.want, "Next step"} {
				if !strings.Contains(page, want) {
					t.Fatalf("earning panel is missing %q", want)
				}
			}
		})
	}
	t.Run("card missing", func(t *testing.T) {
		put(t, filepath.Join(s.install.root, "bin"), "nvidia-smi", `#!/bin/bash
echo 'No devices were found'
exit 6
`)
		page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
		if !strings.Contains(page, "The installed graphics card was not seen.") {
			t.Fatal("the missing card was not explained")
		}
	})
	page := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
	if !strings.Contains(page, payee) || !strings.Contains(page, "Change payment destination") ||
		!strings.Contains(page, "--wallet") || !strings.Contains(page, "This block released held pay for this miner.") {
		t.Fatal("the destination, terminal command or confirmed earnings are missing")
	}
}

func TestLocalChecksRequireProtectionAndRunFixedCommands(t *testing.T) {
	s := rig(t)
	put(t, s.install.root, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_NODE_MODE=on\nDENDRA_GPU_UUID=\nDENDRA_MINER_ID=card-a")
	run := s.install.run
	var calls []string
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		switch {
		case strings.Contains(call, "selftest"):
			calls = append(calls, call)
			id, measured := "C7", "model: 12 token(s) in 2.0 s; embed: 256 dimensions in 0.1 s"
			if strings.Contains(call, "--quick") {
				id, measured = "C3", "never show these private fixture words"
			}
			return []byte(fmt.Sprintf(`{"schema":1,"tool":"dendra-miner selftest","miner_id":"dm1card-a","rc":1,"checks":[{"id":%q,"state":"ko","measured":%q}]}`, id, measured)), &processExit{1}
		case strings.HasSuffix(call, "app-peers"):
			calls = append(calls, call)
			return []byte(`{"incoming":0,"outgoing":3}`), nil
		default:
			return run(ctx, args...)
		}
	}
	c, tab := login(t, s)
	for _, tc := range []struct{ verb, flag, result string }{
		{"health-check", "selftest --json --no-write --deadline-s 20 --quick", "Registration and signing: Failed"},
		{"machine-test", "selftest --json --no-write --deadline-s 20 --only C7,C10", "Inference engine: Failed"},
		{"reachability-test", "app-peers", "No inbound peers were observed."},
	} {
		body := strings.NewReplacer("card-b", "card-a", secondID, firstID, `"slot":1`, `"slot":0`).Replace(cmd(tc.verb))
		before := len(calls)
		refuseUnprotected(t, s, body, c, tab)
		if len(calls) != before {
			t.Fatal("an unprotected request ran " + tc.verb)
		}
		r := exchange(s, "POST", "/action", body, c, tab, nil)
		if r.Code != 200 || !strings.Contains(r.Body.String(), tc.result) || strings.Contains(r.Body.String(), "private fixture words") {
			t.Errorf("%s returned %d %q", tc.verb, r.Code, r.Body.String())
		}
		if len(calls) != before+1 || !strings.Contains(calls[before], tc.flag) || !strings.HasPrefix(calls[before], "exec "+firstID+" ") {
			t.Errorf("%s reached the wrong command: %v", tc.verb, calls)
		}
	}
}

type processExit struct{ code int }

func (e *processExit) Error() string { return "fixture process exit" }
func (e *processExit) ExitCode() int { return e.code }

func refuseUnprotected(t *testing.T, s *server, body, cookie, tab string) {
	t.Helper()
	for _, tc := range []struct {
		cookie, tab string
		mutate      func(*http.Request)
	}{
		{"", "", nil},
		{cookie, "", nil},
		{cookie, tab, func(r *http.Request) { r.Header.Del("Origin") }},
		{cookie, tab, func(r *http.Request) { r.Host = "other.invalid"; r.Header.Set("Origin", "https://other.invalid") }},
	} {
		if got := exchange(s, "POST", "/action", body, tc.cookie, tc.tab, tc.mutate).Code; got != 403 {
			t.Fatalf("unprotected request returned %d: %s", got, body)
		}
	}
	if got := exchange(s, "POST", "/action", strings.Replace(body, `"confirm":true`, `"confirm":false`, 1), cookie, tab, nil).Code; got != 403 {
		t.Fatalf("unconfirmed request returned %d", got)
	}
}

func TestAppAllowsPrivateInterface(t *testing.T) {
	root := t.TempDir()
	put(t, root, "app", "stop before opening a listener")
	var setup *os.PathError
	if err := Serve(root, "192.168.1.4"); !errors.As(err, &setup) || setup.Path != filepath.Join(root, "app") {
		t.Fatal("the private listener did not reach app setup:", err)
	}
}

func TestGPUOffInterruptsRestartWithItsOwnBudget(t *testing.T) {
	s := rig(t)
	slot := filepath.Join(s.install.root, "gpu", "1")
	put(t, slot, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_GPU=on\nDENDRA_GPU_UUID=GPU-b\nDENDRA_MINER_ID=card-b")
	put(t, slot, "dendra-miner.conf", "network=mainnet\njudge=off")
	run := s.install.run
	for _, saturated := range []bool{false, true} {
		put(t, slot, "state", "running")
		starting, release := make(chan struct{}), make(chan struct{})
		s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
			if args[0] == "start" {
				close(starting)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
				}
			}
			return run(ctx, args...)
		}
		c, tab := login(t, s)
		ended := make(chan int, 1)
		go func() { ended <- exchange(s, "POST", "/action", cmd("restart"), c, tab, nil).Code }()
		select {
		case <-starting:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("restart did not reach Docker start")
		}
		if saturated {
			for s.posts.allow(12, time.Minute) {
			}
		}
		r := exchange(s, "POST", "/action", cmd("gpu-off"), c, tab, nil)
		close(release)
		if status := <-ended; r.Code != 204 || status != 409 {
			t.Fatalf("posts exhausted %t: GPU off returned %d and restart returned %d", saturated, r.Code, status)
		}
	}
}

func TestJudgeRequestSurvivesAppReplacement(t *testing.T) {
	s := rig(t)
	root := s.install.root
	kit := filepath.Join(root, "clone", "deploy", "mainnet-miner")
	if err := os.MkdirAll(kit, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, s.access, "kit-clone", filepath.Join(root, "clone"))
	put(t, kit, "control.sh", `set -eu
touch "$RIG/judge-running"
while [ -d "$RIG" ] && [ ! -e "$RIG/judge-release" ]; do sleep 0.01; done
sed -i 's/^judge=.*/judge=off/' "$RIG/dendra-miner.conf"
`)
	if _, err := s.install.queueJudge(context.Background(), 0, firstID, "card-a", "off"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.access, "judge-request.json")); err != nil {
		t.Fatal("the app did not leave a request for the independent worker:", err)
	}
	done := make(chan error, 1)
	go func() { done <- RunJudge(root) }()
	defer func() {
		put(t, root, "judge-release", "")
		if err := <-done; err != nil {
			t.Error(err)
		}
		replacement := installation{root: root, run: docker}
		if got := replacement.judgeResult(); got != "The kit turned the judge off." {
			t.Errorf("replacement app read %q after the worker finished", got)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "judge-running")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not run the queued kit command")
		}
		time.Sleep(10 * time.Millisecond)
	}
	replacement := installation{root: root, run: docker}
	if got := replacement.judgeResult(); !strings.Contains(got, "queued or running") {
		t.Fatal("replacement app lost the running switch:", got)
	}
	if _, err := replacement.queueJudge(context.Background(), 0, firstID, "card-a", "on"); err == nil {
		t.Fatal("replacement app queued a second switch over a running one")
	}
}

func TestJudgeFailureShowsOnlyBoundedSafeOutput(t *testing.T) {
	s := rig(t)
	root := s.install.root
	kit := filepath.Join(root, "clone", "deploy", "mainnet-miner")
	if err := os.MkdirAll(kit, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, s.access, "kit-clone", filepath.Join(root, "clone"))
	put(t, kit, "control.sh", `printf '%s\n' 'the judge memory check failed' 'the judge engine could not start'
printf '%09000d\n' 0
printf '%s\n' 'the judge model download failed' 'the judge model verification failed' 'https://alerts.example/private-webhook-token' >&2
exit 1
`)
	if _, err := s.install.queueJudge(context.Background(), 0, firstID, "card-a", "off"); err != nil {
		t.Fatal(err)
	}
	if err := RunJudge(root); err != nil {
		t.Fatal(err)
	}
	run := s.install.run
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "ps" {
			return nil, nil
		}
		return run(ctx, args...)
	}
	page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if !strings.Contains(page, "The judge engine could not start. The judge model download failed. The judge model verification failed.") {
		t.Fatal("the page did not show the last three safe messages")
	}
	for _, secret := range []string{"private-webhook-token", strings.Repeat("0", 128), "The judge memory check failed."} {
		if strings.Contains(page, secret) {
			t.Fatal("the page included unfiltered or out-of-range command output")
		}
	}
}

func TestRoleControlsRequireProtectionAndUseInstalledCommands(t *testing.T) {
	s := rig(t)
	root := s.install.root
	slot := filepath.Join(root, "gpu", "1")
	put(t, slot, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_GPU=on\nDENDRA_GPU_UUID=GPU-b\nDENDRA_MINER_ID=card-b")
	put(t, slot, "dendra-miner.conf", "network=mainnet\njudge=off")
	clone := filepath.Join(root, "fixture-clone")
	kit := filepath.Join(clone, "deploy", "mainnet-miner")
	if err := os.MkdirAll(kit, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "app"), "kit-clone", clone)
	put(t, kit, "control.sh", `#!/bin/bash
set -eu
[ "$#" = 4 ] && [ "$1" = --dir ] && [ "$2" = "$(dirname "$RIG")" ] && [ "$3" = judge ]
printf '%s\n' "$4" >> "$RIG/role-calls"
sed -i "s/^judge=.*/judge=$4/" "$RIG/dendra-miner.conf"
`)
	c, tab := login(t, s)
	for _, verb := range []string{"gpu-off", "gpu-on", "judge-off", "judge-on"} {
		body := cmd(verb)
		judge := strings.HasPrefix(verb, "judge-")
		if judge {
			body = strings.NewReplacer("card-b", "card-a", secondID, firstID, `"slot":1`, `"slot":0`).Replace(body)
		}
		refuseUnprotected(t, s, body, c, tab)
		r := exchange(s, "POST", "/action", body, c, tab, nil)
		if judge {
			if r.Code != 200 || !strings.Contains(r.Body.String(), "Judge switch queued") {
				t.Fatalf("%s returned %d %q", verb, r.Code, r.Body.String())
			}
			if err := RunJudge(root); err != nil {
				t.Fatal(err)
			}
			page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
			if !strings.Contains(page, "The kit turned the judge "+strings.TrimPrefix(verb, "judge-")+".") {
				t.Fatalf("the kit has not confirmed %s", verb)
			}
		} else if r.Code != 204 {
			t.Errorf("%s returned %d %q", verb, r.Code, r.Body.String())
		}
	}
	got, _ := os.ReadFile(filepath.Join(root, "role-calls"))
	if string(got) != "off\non\n" {
		t.Errorf("kit ran unexpected judge changes: %q", got)
	}
	got, _ = os.ReadFile(filepath.Join(root, "actions"))
	if string(got) != "stop "+secondID+"\nstart "+secondID+"\n" {
		t.Errorf("unexpected GPU actions: %q", got)
	}
	slotZero := strings.NewReplacer("card-b", "card-a", secondID, firstID, `"slot":1`, `"slot":0`)
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a,GPU-b\nDENDRA_NETWORK=mainnet\nDENDRA_GPU=on\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	if r := exchange(s, "POST", "/action", slotZero.Replace(cmd("gpu-off")), c, tab, nil); r.Code != 409 || !strings.Contains(r.Body.String(), "Turn the judge off") {
		t.Errorf("GPU stop with the judge on returned %d %q", r.Code, r.Body.String())
	}
	if r := exchange(s, "POST", "/action", cmd("judge-off"), c, tab, nil); r.Code != 409 {
		t.Errorf("secondary slot changed judge: %d", r.Code)
	}
}

func TestAlertDialChecksResolvedAddress(t *testing.T) {
	control := alertDialer().Control
	if control == nil {
		t.Fatal("no check on resolved addresses")
	}
	for _, address := range []string{"127.0.0.7:443", "[::1]:443", "[::ffff:169.254.169.254]:443", "[fe80::a%eth0]:443",
		"[fd00:ec2::254]:443", "100.100.100.200:443", "0.0.0.0:443", "webhook.invalid:443"} {
		if err := control("tcp", address, nil); err == nil {
			t.Errorf("the dialer accepted %s", address)
		}
	}
	for _, address := range []string{"192.168.1.4:443", "[fd00::1]:443", "203.0.113.1:443"} {
		if err := control("tcp", address, nil); err != nil {
			t.Errorf("the dialer rejected %s: %v", address, err)
		}
	}
}

func TestAlertDestinationRequiresProtectionAndStaysPrivate(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	dest := "https://alerts.example/private-webhook-token"
	body := fmt.Sprintf(`{"verb":"set-alerts","alertURL":%q,"confirm":true}`, dest)
	refuseUnprotected(t, s, body, c, tab)
	path := filepath.Join(s.access, "alerts.env")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an unprotected request wrote alert settings")
	}
	for _, bad := range []string{"http://alerts.example", "https://user:pass@example.com/", "https://alerts.example/#secret",
		"https://localhost./", "https://127.0.0.2/", "https://[::1]/", "https://[::ffff:127.0.0.1]/",
		"https://169.254.169.254/", "https://[fe80::1%25eth0]/", "https://[fd00:ec2::254]/"} {
		r := exchange(s, "POST", "/action", strings.Replace(body, dest, bad, 1), c, tab, nil)
		if r.Code != 409 || strings.Contains(r.Body.String(), bad) {
			t.Errorf("unsafe destination returned %d %q", r.Code, r.Body.String())
		}
	}
	r := exchange(s, "POST", "/action", body, c, tab, nil)
	got, _ := os.ReadFile(path)
	if r.Code != 200 || !strings.Contains(string(got), dest) || strings.Contains(r.Body.String(), dest) {
		t.Fatalf("the owner could not save a private destination: %d", r.Code)
	}
	page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if strings.Contains(page, dest) || !strings.Contains(page, "Webhook configured") {
		t.Fatal("the alert status exposed the destination or omitted its state")
	}
	r = exchange(s, "POST", "/action", strings.Replace(body, dest, "", 1), c, tab, nil)
	if r.Code != 200 || strings.Contains(exchange(s, "GET", "/", "", "", "", nil).Body.String(), "Webhook configured") {
		t.Fatal("the owner could not turn alerts off")
	}
}

func TestHealthAlertTransitionsSurviveUnreadingsAndRestart(t *testing.T) {
	s := rig(t)
	root := s.install.root
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	dest := "https://alerts.example/private-webhook"
	if _, err := s.setAlerts(&dest); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Unix()
	report := func(rc int, active bool, at int64, id string) {
		put(t, root, "hourly", fmt.Sprintf(`{"miner_id":%q,"generated_epoch":%d,"rc":%d,"ALERT":%t}`, id, at, rc, active))
	}
	var delivered []alertEvent
	var failedID string
	refuse := true
	send := func(_ context.Context, address string, event alertEvent) error {
		if address != dest || event.Slot != 0 {
			t.Fatal("sent to the wrong destination or reported the wrong slot")
		}
		if refuse {
			failedID = event.ID
			return errors.New("fixture webhook unavailable")
		}
		delivered = append(delivered, event)
		return nil
	}
	poll := func() { s.checkAlerts(context.Background(), send) }
	report(0, false, stamp-30, "dm1card-a")
	poll()
	if failedID != "" || len(delivered) != 0 {
		t.Fatal("initial healthy state sent an alert")
	}
	report(1, true, stamp-20, "dm1card-a")
	poll()
	if failedID == "" || !s.alertFailed.Load() {
		t.Fatal("failed delivery was lost")
	}
	refuse = false
	s = &server{access: s.access, install: installation{root: root, run: docker}}
	poll()
	report(2, false, stamp-19, "dm1card-a")
	poll()
	report(0, false, stamp-18, "another-miner")
	poll()
	report(0, false, stamp-30, "dm1card-a")
	poll()
	if len(delivered) != 1 || delivered[0].State != "failed" || delivered[0].ID != failedID {
		t.Fatalf("delivery retried with another ID or an unread or older report cleared an alert: %+v", delivered)
	}
	report(0, false, stamp-10, "dm1card-a")
	poll()
	poll()
	report(1, true, stamp, "dm1card-a")
	poll()
	if len(delivered) != 3 || delivered[1].State != "healthy" || delivered[2].State != "failed" {
		t.Fatalf("expected one failure, one recovery and one new failure, got %+v", delivered)
	}
	refuse = true
	report(0, false, stamp+1, "dm1card-a")
	poll()
	report(1, true, stamp+2, "dm1card-a")
	poll()
	report(0, false, stamp+3, "dm1card-a")
	poll()
	refuse = false
	poll()
	if len(delivered) != 6 || delivered[3].State != "healthy" || delivered[4].State != "failed" || delivered[5].State != "healthy" {
		t.Fatalf("recovering and failing during a webhook outage lost a transition: %+v", delivered)
	}
}

func TestPeerCountsRequireACompleteRPCReply(t *testing.T) {
	var out strings.Builder
	for _, raw := range []string{
		`{"result":{"n_peers":"1","peers":[{}]}}`,
		`{"result":{"n_peers":"1","peers":[]}}`,
		`{"result":{"peers":[]}}`,
		`{"error":{"code":-1},"result":{"n_peers":"0","peers":[]}}`,
	} {
		if err := writePeerCounts(&out, []byte(raw)); err == nil || out.Len() != 0 {
			t.Fatalf("unreadable peer reply produced counts: %s", raw)
		}
	}
	raw := `{"result":{"n_peers":"2","peers":[{"is_outbound":false},{"is_outbound":true}]}}`
	if err := writePeerCounts(&out, []byte(raw)); err != nil || out.String() != "{\"incoming\":1,\"outgoing\":1}\n" {
		t.Fatalf("read %q, error %v", out.String(), err)
	}
}
