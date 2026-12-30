//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testHost = "127.0.0.1:47860"

var firstID = strings.Repeat("a", 64)
var secondID = strings.Repeat("b", 64)
var owner = "dendra1" + strings.Repeat("p", 38)
var operator = "dendra1" + strings.Repeat("q", 38)
var payee = "dendra1" + strings.Repeat("z", 38)

func put(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func rig(t *testing.T) *server {
	t.Helper()
	root := t.TempDir()
	second := filepath.Join(root, "gpu", "1")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{second, bin, filepath.Join(root, "app")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a,GPU-b\nDENDRA_APP_RELEASE=v1.0.2\nDENDRA_AUTO_UPDATE=1\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	put(t, second, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-b\nDENDRA_MINER_ID=card-b")
	now := time.Now().UTC().Format(time.RFC3339)
	put(t, root, ".kit-update.lock", "")
	put(t, root, "kit-update.last", now)
	put(t, root, "kit-update.result", "result=updated\ncandidate=v1.0.2\nat="+now)
	for n, dir := range []string{root, second} {
		name := []string{"card-a", "card-b"}[n]
		put(t, dir, "state", "running")
		put(t, dir, "dendra-miner.conf", "network=mainnet\nmodels=text-8gb\nlocal_node=tcp://127.0.0.1:26657\njudge=on")
		put(t, dir, "mounts", fmt.Sprintf(`[{"Source":%q,"Destination":"/data/config/dendra-miner.conf"}]|["run","--id",%q]`, filepath.Join(dir, "dendra-miner.conf"), name))
		put(t, dir, "status", fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"identity":{"id":"dm1%s","address":%q,"active_node":"https://node.invalid/rpc"},"registration":{"state":"registered"},"presence":{"result":"proven","at":%d},"judge":{"role":"off","judge_declaration":{"read":{"declared":false}}},"hardware":{"outcome":"sent"},"models":{"declared":["text-8gb"]}}}`, now, name, operator, time.Now().Unix()))
		put(t, dir, "hourly", fmt.Sprintf(`{"miner_id":"dm1%s","generated_epoch":%d,"rc":1,"ALERT":true,"summary":{"ko":1,"unmeasured":0},"checks":[{"name":"Registry","state":"ko"}]}`, name, time.Now().Unix()))
	}
	put(t, root, "tip", fmt.Sprintf(`{"node_info":{"network":"dendra"},"sync_info":{"latest_block_time":%q,"latest_block_height":"48","catching_up":false}}`, now))
	put(t, root, "reg", fmt.Sprintf(`{"miner":{"miner_id":"dm1card-b","creator":%q,"operator":%q,"payout_address":%q,"stake":"12345678"}}`, owner, operator, payee))
	put(t, root, "job", fmt.Sprintf(`{"job":{"job_id":"job7","miner_id":"dm1card-b","client":%q,"state":"settled+resolved","slash_records":[{"miner_id":"dm1card-b","amount":"789001","held_pay_forfeited":"13001"},{"miner_id":"dm1card-a","amount":"999999999"}]}}`, operator))
	var events []map[string]any
	event := func(name string, a map[string]string) {
		var attrs []map[string]string
		for k, v := range a {
			attrs = append(attrs, map[string]string{"key": k, "value": v})
		}
		events = append(events, map[string]any{"type": name, "attributes": attrs})
	}
	event("transfer", map[string]string{"sender": "dendra1tkdp0jmsh9en4twqwwjycgvgn5enykr5qshcfw", "recipient": payee, "amount": "4500000udndr"})
	event("held_pay_queued", map[string]string{"miner_id": "dm1card-b", "amount_udndr": "600001"})
	event("held_pay_queued", map[string]string{"miner_id": "dm1card-a", "amount_udndr": "999999999"})
	event("held_pay_paid", map[string]string{"miner_id": "dm1card-b", "recipient": operator, "amount_udndr": "4100001"})
	event("held_pay_staked", map[string]string{"miner_id": "dm1card-b", "amount_udndr": "3200001"})
	event("held_pay_forfeited", map[string]string{"miner_id": "dm1card-b", "amount_udndr": "700001"})
	event("audit_clawback", map[string]string{"miner_id": "dm1card-b", "refunded": "800001", "slashed": "900001", "job_id": "job7"})
	raw, _ := json.Marshal(map[string]any{"height": "48", "txs_results": nil, "finalize_block_events": events})
	put(t, root, "block", string(raw))
	put(t, bin, "nvidia-smi", "#!/bin/sh\necho 'Bench GPU, 16384'\n")
	if err := os.Chmod(filepath.Join(bin, "nvidia-smi"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, bin, "docker", `#!/bin/bash
set -eu
d="$RIG"
case "$1" in
 ps) [[ "$*" == *"label=com.docker.compose.oneoff=False"* ]] || exit 1
     if [[ "$*" == *" --format "* ]]; then
       printf '%s|dendra-miner-mainnet\n%s|dendra-miner-mainnet-g1\n' "$(printf %064d 0 | tr 0 a)" "$(printf %064d 0 | tr 0 b)"
       exit
     fi
     case " $* " in *" label=com.docker.compose.project=dendra-miner-mainnet-g1 "*) printf %064d 0 | tr 0 b ;;
     *" label=com.docker.compose.project=dendra-miner-mainnet "*) printf %064d 0 | tr 0 a ;; *) exit 1;; esac; exit ;;
 inspect) if [[ "$2" == --type ]]; then
   for id in "${@:6}"; do
     case "$id" in a*) d="$RIG";; b*) d="$RIG/gpu/1";; *) exit 1;; esac
     printf '%s|/miner-%s|2020-01-01T00:00:00Z|%s|%s\n' "$id" "${id:0:1}" "$(cat "$d/mounts")" "$(cat "$d/state")"
   done
   exit
 fi
 id="${!#}" ;; exec) id="$2" ;; start|stop) id="$2" ;; logs) id="${!#}" ;; *) exit 1 ;;
esac
case "$id" in a*) ;; b*) d="$RIG/gpu/1";; *) exit 1;; esac
case "$1" in
 inspect) printf '%s|%s' "$(cat "$d/mounts")" "$(cat "$d/state")"; case "$*" in *StartedAt*) printf '|2000-01-01T00:00:00Z' ;; esac ;;
 start|stop) echo "$1 $id" >> "$RIG/actions"; if [ "$1" = start ];then echo running > "$d/state";else echo exited > "$d/state";fi ;;
 logs) [[ "$*" == *"--tail 40"* ]] || exit 1
 printf '2026-01-01T10:00:00Z [daemon] secret words never sent\n' ;;
 exec) shift 2
 case "$*" in
  *"dendra-miner stake read") cat "$d/stake-read";;
  *"dendra-miner stake add "*|*"dendra-miner stake withdraw "*) echo "$*" >> "$RIG/stake-calls"; cat "$d/stake-reply";;
  *"status --json") cat "$d/status";; *"status --hourly") cat "$d/hourly";;
  "dendrad status --node https://node.invalid/rpc") cat "$RIG/tip";;
  "dendrad query block-results 48 "*) cat "$RIG/block";;
  *"app-held https://node.invalid/rpc 48 job7") echo '{"amount":1111111}';;
  *) [[ "$*" == *"--height 48"* && "$*" == *"--node https://node.invalid/rpc"* ]] || exit 1
    case "$*" in *"get-miner dm1card-b "*) cat "$RIG/reg";; *"get-job job7 "*) cat "$RIG/job";;
     *"required-stake "*) echo '{"at_time":"123","required_stake_udndr":"1000000"}';;
     *"bank balance "*) echo '{"balance":{"denom":"udndr","amount":"89000001"}}';; *) exit 1;; esac;;
 esac;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("RIG", root)
	s := &server{install: installation{root: root, run: docker}, host: testHost, access: filepath.Join(root, "app"), secret: random(), workers: make(chan struct{}, 2)}
	if err := s.rotate(); err != nil {
		t.Fatal(err)
	}
	return s
}
func exchange(s *server, method, path, body, cookie, tab string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://"+testHost+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Origin", "https://"+testHost)
	r.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	if tab != "" {
		r.Header.Set("X-Dendra-Tab", tab)
	}
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func login(t *testing.T, s *server) (string, string) {
	t.Helper()
	ticket := s.ticket
	r := exchange(s, "POST", "/session", fmt.Sprintf(`{"token":%q}`, ticket), "", "", nil)
	if r.Code != 200 {
		t.Fatal(r.Code)
	}
	c := r.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || s.ticket == ticket {
		t.Fatal("session protection lost")
	}
	return c.Name + "=" + c.Value, r.Body.String()
}
func cmd(verb string) string {
	return fmt.Sprintf(`{"name":"card-b","cid":%q,"slot":1,"verb":%q,"confirm":true}`, secondID, verb)
}
func TestInstalledMinerViews(t *testing.T) {
	s := rig(t)
	for _, tc := range []struct {
		view string
		want []string
	}{{"status", []string{"card-b", "tcp://127.0.0.1:26657", "https://node.invalid/rpc", "registered", "Proven ", "Seat declared", "false", "Failed", "Registry"}}, {"earnings&job=job7", []string{owner, payee, operator, "12.345678 DNDR", "89.000001 DNDR", "4.5 DNDR", "4.100001 DNDR", "3.200001 DNDR", "0.600001 DNDR", "0.700001 DNDR", "0.800001 DNDR", "0.900001 DNDR", "1.111111 DNDR", "0.789001 DNDR", "0.013001 DNDR", "settled&#43;resolved"}}, {"logs", []string{"Miner activity"}}, {"updates", []string{"v1.0.2", "Updated", "current"}}} {
		r := exchange(s, "GET", "/?slot=1&view="+tc.view, "", "", "", nil)
		if r.Code != 200 {
			t.Fatal(r.Code)
		}
		for _, want := range tc.want {
			if !strings.Contains(r.Body.String(), want) {
				t.Fatalf("%s missing %s: %s", tc.view, want, r.Body)
			}
		}
		if strings.Contains(r.Body.String(), "secret words") || strings.Contains(r.Body.String(), "999.999999 DNDR") {
			t.Fatal("foreign or private data displayed")
		}
	}
}

func TestRelayQueueWarningInDashboardAndAlerts(t *testing.T) {
	s := rig(t)
	root := s.install.root
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	dest := "https://alerts.example/webhook"
	if _, err := s.setAlerts(&dest); err != nil {
		t.Fatal(err)
	}
	var sent []alertEvent
	send := func(_ context.Context, _ string, e alertEvent) error {
		sent = append(sent, e)
		return nil
	}
	now := time.Now().UTC()
	put(t, root, "hourly", fmt.Sprintf(`{"miner_id":"dm1card-a","generated_epoch":%d,"rc":1,"ALERT":true}`, now.Add(-time.Minute).Unix()))
	poll := func(at time.Time, reading string) string {
		put(t, root, "status", fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"identity":{"id":"dm1card-a"},"jobs":{"relay_poll":{"at":%d,%s}}}}`,
			at.Format(time.RFC3339Nano), at.Unix(), reading))
		s.checkAlerts(context.Background(), send)
		return exchange(s, "GET", "/?slot=0&view=status", "", "", "", nil).Body.String()
	}
	bad := `"error":"relay returned HTTP 503","warning":"The relay queue returned HTTP 503."`
	body := poll(now.Add(-40*time.Second), `"error":"relay returned HTTP 503"`)
	if strings.Contains(body, "HTTP 503") || len(sent) != 1 || sent[0].Check != "" {
		t.Fatalf("a relay error before the warning reached the dashboard or webhook: %+v", sent)
	}
	body = poll(now.Add(-30*time.Second), bad)
	if !strings.Contains(body, "Relay queue") || !strings.Contains(body, "HTTP 503") ||
		!strings.Contains(body, "assigned jobs") || !strings.Contains(body, "try again") {
		t.Fatal("the app did not show the relay problem and the next step")
	}
	poll(now.Add(-20*time.Second), bad)
	poll(now.Add(-10*time.Second), `"error":"relay transport failed"`)
	if len(sent) != 2 || sent[0].Check != "" || sent[0].State != "failed" || sent[1].Check != relayQueueCheck ||
		sent[1].State != "failed" || !strings.Contains(sent[1].message(), "HTTP 503") || !strings.Contains(sent[1].message(), "try again") {
		t.Fatalf("expected an hourly alert, one relay outage alert and no recovery from an unread queue: %+v", sent)
	}
	body = poll(now, `"requests":0`)
	if strings.Contains(body, "HTTP 503") || len(sent) != 3 || sent[2].Check != relayQueueCheck || sent[2].State != "healthy" ||
		!strings.Contains(sent[2].message(), "read its relay queue again") {
		t.Fatalf("successful empty queue did not clear the alert: %+v", sent)
	}
}

func TestCardSlotBackups(t *testing.T) {
	s := rig(t)
	root := s.install.root
	put(t, root, ".env", "DENDRA_SLOT_CARDS=GPU-a,GPU-b,GPU-c\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID=GPU-a\nDENDRA_MINER_ID=card-a")
	put(t, filepath.Join(root, "gpu", "1"), ".card-slot-paused", "GPU-b\n")
	for slot, message := range []string{"", "Card GPU-b is paused", "Slot 2 is waiting for its settings"} {
		r := exchange(s, "GET", fmt.Sprintf("/?slot=%d", slot), "", "", "", nil)
		body := r.Body.String()
		if r.Code != 200 || !strings.Contains(body, message) {
			t.Errorf("slot %d did not show %q", slot, message)
		}
		if slot != 0 && !strings.Contains(body, `data-cid=""`) {
			t.Errorf("slot %d offered an action for an unavailable card", slot)
		}
		for _, pair := range []string{
			"dendra-mainnet-miner-keys with secrets/keyring-passphrase",
			"dendra-mainnet-g1-miner-keys with gpu/1/secrets/keyring-passphrase",
			"dendra-mainnet-g2-miner-keys with gpu/2/secrets/keyring-passphrase",
		} {
			if !strings.Contains(body, pair) {
				t.Errorf("slot %d did not name %q", slot, pair)
			}
		}
	}
}
func TestCardSlotLabels(t *testing.T) {
	s := rig(t)
	body := exchange(s, "GET", "/?slot=1", "", "", "", nil).Body.String()
	for _, label := range []string{`value="0" >g0</option>`, `value="1" selected>g1</option>`} {
		if !strings.Contains(body, label) {
			t.Errorf("the card selector misses %q", label)
		}
	}
}

func TestUnreadViews(t *testing.T) {
	s := rig(t)
	s.install.run = func(context.Context, ...string) ([]byte, error) { return nil, io.EOF }
	put(t, s.install.root, "kit-update.result", "bad")
	for _, view := range []string{"status", "earnings", "logs", "updates"} {
		r := exchange(s, "GET", "/?view="+view, "", "", "", nil)
		body := r.Body.String()
		if !strings.Contains(body, "<dd>Not read</dd>") || !strings.Contains(body, `data-cid=""`) || strings.Contains(body, "0 DNDR") {
			t.Fatal(view, body)
		}
	}
}
func TestOneIdentityAndLocks(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	root := s.install.root
	for _, path := range []string{root, filepath.Join(root, ".kit-update.lock"), filepath.Join(root, "gpu", "1")} {
		f, err := lock(path, 2)
		if err != nil {
			t.Fatal(err)
		}
		r := exchange(s, "POST", "/action", cmd("restart"), c, tab, nil)
		f.Close()
		if r.Code != 409 {
			t.Fatalf("lock %s returned %d", path, r.Code)
		}
	}
	for _, bad := range []string{strings.Replace(cmd("stop"), secondID, firstID, 1), strings.Replace(cmd("stop"), "card-b", "card-a", 1)} {
		if exchange(s, "POST", "/action", bad, c, tab, nil).Code != 409 {
			t.Fatal("stale confirmation accepted")
		}
	}
	r := exchange(s, "POST", "/action", cmd("restart"), c, tab, nil)
	if r.Code != 204 {
		t.Fatal(r.Code, r.Body.String())
	}
	log, _ := readSmall(filepath.Join(root, "actions"))
	if log != "stop "+secondID+"\nstart "+secondID {
		t.Fatal(log)
	}
	put(t, filepath.Join(root, "gpu", "1"), "mounts", `[{"Source":"/wrong","Destination":"/data/config/dendra-miner.conf"}]|["run","--id","card-b"]`)
	if exchange(s, "POST", "/action", cmd("stop"), c, tab, nil).Code != 409 {
		t.Fatal("wrong mount accepted")
	}
}
func TestEveryActionRequiresSessionAndConfirmation(t *testing.T) {
	s := rig(t)
	old := s.ticket
	c, tab := login(t, s)
	if exchange(s, "POST", "/session", fmt.Sprintf(`{"token":%q}`, old), "", "", nil).Code != 403 {
		t.Fatal("spent token accepted")
	}
	for _, verb := range []string{"start", "restart", "stop"} {
		for _, pair := range [][2]string{{"", ""}, {c, ""}, {"", tab}, {c, "wrong"}} {
			if exchange(s, "POST", "/action", cmd(verb), pair[0], pair[1], nil).Code != 403 {
				t.Fatal(verb, pair)
			}
		}
		if exchange(s, "POST", "/action", strings.Replace(cmd(verb), "true", "false", 1), c, tab, nil).Code != 403 {
			t.Fatal("no confirmation")
		}
	}
	if _, err := os.Stat(filepath.Join(s.install.root, "actions")); !os.IsNotExist(err) {
		t.Fatal("unauthorized Docker action")
	}
}
func TestLocalHostAndOrigin(t *testing.T) {
	s := rig(t)
	s.advertised = "192.168.1.4:47860"
	if got := exchange(s, "GET", "/app.js", "", "", "", func(r *http.Request) {
		r.RemoteAddr = "192.168.1.9:43210"
		r.Host = s.advertised
	}).Code; got != http.StatusOK {
		t.Fatalf("private peer received %d", got)
	}
	// A GET reaches the Host check independently of the POST origin check.
	if got := exchange(s, "GET", "/app.js", "", "", "", func(r *http.Request) {
		r.Host = "another.invalid"
	}).Code; got != http.StatusForbidden {
		t.Fatalf("unexpected Host on a read returned %d", got)
	}
	c, tab := login(t, s)
	for _, change := range []func(*http.Request){func(r *http.Request) { r.Host = "another.invalid" }, func(r *http.Request) { r.RemoteAddr = "203.0.113.1:1234" }, func(r *http.Request) { r.Header.Set("Origin", "null") }, func(r *http.Request) { r.Header.Del("Origin") }, func(r *http.Request) { r.Header.Set("Origin", "https://other.invalid") }, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }} {
		if exchange(s, "POST", "/action", cmd("stop"), c, tab, change).Code != 403 {
			t.Fatal("cross-origin or public request accepted")
		}
	}
	root := t.TempDir()
	put(t, root, "app", "stop before opening a listener")
	for _, ip := range []string{"0.0.0.0", "::", "203.0.113.88", "::ffff:198.51.100.1"} {
		if e := Serve(root, ip); e == nil || !strings.Contains(e.Error(), "private interface") {
			t.Fatal(ip, e)
		}
	}
}
func TestHeadersLimitsAndPriority(t *testing.T) {
	s := rig(t)
	r := exchange(s, "GET", "/app.js", "", "", "", nil)
	for h, want := range map[string]string{"Content-Security-Policy": "frame-ancestors 'none'", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store"} {
		if !strings.Contains(r.Header().Get(h), want) {
			t.Fatal(h)
		}
	}
	if exchange(s, "POST", "/action", strings.Repeat("a", 1025), "", "", nil).Code != 413 {
		t.Fatal("oversize body")
	}
	for n := 0; n < 90; n++ {
		r = exchange(s, "GET", "/app.js", "", "", "", nil)
	}
	if r.Code != 429 {
		t.Fatal("reading rate unbounded")
	}
	c, tab := login(t, s)
	for n := 0; n < 9; n++ {
		r = exchange(s, "POST", "/session", `{"token":"wrong"}`, "", "", nil)
	}
	if r.Code != 429 {
		t.Fatal("unbounded login")
	}
	for n := 0; n < 12; n++ {
		s.posts.allow(12, time.Minute)
	}
	if r = exchange(s, "POST", "/action", cmd("start"), c, tab, nil); r.Code != 429 {
		t.Fatal("unbounded actions")
	}
	if r = exchange(s, "POST", "/action", cmd("stop"), c, tab, nil); r.Code != 204 {
		t.Fatal("start exhausted stop budget")
	}
	if err := os.Remove(filepath.Join(s.install.root, "actions")); err != nil {
		t.Fatal(err)
	}
	s.posts.at = time.Now().Add(-time.Minute)
	old := s.install.run
	entered := make(chan struct{})
	var stopped atomic.Int32
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "stop" && stopped.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return old(ctx, args...)
	}
	ended := make(chan int, 1)
	go func() { ended <- exchange(s, "POST", "/action", cmd("restart"), c, tab, nil).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not enter Docker")
	}
	if r = exchange(s, "POST", "/action", cmd("stop"), c, tab, nil); r.Code != 204 {
		t.Fatal(r.Code, r.Body.String())
	}
	if <-ended != 409 {
		t.Fatal("restart survived stop")
	}
	log, _ := readSmall(filepath.Join(s.install.root, "actions"))
	if log != "stop "+secondID {
		t.Fatal(log)
	}
}

func TestUnreliableChainAndStatus(t *testing.T) {
	s := rig(t)
	root := s.install.root
	for _, tip := range []string{
		`{"node_info":{"network":"wrong"},"sync_info":{"catching_up":false,"latest_block_height":"48","latest_block_time":"NOW"}}`,
		`{"node_info":{"network":"dendra"},"sync_info":{"catching_up":true,"latest_block_height":"48","latest_block_time":"NOW"}}`,
		`{"node_info":{"network":"dendra"},"sync_info":{"catching_up":false,"latest_block_height":"48","latest_block_time":"2000-01-01T00:00:00Z"}}`,
	} {
		put(t, root, "tip", strings.Replace(tip, "NOW", time.Now().UTC().Format(time.RFC3339), 1))
		body := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
		if strings.Contains(body, " DNDR") || !strings.Contains(body, "<dd>Not read</dd>") {
			t.Fatal(body)
		}
	}
	dir := filepath.Join(root, "gpu", "1")
	put(t, dir, "status", `{"schema":1,"written_at":"2000-01-01T00:00:00Z","blocks":{"identity":{"id":"dm1card-b","active_node":"https://node.invalid/private-token"}}}`)
	put(t, dir, "hourly", `{"miner_id":"dm1other","rc":0,"generated_epoch":10}`)
	body := exchange(s, "GET", "/?slot=1", "", "", "", nil).Body.String()
	if strings.Contains(body, "private-token") || strings.Contains(body, "Healthy") || !strings.Contains(body, "(stale)") {
		t.Fatal(body)
	}
	put(t, dir, "state", "unreadable")
	if !strings.Contains(exchange(s, "GET", "/?slot=1", "", "", "", nil).Body.String(), `data-cid=""`) {
		t.Fatal("unknown Docker state enabled controls")
	}
}
func TestServiceLogsAndWorkerLimit(t *testing.T) {
	s := rig(t)
	original := s.install.run
	serviceID := strings.Repeat("c", 64)
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		switch {
		case args[0] == "ps" && strings.Contains(strings.Join(args, " "), "service=node"):
			if !strings.Contains(strings.Join(args, " "), "project=dendra-miner-mainnet-g1 ") {
				t.Fatal(args)
			}
			return []byte(serviceID), nil
		case args[0] == "logs":
			if strings.Join(args, " ") != "logs --timestamps --tail 40 "+serviceID {
				t.Fatal(args)
			}
			return []byte("2000-01-01T01:02:03Z [node] sensitive fixture\n"), nil
		}
		return original(ctx, args...)
	}
	body := exchange(s, "GET", "/?slot=1&view=logs&service=node", "", "", "", nil).Body.String()
	if !strings.Contains(body, "Node selection") || strings.Contains(body, "sensitive fixture") {
		t.Fatal(body)
	}
	for len(s.workers) < cap(s.workers) {
		s.workers <- struct{}{}
	}
	if r := exchange(s, "GET", "/?slot=1", "", "", "", nil); r.Code != 429 {
		t.Fatal(r.Code)
	}
}

func TestUpdateDatesAndUnreadCandidate(t *testing.T) {
	s := rig(t)
	root := s.install.root
	visit := filepath.Join(root, "kit-update.last")
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(visit, old, old); err != nil {
		t.Fatal(err)
	}
	put(t, root, "kit-update.result", "result=refused\ncandidate=unknown\nat="+time.Now().UTC().Format(time.RFC3339))
	body := exchange(s, "GET", "/?view=updates", "", "", "", nil).Body.String()
	for _, want := range []string{"(stale)", "(current)", "Verification or precondition refused", "Verified eligible release</dt><dd>Not read</dd>"} {
		if !strings.Contains(body, want) {
			t.Fatal(want, body)
		}
	}
	if err := os.Remove(visit); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(exchange(s, "GET", "/?view=updates", "", "", "", nil).Body.String(), "No scheduled visit recorded") {
		t.Fatal("missing visit")
	}
}
