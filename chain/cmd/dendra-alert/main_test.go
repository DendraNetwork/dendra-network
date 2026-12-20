package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Everything here runs against local test servers and temporary directories. A webhook in these tests
// is a loopback URL; the real host names are only used as strings for validateWebhook.

type fixture struct {
	t        *testing.T
	home     string
	dir      string
	app      *app
	srv      *httptest.Server
	hook     *httptest.Server
	mu       sync.Mutex
	clock    time.Time
	rpc      func() (int, string)
	capacity func() (int, string)
	status   func() (int, string)
	proof    func() (int, string)
	block    func(height string) (int, string)
	hookCode int
	posted   []string
	reached  int
	docker   map[string]string
}

func rpcJSON(height, ts string, catching bool) string {
	return fmt.Sprintf(`{"result":{"sync_info":{"latest_block_height":%q,"latest_block_time":%q,"catching_up":%v}}}`, height, ts, catching)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, hookCode: 204, docker: map[string]string{}}
	f.home = t.TempDir()
	f.dir = filepath.Join(f.home, ".dendra-alert")
	f.clock = time.Date(2026, 10, 24, 6, 0, 0, 0, time.UTC)
	f.rpc = func() (int, string) { return 200, rpcJSON("100", f.clock.Format(time.RFC3339Nano), false) }
	f.capacity = func() (int, string) { return 200, `{"verified":{"live_nodes":4,"kit_versions":{"3":4}}}` }
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[]}` }
	// The snapshot is always built twenty seconds before the clock of the fixture, so that a test that moves the
	// clock does not turn the feed old. A test of the proof check sets its own feed.
	f.block = func(string) (int, string) { return 404, "{}" } // a test of the interval check serves its blocks
	f.proof = func() (int, string) {
		return 200, strings.Replace(proofJSON, `"snapshot_generated_at":1792821480`,
			fmt.Sprintf(`"snapshot_generated_at":%d`, f.clock.Add(-20*time.Second).Unix()), 1)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var code int
		var body string
		switch r.URL.Path {
		case "/rpc/status":
			code, body = f.rpc()
		case "/capacity":
			code, body = f.capacity()
		case "/programme/status":
			code, body = f.status()
		case "/proof":
			code, body = f.proof()
		case "/rpc/block":
			code, body = f.block(r.URL.Query().Get("height"))
		default:
			code, body = 404, "{}"
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	f.hook = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reached++
		b, _ := io.ReadAll(r.Body)
		if f.hookCode == 204 {
			var m struct {
				Content string `json:"content"`
				Allowed struct {
					Parse []string `json:"parse"`
				} `json:"allowed_mentions"`
			}
			if err := json.Unmarshal(b, &m); err != nil || m.Allowed.Parse == nil || len(m.Allowed.Parse) != 0 {
				f.t.Errorf("message body does not carry an empty mention list: %s", b)
			}
			f.posted = append(f.posted, m.Content)
		}
		w.WriteHeader(f.hookCode)
	}))
	t.Cleanup(f.hook.Close)
	env := map[string]string{
		"HOME":       f.home,
		setDiskPath:  f.home,
		setRPC:       f.srv.URL + "/rpc",
		setCapacity:  f.srv.URL + "/capacity",
		setProgramme: f.srv.URL + "/programme",
		setProof:     f.srv.URL + "/proof",
		setPayoutDir: filepath.Join(f.home, "payout"),
		setEnvFile:   filepath.Join(f.home, "env"),
		// The board tests feed the proof feed snapshots dated by constants, whatever the clock says: the
		// proof check is off in the fixture, and the tests of that check turn it on with proofOn.
		setSkip:                  "proof,interval",
		"DENDRA_ALERT_TEST_NONE": "",
	}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	f.app = newApp(cfg, io.Discard)
	f.app.nodeRoot = f.home
	f.app.allowLoopback = true
	// A disk with plenty of room, so that the disk check, which every pass runs, says nothing; its own tests inject theirs.
	f.app.statfs = func(string) (diskStat, error) {
		return diskStat{device: 1, blockSize: 4096, blocks: 1 << 28, free: 1 << 27, avail: 1 << 27}, nil
	}
	f.app.procRoot = filepath.Join(f.home, "proc")
	f.app.cgroupRoot = filepath.Join(f.home, "cgroup")
	f.app.now = func() time.Time { return f.clock }
	f.app.runCmd = f.runDocker
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(f.dir, "webhook"), []byte(f.hook.URL+"/hook\n"), 0o600)
	return f
}

func (f *fixture) runDocker(_ context.Context, name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	for prefix, out := range f.docker {
		if strings.HasPrefix(key, prefix) {
			if strings.HasPrefix(out, "ERR:") {
				return nil, errors.New(out[4:])
			}
			return []byte(out), nil
		}
	}
	if strings.HasPrefix(key, "docker ps -a -q --filter label=com.docker.compose.project=dendra-bot") {
		return nil, nil // the Discord bot is not deployed unless a test says otherwise
	}
	if strings.HasPrefix(key, memoryJournal) {
		return nil, nil // the kernel journal is empty unless a test records a kill
	}
	if strings.HasPrefix(key, "docker events --filter type=container --filter event=oom ") {
		return nil, nil // no intermediate Compose container unless a test records one
	}
	return nil, fmt.Errorf("unexpected command %q", key)
}

func (f *fixture) setConfig(m map[string]string) {
	f.t.Helper()
	env := map[string]string{
		"HOME": f.home, setRPC: f.srv.URL + "/rpc", setCapacity: f.srv.URL + "/capacity",
		setProgramme: f.srv.URL + "/programme", setPayoutDir: filepath.Join(f.home, "payout"),
		setEnvFile: filepath.Join(f.home, "env"), setProof: f.srv.URL + "/proof", setSkip: "proof,interval",
	}
	for k, v := range m {
		env[k] = v
	}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		f.t.Fatal(err)
	}
	f.app.cfg = cfg
}

// proofOn is setConfig with the proof check on, which the fixture leaves off (the interval check stays off).
func (f *fixture) proofOn(m map[string]string) { f.checkOn("interval", m) }

// intervalOn is setConfig with the interval check on, which the fixture leaves off (the proof check stays off).
func (f *fixture) intervalOn(m map[string]string) { f.checkOn("proof", m) }

func (f *fixture) checkOn(stillOff string, m map[string]string) {
	f.t.Helper()
	all := map[string]string{setSkip: stillOff}
	for k, v := range m {
		all[k] = v
	}
	f.setConfig(all)
}

func (f *fixture) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posted...)
}

func (f *fixture) advance(d time.Duration) { f.clock = f.clock.Add(d) }

func (f *fixture) writeEnv(text string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, "env"), []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func contains(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%s: %q does not contain %q", what, got, want)
	}
}

func loadConfig(getenv func(string) string) (config, error) {
	return loadConfigFromEnv(func(name string) (string, bool) {
		value := getenv(name)
		return value, value != ""
	})
}

func TestConfigDefaultsAndPrecedence(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	c, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.dir != filepath.Join(home, ".dendra-alert") || c.stallS != 900 || c.memPercent != 90 || c.unknownN != 3 || c.repeatH != 12 {
		t.Errorf("defaults are not the documented ones: %+v", c)
	}
	os.MkdirAll(c.dir, 0o700)
	os.WriteFile(filepath.Join(c.dir, "settings"), []byte("# comment\nDENDRA_ALERT_STALL_S=120\nDENDRA_ALERT_ACCEPTED_UNGRADED_DAYS=\"0, 1 6\"\nDENDRA_ALERT_SKIP_CHECKS=payout\nDENDRA_ALERT_CHAIN_MEM_PERCENT=88\n"), 0o600)
	env[setMemPercent] = "95"
	c, err = loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.stallS != 120 || c.memPercent != 95 || !c.accepted[6] || !c.accepted[0] || !c.skip["payout"] {
		t.Errorf("file and environment were not read in order: %+v", c)
	}
}

func TestConfigRefusals(t *testing.T) {
	bad := []struct{ name, val string }{
		{setStallS, "0"}, {setStallS, "ten"}, {setMemPercent, "-5"}, {setRepeatH, "0"}, {setUnknownN, "0"},
		{setKitBelowMax, "-1"}, {setAccepted, "3,x"}, {setSkip, "nothing"}, {setRPC, "ftp://x"}, {setEnvFile, "relative/.env"},
	}
	for _, b := range bad {
		env := map[string]string{"HOME": t.TempDir(), b.name: b.val}
		if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s=%q was accepted", b.name, b.val)
		}
	}
	for _, home := range []string{"", "relative"} {
		if _, err := loadConfig(func(k string) string {
			if k == "HOME" {
				return home
			}
			return ""
		}); err == nil {
			t.Errorf("HOME=%q was accepted", home)
		}
	}
	if _, err := parseSettingsFile("DENDRA_ALERT_STALL_S=5\nDENDRA_ALERT_STALL=5\n"); err == nil {
		t.Error("a misspelled setting name was accepted")
	}
	if _, err := parseSettingsFile(setDir + "=/x\n"); err == nil {
		t.Error("the state directory was accepted inside the settings file")
	}
}

func TestMemoryPercentRefusedAtStart(t *testing.T) {
	for _, value := range []string{"49", "100", "ninety", ""} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			env := map[string]string{"HOME": t.TempDir(), setMemPercent: value}
			_, err := loadConfigFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
			if err == nil {
				t.Fatalf("%s=%q was accepted", setMemPercent, value)
			}
			contains(t, "error", err.Error(), setMemPercent)
		})
	}
}

func TestRetiredMemorySettingLogsOnce(t *testing.T) {
	const old = "DENDRA_ALERT_CHAIN_MEM_MIB"
	for _, value := range []string{"not a number", ""} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			f := newMemoryFixture(t, map[string]string{old: value})
			var out bytes.Buffer
			f.app.out = &out
			if code := f.run(); code != 0 {
				t.Fatalf("run with the retired setting exited %d: %s", code, &out)
			}
			const note = old + " is ignored. The memory alert threshold comes from the container's limit."
			if strings.Count(out.String(), note) != 1 {
				t.Errorf("expected one startup note, got %q", out.String())
			}
			if r := f.app.checkMemory(context.Background()); r.Err != nil || len(r.Findings) != 0 {
				t.Errorf("the retired setting changed the reading: %+v", r)
			} else {
				contains(t, "note", r.Note, "alert from 1843 MiB")
			}
		})
	}
}

func TestValidateWebhook(t *testing.T) {
	root := "https://" + "discord.com" + webhookRoot
	good := []string{
		root + "123456789/abcDEF_-ghi",
		"https://canary." + "discord.com" + webhookRoot + "1/t",
		"https://" + "discordapp.com" + webhookRoot + "1/t?thread_id=9",
	}
	for _, g := range good {
		if err := validateWebhook(g, false); err != nil {
			t.Errorf("%q refused: %v", g, err)
		}
	}
	bad := []string{
		"", "not a url", "http://" + "discord.com" + webhookRoot + "1/t",
		"https://example.com" + webhookRoot + "1/t",
		"https://" + "discord.com.evil.example" + webhookRoot + "1/t",
		"https://user@" + "discord.com" + webhookRoot + "1/t",
		"https://" + "discord.com:8443" + webhookRoot + "1/t",
		root + "1", root + "1/t/extra", "https://" + "discord.com" + "/api/other/1/t",
		root + "1/t#frag",
	}
	for _, b := range bad {
		if err := validateWebhook(b, false); err == nil {
			t.Errorf("%q accepted", b)
		}
	}
	if err := validateWebhook("http://127.0.0.1:1/x", false); err == nil {
		t.Error("loopback accepted without the test switch")
	}
	if err := validateWebhook("http://127.0.0.1:1/x", true); err != nil {
		t.Errorf("loopback refused with the test switch: %v", err)
	}
	if err := validateWebhook("http://example.com/x", true); err == nil {
		t.Error("a non-loopback http URL accepted with the test switch")
	}
}

func TestReadWebhookRefusals(t *testing.T) {
	dir := t.TempDir()
	secret := "https://" + "discord.com" + webhookRoot + "424242/SECRETTOKEN"
	if _, err := readWebhook(dir, webhookFile, false); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("an absent file must refuse and say so: %v", err)
	}
	p := webhookPath(dir)
	os.WriteFile(p, []byte(secret+"\n"), 0o644)
	os.Chmod(p, 0o644)
	if _, err := readWebhook(dir, webhookFile, false); err == nil || !strings.Contains(err.Error(), "600") || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("a group-readable file must refuse without the value: %v", err)
	}
	os.Chmod(p, 0o600)
	if got, err := readWebhook(dir, webhookFile, false); err != nil || got != secret {
		t.Errorf("a 600 file must be read: %v", err)
	}
	os.WriteFile(p, []byte(secret+"\nsecond line\n"), 0o600)
	if _, err := readWebhook(dir, webhookFile, false); err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("two lines must refuse without the value: %v", err)
	}
	os.WriteFile(p, []byte("https://example.com/SECRETTOKEN\n"), 0o600)
	if _, err := readWebhook(dir, webhookFile, false); err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("a foreign host must refuse without the value: %v", err)
	}
	os.Remove(p)
	target := filepath.Join(dir, "elsewhere")
	os.WriteFile(target, []byte(secret), 0o600)
	if err := os.Symlink(target, p); err == nil {
		if _, err := readWebhook(dir, webhookFile, false); err == nil {
			t.Error("a symbolic link was followed")
		}
	}
}

func TestSendErrorsCarryNoURL(t *testing.T) {
	f := newFixture(t)
	hook := "http://127.0.0.1:1/SECRETTOKEN"
	err := f.app.send(context.Background(), hook, "x")
	if err == nil {
		t.Fatal("a refused connection was not an error")
	}
	if strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("the error carries the URL: %v", err)
	}
	f.hookCode = 500
	err = f.app.send(context.Background(), f.hook.URL+"/SECRETTOKEN", "x")
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("an HTTP 500 must fail without the URL: %v", err)
	}
}

func TestSendDoesNotFollowRedirects(t *testing.T) {
	f := newFixture(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the redirect target was reached")
	}))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	if err := f.app.send(context.Background(), redir.URL+"/x", "x"); err == nil {
		t.Error("a redirect counted as a delivery")
	}
}

func TestBlocksStall(t *testing.T) {
	f := newFixture(t)
	st := newState()
	ctx := context.Background()
	if r := f.app.checkBlocks(ctx, &st); r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("first pass must only record: %+v", r)
	}
	f.advance(899 * time.Second)
	if r := f.app.checkBlocks(ctx, &st); len(r.Findings) != 0 {
		t.Errorf("899 s still: must not fire (limit 900): %+v", r)
	}
	f.advance(1 * time.Second)
	r := f.app.checkBlocks(ctx, &st)
	if len(r.Findings) != 1 || r.Findings[0].Key != "blocks-stalled" {
		t.Fatalf("900 s still: must fire: %+v", r)
	}
	contains(t, "text", r.Findings[0].Text, "height has stayed at 100")
	contains(t, "read", r.Findings[0].Read, "/rpc/status")
	f.rpc = func() (int, string) { return 200, rpcJSON("101", f.clock.Format(time.RFC3339Nano), false) }
	if r := f.app.checkBlocks(ctx, &st); len(r.Findings) != 0 {
		t.Errorf("the height moved: must clear: %+v", r)
	}
	// A height that goes down (a reset chain) counts as movement too.
	f.advance(2000 * time.Second)
	f.rpc = func() (int, string) { return 200, rpcJSON("5", f.clock.Format(time.RFC3339Nano), false) }
	if r := f.app.checkBlocks(ctx, &st); len(r.Findings) != 0 {
		t.Errorf("a lower height is a change: %+v", r)
	}
}

func TestBlocksUnreadable(t *testing.T) {
	f := newFixture(t)
	st := newState()
	cases := map[string]func() (int, string){
		"http 500":     func() (int, string) { return 500, "{}" },
		"not json":     func() (int, string) { return 200, "<html>" },
		"no sync_info": func() (int, string) { return 200, `{"result":{}}` },
		"no catching_up": func() (int, string) {
			return 200, `{"result":{"sync_info":{"latest_block_height":"5","latest_block_time":"2026-10-24T06:00:00Z"}}}`
		},
		"height zero":    func() (int, string) { return 200, rpcJSON("0", "2026-10-24T06:00:00Z", false) },
		"height not int": func() (int, string) { return 200, rpcJSON("abc", "2026-10-24T06:00:00Z", false) },
		"no block time": func() (int, string) {
			return 200, `{"result":{"sync_info":{"latest_block_height":"5","catching_up":false}}}`
		},
	}
	for name, h := range cases {
		f.rpc = h
		if r := f.app.checkBlocks(context.Background(), &st); r.Err == nil || len(r.Findings) != 0 {
			t.Errorf("%s: must be unreadable, not ok and not firing: %+v", name, r)
		}
	}
	if st.Blocks.Seen {
		t.Error("an unreadable answer was recorded as a height")
	}
}

func writeProc(t *testing.T, root string, pid int, status string) {
	t.Helper()
	d := filepath.Join(root, fmt.Sprint(pid))
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "status"), []byte(status), 0o644)
}

func dockerFor(f *fixture, ps, inspect string) {
	f.docker = map[string]string{
		"docker ps -q":    ps,
		"docker inspect ": inspect,
	}
}

func chainInspect(memoryBytes int64, env ...string) string {
	values, _ := json.Marshal(env)
	return fmt.Sprintf(`[{"State":{"Pid":4242,"Status":"running"},"HostConfig":{"Memory":%d},"Config":{"Env":%s}}]`, memoryBytes, values)
}

func newMemoryFixture(t *testing.T, settings map[string]string) *fixture {
	t.Helper()
	home := t.TempDir()
	cfg, err := loadConfigFromEnv(func(k string) (string, bool) {
		if k == "HOME" {
			return home, true
		}
		value, ok := settings[k]
		return value, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range checkNames {
		cfg.skip[name] = name != "memory"
	}
	f := &fixture{t: t, home: home, dir: cfg.dir, clock: time.Unix(1, 0), app: newApp(cfg, io.Discard), hookCode: 204}
	f.app.now = func() time.Time { return f.clock }
	f.app.procRoot = filepath.Join(home, "proc")
	f.app.runCmd = f.runDocker
	f.app.allowLoopback = true
	f.app.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/hook" {
			var msg struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				return nil, err
			}
			if f.hookCode == 204 {
				f.posted = append(f.posted, msg.Content)
			}
			return &http.Response{StatusCode: f.hookCode, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "webhook"), []byte("http://127.0.0.1/hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dockerFor(f, "abc123\n", chainInspect(2048<<20, "GOMEMLIMIT=1792MiB"))
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 1024000 kB\nVmSwap:\t 0 kB\n")
	return f
}

func TestMemoryContainerThreshold(t *testing.T) {
	for _, tc := range []struct {
		name, percent string
		capMiB, rss   int64
		env           []string
		want          string
		fires         bool
	}{
		{"sawtooth", "", 2048, 1761, []string{"GOMEMLIMIT=1792MiB"}, "1843 MiB, 90 % of the 2048 MiB cap", false},
		{"below", "", 2048, 1842, []string{"GOMEMLIMIT=1792MiB"}, "1843 MiB, 90 % of the 2048 MiB cap", false},
		{"at", "", 2048, 1843, []string{"GOMEMLIMIT=1792MiB"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"larger node", "", 2688, 2419, []string{"GOMEMLIMIT=2048MiB"}, "2419 MiB, 90 % of the 2688 MiB cap", true},
		{"validator", "", 1536, 1382, []string{"GOMEMLIMIT=1280MiB"}, "1382 MiB, 90 % of the 1536 MiB cap", true},
		{"absent", "", 2048, 1843, []string{"OTHER=GOMEMLIMIT=1TiB"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"off", "", 2048, 1843, []string{"GOMEMLIMIT=off"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"empty", "", 2048, 1843, []string{"GOMEMLIMIT="}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"KiB", "", 2048, 1843, []string{"GOMEMLIMIT=1835008KiB"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"GiB", "", 2048, 1843, []string{"GOMEMLIMIT=1GiB"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"TiB", "", 2097152, 1887436, []string{"GOMEMLIMIT=1TiB"}, "1887436 MiB, 90 % of the 2097152 MiB cap", true},
		{"plain bytes", "", 2048, 1843, []string{"GOMEMLIMIT=1879048192"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"B", "", 2048, 1843, []string{"GOMEMLIMIT=1879048192B"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"fractional MiB", "", 2048, 1843, []string{"GOMEMLIMIT=1932525567B"}, "1843 MiB, 90 % of the 2048 MiB cap", true},
		{"minimum percent", "50", 2048, 1024, nil, "1024 MiB, 50 % of the 2048 MiB cap", true},
		{"maximum percent", "99", 2048, 2027, nil, "2027 MiB, 99 % of the 2048 MiB cap", true},
		{"large cap", "", 1 << 42, 1000, nil, "3958241859993 MiB, 90 % of the 4398046511104 MiB cap", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]string{}
			if tc.percent != "" {
				settings[setMemPercent] = tc.percent
			}
			f := newMemoryFixture(t, settings)
			dockerFor(f, "abc123\n", chainInspect(tc.capMiB<<20, tc.env...))
			writeProc(t, f.app.procRoot, 4242, fmt.Sprintf("VmRSS:\t %d kB\nVmSwap:\t 0 kB\n", tc.rss*1024))
			r := f.app.checkMemory(context.Background())
			if r.Err != nil || len(r.Findings) > 1 || (len(r.Findings) == 1) != tc.fires {
				t.Errorf("unexpected reading at %d MiB: %+v", tc.rss, r)
			}
			contains(t, "note", r.Note, "alert from "+tc.want)
			if tc.fires && len(r.Findings) == 1 {
				if r.Findings[0].Key != "chain-memory" {
					t.Errorf("unexpected finding: %+v", r.Findings[0])
				}
				contains(t, "finding", r.Findings[0].Text, "alert from "+tc.want)
				contains(t, "finding", r.Findings[0].Text, fmt.Sprintf("%d MiB in all", tc.rss))
			}
		})
	}
}

func TestMemoryContainerLimitsUnreadable(t *testing.T) {
	const validator = 1536 << 20
	for _, tc := range []struct {
		name, inspect string
		want          []string
	}{
		{"zero cap", chainInspect(0), []string{"has no memory limit"}},
		{"missing cap", `[{"State":{"Pid":4242,"Status":"running"},"HostConfig":{},"Config":{"Env":[]}}]`, []string{"has no memory limit"}},
		{"negative cap", chainInspect(-1), []string{"has no memory limit"}},
		{"malformed Go limit", chainInspect(validator, "GOMEMLIMIT=1GB"), []string{"GOMEMLIMIT"}},
		{"overflowing Go limit", chainInspect(validator, "GOMEMLIMIT=16777216TiB"), []string{"GOMEMLIMIT"}},
		{"Go limit above threshold", chainInspect(validator, "GOMEMLIMIT=1400MiB"), []string{"normal garbage collection", "threshold 1382 MiB", "configured GOMEMLIMIT"}},
		{"Go limit equals threshold", chainInspect(validator, "GOMEMLIMIT=1382MiB"), []string{"normal garbage collection", "threshold 1382 MiB", "configured GOMEMLIMIT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemoryFixture(t, nil)
			dockerFor(f, "abc123\n", tc.inspect)
			writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 1000 kB\nVmSwap:\t 0 kB\n")
			r := f.app.checkMemory(context.Background())
			if r.Err == nil || len(r.Findings) != 0 {
				t.Fatalf("expected an unreadable check: %+v", r)
			}
			contains(t, "error", r.Err.Error(), "abc123")
			for _, want := range tc.want {
				contains(t, "error", r.Err.Error(), want)
			}
		})
	}
}

func TestLegacyMemoryDoesNotLogGoLimit(t *testing.T) {
	f := newMemoryFixture(t, map[string]string{setUnknownN: "1"})
	var out bytes.Buffer
	f.app.out = &out
	const marker = "invalid-private-setting"
	dockerFor(f, "abc123\n", chainInspect(2048<<20, "GOMEMLIMIT="+marker))
	if code := f.run(); code != 0 || len(f.posted) != 1 {
		t.Fatalf("expected one unreadable alert, exit %d and %d alerts", code, len(f.posted))
	}
	contains(t, "unreadable alert", f.posted[0], "invalid GOMEMLIMIT")
	if strings.Contains(out.String()+f.posted[0], marker) {
		t.Fatal("the Go memory setting reached a log or alert")
	}
}

func TestMemory(t *testing.T) {
	f := newMemoryFixture(t, nil)
	ctx := context.Background()
	inspect := chainInspect(2688<<20, "GOMEMLIMIT=2048MiB")
	dockerFor(f, "abc123\n", inspect)
	writeProc(t, f.app.procRoot, 4242, "Name:\tdendrad\nVmRSS:\t 1048576 kB\nVmSwap:\t 204800 kB\n")
	r := f.app.checkMemory(ctx)
	if r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("1024 + 200 MiB is under the limit: %+v", r)
	}
	contains(t, "note", r.Note, "1024 MiB resident + 200 MiB in swap = 1224 MiB")
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 2097152 kB\nVmSwap:\t 378880 kB\n") // 2048 + 370 = 2418
	if r := f.app.checkMemory(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("2418 MiB is under 2419: %+v", r)
	}
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 2097152 kB\nVmSwap:\t 379904 kB\n") // 2048 + 371 = 2419
	r = f.app.checkMemory(ctx)
	if len(r.Findings) != 1 || r.Findings[0].Key != "chain-memory" {
		t.Fatalf("2419 MiB must fire: %+v", r)
	}
	contains(t, "read", r.Findings[0].Read, "docker stats --no-stream")
	contains(t, "read", r.Findings[0].Read, "com.docker.compose.service=chain")
}

func TestMemoryStatesAndUnreadable(t *testing.T) {
	f := newMemoryFixture(t, nil)
	ctx := context.Background()
	dockerFor(f, "", "")
	if r := f.app.checkMemory(ctx); len(r.Findings) != 1 || r.Findings[0].Key != "chain-down" {
		t.Errorf("no running container must fire chain-down: %+v", r)
	}
	dockerFor(f, "ERR:Cannot connect to the Docker daemon", "")
	if r := f.app.checkMemory(ctx); r.Err == nil || len(r.Findings) != 0 {
		t.Errorf("a dead docker daemon is unreadable, not a stopped chain: %+v", r)
	}
	dockerFor(f, "a\nb\n", "")
	if r := f.app.checkMemory(ctx); r.Err == nil {
		t.Errorf("two containers must be unreadable: %+v", r)
	}
	for name, inspect := range map[string]string{
		"no Pid":    `[{"State":{"Status":"running"}}]`,
		"no Status": `[{"State":{"Pid":4242}}]`,
		"not json":  `nope`,
		"empty":     `[]`,
	} {
		dockerFor(f, "abc\n", inspect)
		if r := f.app.checkMemory(ctx); r.Err == nil {
			t.Errorf("%s must be unreadable: %+v", name, r)
		}
	}
	dockerFor(f, "abc\n", `[{"State":{"Pid":0,"Status":"restarting"}}]`)
	if r := f.app.checkMemory(ctx); len(r.Findings) != 1 || r.Findings[0].Key != "chain-down" {
		t.Errorf("a restarting container is down: %+v", r)
	}
	dockerFor(f, "abc\n", chainInspect(2048<<20, "GOMEMLIMIT=1792MiB"))
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 1000 kB\n")
	if r := f.app.checkMemory(ctx); r.Err == nil || len(r.Findings) != 0 {
		t.Errorf("a missing VmSwap line is unreadable, not zero swap: %+v", r)
	}
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t lots kB\nVmSwap:\t 0 kB\n")
	if r := f.app.checkMemory(ctx); r.Err == nil {
		t.Errorf("a malformed VmRSS must be unreadable: %+v", r)
	}
	os.RemoveAll(filepath.Join(f.app.procRoot, "4242"))
	if r := f.app.checkMemory(ctx); r.Err == nil {
		t.Errorf("a vanished process directory must be unreadable: %+v", r)
	}
}

func TestKit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// An absent file is unreadable, not dormant.
	if r := f.app.checkKit(ctx); r.Err == nil {
		t.Errorf("a missing .env must be unreadable: %+v", r)
	}
	f.writeEnv("OTHER=1\nDENDRA_KIT_MIN=\n")
	if r := f.app.checkKit(ctx); r.Err != nil || len(r.Findings) != 0 || !strings.HasPrefix(r.Note, "dormant") {
		t.Errorf("both unset is dormant: %+v", r)
	}
	f.writeEnv("DENDRA_KIT_MIN=3\n")
	if r := f.app.checkKit(ctx); len(r.Findings) != 1 || r.Findings[0].Key != "kit-config" {
		t.Errorf("one without the other must fire kit-config: %+v", r)
	}
	f.writeEnv("DENDRA_KIT_MIN=0\nDENDRA_KIT_DEADLINE=2026-10-25T00:00:00Z\n")
	if r := f.app.checkKit(ctx); len(r.Findings) != 1 || r.Findings[0].Key != "kit-config" {
		t.Errorf("a floor of 0 must fire kit-config: %+v", r)
	}
	f.writeEnv("DENDRA_KIT_MIN=3\nDENDRA_KIT_DEADLINE=tomorrow\n")
	if r := f.app.checkKit(ctx); len(r.Findings) != 1 || r.Findings[0].Key != "kit-config" {
		t.Errorf("a bad deadline must fire kit-config: %+v", r)
	}
	// Outside the lead window the capacity registry is not read.
	f.capacity = func() (int, string) { t.Error("capacity read outside the window"); return 500, "" }
	f.writeEnv("DENDRA_KIT_MIN=3\nDENDRA_KIT_DEADLINE=2026-10-28T06:00:00Z\n")
	if r := f.app.checkKit(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("four days out: %+v", r)
	}
	f.writeEnv("DENDRA_KIT_MIN=3\nDENDRA_KIT_DEADLINE=2026-10-23T06:00:00Z\n")
	if r := f.app.checkKit(ctx); r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "has passed") {
		t.Errorf("a passed deadline: %+v", r)
	}
	// Inside the window: 72 h before, to the second.
	f.capacity = func() (int, string) {
		return 200, `{"verified":{"live_nodes":9,"kit_versions":{"0":1,"2":1,"3":5,"4":2}}}`
	}
	f.writeEnv("export DENDRA_KIT_MIN=\"3\"  # floor\nDENDRA_KIT_DEADLINE=2026-10-27T06:00:00Z\n")
	r := f.app.checkKit(ctx)
	if len(r.Findings) != 1 || r.Findings[0].Key != "kit-adoption" || r.Findings[0].Fingerprint != "below=2" {
		t.Fatalf("kits 0 and 2 are below 3: want below=2: %+v", r)
	}
	contains(t, "text", r.Findings[0].Text, "2 of 9 proven live nodes")
	f.setConfig(map[string]string{setKitBelowMax: "2"})
	if r := f.app.checkKit(ctx); len(r.Findings) != 0 {
		t.Errorf("two below with two tolerated: %+v", r)
	}
	f.setConfig(nil)
	f.writeEnv("DENDRA_KIT_MIN=2\nDENDRA_KIT_DEADLINE=2026-10-27T06:00:00Z\n")
	if r := f.app.checkKit(ctx); len(r.Findings) != 1 || r.Findings[0].Fingerprint != "below=1" {
		t.Errorf("only kit 0 is below 2: %+v", r)
	}
	f.writeEnv("DENDRA_KIT_MIN=1\nDENDRA_KIT_DEADLINE=2026-10-27T06:00:00Z\n")
	if r := f.app.checkKit(ctx); len(r.Findings) != 1 || r.Findings[0].Fingerprint != "below=1" {
		t.Errorf("a signed report with no kit field counts as below 1: %+v", r)
	}
	for name, body := range map[string]string{
		"no verified":     `{}`,
		"no kit_versions": `{"verified":{"live_nodes":1}}`,
		"no live_nodes":   `{"verified":{"kit_versions":{}}}`,
		"non-numeric key": `{"verified":{"live_nodes":1,"kit_versions":{"x":1}}}`,
		"negative count":  `{"verified":{"live_nodes":1,"kit_versions":{"3":-1}}}`,
	} {
		body := body
		f.capacity = func() (int, string) { return 200, body }
		if r := f.app.checkKit(ctx); r.Err == nil || len(r.Findings) != 0 {
			t.Errorf("%s must be unreadable: %+v", name, r)
		}
	}
	f.capacity = func() (int, string) { return 200, `{"verified":{"live_nodes":0,"kit_versions":{}}}` }
	if r := f.app.checkKit(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("an empty but present table is zero nodes below: %+v", r)
	}
}

func TestGrading(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[7,0,1,6]}` }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	r := f.app.checkGrading(ctx)
	if len(r.Findings) != 1 || r.Findings[0].Fingerprint != "days=7" {
		t.Fatalf("day 7 is the only one not accepted: %+v", r)
	}
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[0,1,6]}` }
	if r := f.app.checkGrading(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("only accepted days: %+v", r)
	}
	f.status = func() (int, string) { return 200, `{"day":14}` }
	if r := f.app.checkGrading(ctx); r.Err == nil || len(r.Findings) != 0 {
		t.Errorf("a status without the field is unreadable, not empty: %+v", r)
	}
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":["x"]}` }
	if r := f.app.checkGrading(ctx); r.Err == nil {
		t.Errorf("a non-integer day is unreadable: %+v", r)
	}
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[]}` }
	f.setConfig(nil)
	if r := f.app.checkGrading(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("an empty list is fine: %+v", r)
	}
}

// TestBaseline: the list install stores is what the public status holds, sorted and without repeats; a status
// that cannot be read, or that lacks the field, gives no list (an absent list is not an empty one).
func TestBaseline(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	f.app.out = &out
	cases := []struct {
		name string
		code int
		body string
		want string
	}{
		{"old days in any order, with a repeat", 200, `{"ungraded_ranked_days":[6,0,1,6]}`, "ungraded_ranked_days=0,1,6\n"},
		{"one day", 200, `{"ungraded_ranked_days":[6]}`, "ungraded_ranked_days=6\n"},
		{"no day", 200, `{"ungraded_ranked_days":[]}`, "ungraded_ranked_days=\n"},
		{"field absent", 200, `{"day":14}`, ""},
		{"field null", 200, `{"ungraded_ranked_days":null}`, ""},
		{"day is a string", 200, `{"ungraded_ranked_days":["x"]}`, ""},
		{"negative day", 200, `{"ungraded_ranked_days":[0,-1]}`, ""},
		{"not JSON", 200, `<html>`, ""},
		{"HTTP error", 503, `{"ungraded_ranked_days":[0]}`, ""},
	}
	for _, c := range cases {
		c := c
		f.status = func() (int, string) { return c.code, c.body }
		out.Reset()
		code := f.app.cmdBaseline()
		if c.want == "" {
			if code == 0 || out.Len() != 0 {
				t.Errorf("%s: want a refusal with no list, got code %d and %q", c.name, code, out.String())
			}
			continue
		}
		if code != 0 || out.String() != c.want {
			t.Errorf("%s: want %q, got code %d and %q", c.name, c.want, code, out.String())
		}
	}
}

// TestBaselineSilencesOnlyKnownDays: the list read at install, written as the accepted days, keeps the first
// pass quiet, and a day that appears afterwards raises the alert.
func TestBaselineSilencesOnlyKnownDays(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var out bytes.Buffer
	f.app.out = &out
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[1,0,6]}` }
	if f.app.cmdBaseline() != 0 {
		t.Fatal("the baseline was not read")
	}
	line := strings.TrimSpace(out.String())
	list := strings.TrimPrefix(line, "ungraded_ranked_days=")
	settings := "# written by install\n" + setAccepted + "=" + list + "\n"
	if err := os.WriteFile(filepath.Join(f.dir, "settings"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	f.setConfig(nil)
	if r := f.app.checkGrading(ctx); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("the days of the baseline must stay quiet: %+v", r)
	}
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[0,1,6,7]}` }
	r := f.app.checkGrading(ctx)
	if len(r.Findings) != 1 || r.Findings[0].Fingerprint != "days=7" {
		t.Errorf("a day outside the baseline must alert alone: %+v", r)
	}
	// An empty baseline is a written zero days: every day alerts.
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[]}` }
	out.Reset()
	f.app.cmdBaseline()
	if strings.TrimSpace(out.String()) != "ungraded_ranked_days=" {
		t.Fatalf("an empty list is printed as an empty value: %q", out.String())
	}
	os.WriteFile(filepath.Join(f.dir, "settings"), []byte(setAccepted+"=\n"), 0o600)
	f.setConfig(nil)
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[2]}` }
	if r := f.app.checkGrading(ctx); len(r.Findings) != 1 {
		t.Errorf("with an empty baseline day 2 must alert: %+v", r)
	}
}

// TestStatusShowsBaseline: the status command prints the accepted days in effect.
func TestStatusShowsBaseline(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	f.app.out = &out
	f.setConfig(map[string]string{setAccepted: "6,0 1"})
	f.app.cmdStatus()
	contains(t, "status with a baseline", out.String(), "baseline  accepted ranked days with no grade: 0,1,6\n")
	out.Reset()
	f.setConfig(nil)
	f.app.cmdStatus()
	contains(t, "status without a baseline", out.String(), "baseline  accepted ranked days with no grade: none")
}

func TestPayout(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.home, "payout")
	os.MkdirAll(dir, 0o700)
	logp := filepath.Join(dir, "season-payout.log")
	alertp := filepath.Join(dir, "season-payout.alert")
	if r := f.app.checkPayout(); len(r.Findings) != 1 || r.Findings[0].Key != "payout-silent" || r.Findings[0].Fingerprint != "no log" {
		t.Errorf("no log at all: %+v", r)
	}
	os.WriteFile(logp, []byte("x\n"), 0o600)
	os.Chtimes(logp, f.clock.Add(-6*time.Hour), f.clock.Add(-6*time.Hour))
	if r := f.app.checkPayout(); r.Err != nil || len(r.Findings) != 0 {
		t.Errorf("a log 6 h old is fine (limit 7 h): %+v", r)
	}
	os.Chtimes(logp, f.clock.Add(-7*time.Hour), f.clock.Add(-7*time.Hour))
	if r := f.app.checkPayout(); len(r.Findings) != 1 || r.Findings[0].Key != "payout-silent" {
		t.Errorf("a log 7 h old is silent: %+v", r)
	}
	os.Chtimes(logp, f.clock, f.clock)
	os.WriteFile(alertp, []byte("2026-10-24T03:00:05Z season payout: exit 3: run finished: the payout exited 3, the lines above say why\nlog: x\n"), 0o600)
	r := f.app.checkPayout()
	if len(r.Findings) != 1 || r.Findings[0].Key != "payout-alert" {
		t.Fatalf("the alert file must fire: %+v", r)
	}
	if strings.Contains(r.Findings[0].Fingerprint, "2026-10-24") {
		t.Errorf("the fingerprint carries the timestamp, so every new alert line would count as a change: %q", r.Findings[0].Fingerprint)
	}
	contains(t, "text", r.Findings[0].Text, "exit 3")
	contains(t, "read", r.Findings[0].Read, "dendra_season_payout_cron.sh status")
	os.WriteFile(alertp, []byte("free text without the shape\n"), 0o600)
	if r := f.app.checkPayout(); len(r.Findings) != 1 || r.Findings[0].Fingerprint != "unparsed" {
		t.Errorf("an unparsed alert still fires: %+v", r)
	}
}

// ---- passes

func (f *fixture) run() int {
	f.t.Helper()
	return f.app.cmdRun()
}

func (f *fixture) healthy() {
	f.docker = map[string]string{
		"docker ps -q":       "abc\n",
		"docker inspect abc": chainInspect(2048<<20, "GOMEMLIMIT=1792MiB"),
		"docker inspect --format " + memoryInspectFormat + " abc": memoryInspect("abc", 4242, 0, false, nil),
	}
	writeProc(f.t, f.app.procRoot, 4242, "VmRSS:\t 1024000 kB\nVmSwap:\t 0 kB\n")
	writeProcCgroup(f.t, f.app.procRoot, 4242, "node")
	writeMemoryCgroup(f.t, f, "node", 1000<<20, 2048<<20, 0)
	f.writeEnv("DENDRA_KIT_MIN=\nDENDRA_KIT_DEADLINE=\n")
	f.rpc = func() (int, string) {
		return 200, rpcJSON(fmt.Sprint(100+f.clock.Unix()/5), f.clock.Format(time.RFC3339Nano), false)
	}
	dir := filepath.Join(f.home, "payout")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "season-payout.log"), []byte("ok\n"), 0o600)
	os.Chtimes(filepath.Join(dir, "season-payout.log"), f.clock, f.clock)
}

func TestRunQuietWhenHealthy(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	for i := 0; i < 3; i++ {
		if c := f.run(); c != 0 {
			t.Fatalf("pass %d exit %d", i, c)
		}
		f.advance(5 * time.Minute)
		f.rpc = func() (int, string) {
			return 200, rpcJSON(fmt.Sprint(100+f.clock.Unix()%1000), f.clock.Format(time.RFC3339Nano), false)
		}
		os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
	}
	if m := f.messages(); len(m) != 0 {
		t.Errorf("a healthy host posted: %q", m)
	}
}

func TestRunAlertLifecycle(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	moving := func() {
		f.rpc = func() (int, string) {
			return 200, rpcJSON(fmt.Sprint(100+f.clock.Unix()/5), f.clock.Format(time.RFC3339Nano), false)
		}
	}
	moving()
	f.run()
	// A grading alert starts.
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.advance(5 * time.Minute)
	moving()
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "firing grading-ungraded") || !strings.Contains(m[0], "Read: curl -s") {
		t.Fatalf("one firing message with its read command: %q", m)
	}
	// Same condition on the next passes: nothing new.
	for i := 0; i < 5; i++ {
		f.advance(5 * time.Minute)
		moving()
		os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
		f.run()
	}
	if len(f.messages()) != 1 {
		t.Fatalf("an alert repeated on every pass: %q", f.messages())
	}
	// The content changes: a new day.
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3,4]}` }
	f.advance(5 * time.Minute)
	moving()
	f.run()
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "changed grading-ungraded") || !strings.Contains(m[1], "3,4") {
		t.Fatalf("a changed fingerprint must post changed: %q", m)
	}
	// 12 h of reminders.
	f.advance(11*time.Hour + 50*time.Minute)
	moving()
	os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
	f.run()
	if len(f.messages()) != 2 {
		t.Fatalf("under the reminder delay: %q", f.messages())
	}
	f.advance(10 * time.Minute)
	moving()
	os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
	f.run()
	if m := f.messages(); len(m) != 3 || !strings.Contains(m[2], "still firing") {
		t.Fatalf("the reminder: %q", m)
	}
	// It ends.
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[]}` }
	f.advance(5 * time.Minute)
	moving()
	f.run()
	if m := f.messages(); len(m) != 4 || !strings.Contains(m[3], "resolved grading-ungraded") {
		t.Fatalf("resolved: %q", m)
	}
	f.advance(5 * time.Minute)
	moving()
	f.run()
	if len(f.messages()) != 4 {
		t.Fatalf("a resolved alert posted again: %q", f.messages())
	}
}

func TestRunBlocksAndMemoryTogether(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.rpc = func() (int, string) { return 200, rpcJSON("1", f.clock.Format(time.RFC3339Nano), false) }
	f.run()
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 3000000 kB\nVmSwap:\t 0 kB\n")
	f.advance(16 * time.Minute) // the height never moved
	os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
	f.run()
	m := strings.Join(f.messages(), "\n")
	contains(t, "messages", m, "firing blocks-stalled")
	contains(t, "messages", m, "firing chain-memory")
}

func TestMissingMemoryLimitUsesUnknownPasses(t *testing.T) {
	f := newMemoryFixture(t, map[string]string{setUnknownN: "2"})
	dockerFor(f, "abc123\n", chainInspect(0))
	if code := f.run(); code != 0 || len(f.messages()) != 0 {
		t.Fatalf("first unreadable pass exited %d and posted %q", code, f.messages())
	}
	f.advance(5 * time.Minute)
	if code := f.run(); code != 0 {
		t.Fatalf("second pass exited %d", code)
	}
	m := f.messages()
	if len(m) != 1 {
		t.Fatalf("expected one unreadable alert on the second pass: %q", m)
	}
	contains(t, "alert", m[0], "firing memory-unreadable")
	contains(t, "alert", m[0], "abc123 has no memory limit")
}

const mainnetMemorySettings = "DENDRA_ALERT_NETWORK=mainnet\nDENDRA_ALERT_COMPOSE_PROJECT=dendra-node\nDENDRA_ALERT_CHAIN_SERVICE=node\n"

const accessMemoryInspect = "docker inspect --format " + memoryInspectFormat + " access"

func memoryInspect(id string, pid, restarts int, oom bool, goLimit []string) string {
	if goLimit == nil {
		goLimit = []string{}
	}
	limits, _ := json.Marshal(goLimit)
	return fmt.Sprintf(`{"Id":%q,"Pid":%d,"Status":"running","RestartCount":%d,"OOMKilled":%t,"GoMemory":%s}`,
		id, pid, restarts, oom, limits)
}

func mainnetMemoryFixture(t *testing.T, extraSettings string) (*fixture, *bytes.Buffer) {
	t.Helper()
	f := newMemoryFixture(t, nil)
	if err := os.WriteFile(filepath.Join(f.dir, "settings"), []byte(mainnetMemorySettings+extraSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(func(k string) string {
		if k == "HOME" {
			return f.home
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.skip = f.app.cfg.skip
	f.app.cfg = cfg
	f.app.cgroupRoot = filepath.Join(f.home, "cgroup")
	f.docker = map[string]string{
		"docker ps -q --filter label=com.docker.compose.project=dendra-node --filter label=com.docker.compose.service=node":      "access\n",
		"docker ps -q --filter label=com.docker.compose.project=dendra-validator --filter label=com.docker.compose.service=node": "validator\n",
		accessMemoryInspect: memoryInspect("access", 4242, 0, false, nil),
		"docker inspect --format " + memoryInspectFormat + " validator": memoryInspect("validator", 4243, 0, false, nil),
	}
	writeProcCgroup(t, f.app.procRoot, 4242, "access")
	writeProcCgroup(t, f.app.procRoot, 4243, "validator")
	var out bytes.Buffer
	f.app.out = &out
	return f, &out
}

func writeProcCgroup(t *testing.T, root string, pid int, group string) {
	t.Helper()
	dir := filepath.Join(root, fmt.Sprint(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::/"+group+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeMemoryCgroup(t *testing.T, f *fixture, path string, anon, cap, kills int64) {
	t.Helper()
	dir := filepath.Join(f.app.cgroupRoot, path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, value := range map[string]string{
		"memory.current": fmt.Sprintf("%d\n", cap),
		"memory.stat":    fmt.Sprintf("anon %d\nfile %d\n", anon, cap-anon),
		"memory.max":     fmt.Sprintf("%d\n", cap),
		"memory.events":  fmt.Sprintf("max 375\noom 0\noom_kill %d\n", kills),
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMainnetMemoryOldSettingsIgnoreCache(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 0 {
		t.Fatalf("cache-heavy pass exited %d and posted %q", code, f.posted)
	}
	contains(t, "memory log", out.String(), "dendra-node/node uses 650 MiB anonymous memory of its 2688 MiB cap")
}

func TestMainnetMemoryTargetsAlertAboveThreshold(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=dendra-validator/node caddy.service\n")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	writeMemoryCgroup(t, f, "validator", 1620<<20, 1792<<20, 0)
	writeMemoryCgroup(t, f, "system.slice/caddy.service", 72<<20, 80<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 1 {
		t.Fatalf("expected only the validator above threshold, got exit %d and %q; log %s", code, f.posted, out)
	}
	contains(t, "validator alert", f.posted[0], "dendra-validator/node uses 1620 MiB anonymous memory of its 1792 MiB cap")
	f.advance(time.Minute)
	writeMemoryCgroup(t, f, "system.slice/caddy.service", (72<<20)+1, 80<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 2 {
		t.Fatalf("over-threshold pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	contains(t, "Caddy alert", f.posted[1], "caddy.service uses 75497473 bytes anonymous memory of its 80 MiB cap")
	contains(t, "memory alert", f.posted[1], "90%")
}

func TestMainnetMemoryAlertsOnOOMKillIncrement(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	for i, kills := range []int64{8, 9, 9, 0, 1} {
		writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, kills)
		if code := f.run(); code != 0 {
			t.Fatalf("pass %d exited %d; log %s", i, code, out)
		}
		f.advance(time.Minute)
	}
	if len(f.posted) != 5 {
		t.Fatalf("expected two increases, a restart and two resolutions, got %q; log %s", f.posted, out)
	}
	contains(t, "initial increase", f.posted[0], "dendra-node/node oom_kill rose from 8 to 9")
	contains(t, "memory cap", f.posted[0], "2688 MiB cap")
	contains(t, "unchanged count", f.posted[1], "resolved")
	contains(t, "counter reset", f.posted[2], "firing memory-restart-dendra-node/node")
	contains(t, "counter reset", f.posted[2], "dendra-node/node restarted")
	if strings.Contains(f.posted[2], "OOM") {
		t.Errorf("the counter reset was called an OOM kill: %s", f.posted[2])
	}
	contains(t, "increase after reset", f.posted[3], "dendra-node/node oom_kill rose from 0 to 1")
	contains(t, "restart resolution", f.posted[4], "resolved memory-restart-dendra-node/node")
}

func TestMainnetMemoryClassifiesRestartsWithZeroKills(t *testing.T) {
	for _, cause := range []string{"cgroup inode", "container ID", "restart count", "docker OOM state"} {
		t.Run(cause, func(t *testing.T) {
			f, out := mainnetMemoryFixture(t, "")
			writeProcCgroup(t, f.app.procRoot, 4242, "system.slice/access")
			writeParentKills(t, f, 7)
			writeMemoryCgroup(t, f, "system.slice/access", 650<<20, 2688<<20, 0)
			if code := f.run(); code != 0 || len(f.posted) != 0 {
				t.Fatalf("first pass exited %d and posted %q; log %s", code, f.posted, out)
			}
			id, restarts, oom := "access", 0, false
			switch cause {
			case "cgroup inode":
				dir := filepath.Join(f.app.cgroupRoot, "system.slice/access")
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				writeMemoryCgroup(t, f, "system.slice/access", 650<<20, 2688<<20, 0)
			case "container ID":
				id = "replacement"
			case "restart count":
				restarts = 1
				writeParentKills(t, f, 8)
				f.docker[memoryJournal] = kernelOOM("system.slice/access")
			case "docker OOM state":
				oom = true
			}
			f.docker[accessMemoryInspect] = memoryInspect(id, 4242, restarts, oom, nil)
			if code := f.run(); code != 0 || len(f.posted) != 1 {
				t.Fatalf("restart pass exited %d and posted %q; log %s", code, f.posted, out)
			}
			if cause == "restart count" {
				contains(t, "OOM alert", f.posted[0], "firing memory-oom-kill-dendra-node/node")
				contains(t, "OOM alert", f.posted[0], "The kernel journal reported an OOM kill in the watched cgroup.")
			} else if oom {
				contains(t, "OOM alert", f.posted[0], "firing memory-oom-kill-dendra-node/node")
				contains(t, "OOM alert", f.posted[0], "Docker reported an OOM kill")
			} else {
				contains(t, "restart alert", f.posted[0], "firing memory-restart-dendra-node/node")
				contains(t, "restart alert", f.posted[0], "dendra-node/node restarted")
				if strings.Contains(f.posted[0], "OOM") {
					t.Errorf("the restart was called an OOM kill: %s", f.posted[0])
				}
			}
			if code := f.run(); code != 0 || len(f.posted) != 2 {
				t.Fatalf("unchanged pass exited %d and posted %q; log %s", code, f.posted, out)
			}
			contains(t, "unchanged restart evidence", f.posted[1], "resolved")
		})
	}
}

func TestMainnetMemoryNamesDockerOOMWhileRestarting(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 0 {
		t.Fatalf("first pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	f.docker[accessMemoryInspect] = strings.Replace(memoryInspect("access", 0, 1, false, nil), "running", "restarting", 1)
	if code := f.run(); code != 0 || len(f.posted) != 1 {
		t.Fatalf("restart pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	f.docker[accessMemoryInspect] = strings.Replace(memoryInspect("access", 0, 1, true, nil), "running", "restarting", 1)
	if code := f.run(); code != 0 || len(f.posted) != 2 {
		t.Fatalf("OOM pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	contains(t, "restart alert", f.posted[1], "dendra-node/node has no running container")
	contains(t, "restart alert", f.posted[1], "Docker reported an OOM kill")
}

func TestMainnetMemoryDoesNotDeduplicateKillAfterReset(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	pass := func(kills int64, wantCode, wantPosts int) {
		t.Helper()
		writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, kills)
		if code := f.run(); code != wantCode || len(f.posted) != wantPosts {
			t.Fatalf("count %d: exit %d and posts %q; log %s", kills, code, f.posted, out)
		}
	}
	pass(0, 0, 0)
	pass(1, 0, 1)
	f.hookCode = 500
	pass(1, 1, 1) // The resolution could not replace the first alert.
	f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 1, false, nil)
	pass(0, 1, 1)
	f.hookCode = 204
	pass(1, 0, 2)
	contains(t, "next kill with the same count and timestamp", f.posted[1], "changed memory-oom-kill-dendra-node/node")
}

func TestMainnetMemoryCommitsOOMBaselineOnlyAfterDelivery(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	pass := func(kills int64, wantCode, wantPosts int, wantBase uint64) {
		t.Helper()
		writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, kills)
		if code := f.run(); code != wantCode || len(f.posted) != wantPosts {
			t.Fatalf("count %d: exit %d and posts %q; log %s", kills, code, f.posted, out)
		}
		st, note, err := loadState(f.dir, f.clock)
		if got := st.memoryOOM["memory-oom-kill-dendra-node/node"].Kills; err != nil || note != "" || got != wantBase {
			t.Fatalf("count %d: saved baseline %d, want %d; state load: %q, %v", kills, got, wantBase, note, err)
		}
	}
	pass(8, 0, 0, 8)
	f.hookCode = 500
	pass(9, 1, 0, 8)
	f.hookCode = 204
	pass(9, 0, 1, 9)
	contains(t, "retried kill", f.posted[0], "oom_kill rose from 8 to 9")
	pass(9, 0, 2, 9)
	contains(t, "delivered baseline", f.posted[1], "resolved")
}

func TestMainnetMemoryChecksGoLimitWithoutLoggingIt(t *testing.T) {
	const unique = "2536715059"
	for _, tc := range []struct {
		name, limit, want string
	}{
		{"below", "2300MiB", "uses 650 MiB"},
		{"equal", "2536715059B", "normal garbage collection"},
		{"above", "25367150599B", "normal garbage collection"},
		{"invalid", "invalid-private-setting", "invalid GOMEMLIMIT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, out := mainnetMemoryFixture(t, "")
			f.app.cfg.unknownN = 1
			writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 0)
			f.docker[accessMemoryInspect] = memoryInspect("access", 4242, 0, false, []string{"GOMEMLIMIT=" + tc.limit})
			if code := f.run(); code != 0 {
				t.Fatalf("pass exited %d; log %s", code, out)
			}
			contains(t, "memory log", out.String(), tc.want)
			if tc.name != "below" {
				if len(f.posted) != 1 {
					t.Fatalf("expected an unreadable alert, got %q", f.posted)
				}
				contains(t, "unreadable alert", f.posted[0], tc.want)
			}
			if got := out.String() + strings.Join(f.posted, "\n"); strings.Contains(got, tc.limit) || strings.Contains(got, unique) {
				t.Fatal("the Go memory setting reached a log or alert")
			}
		})
	}
}

func TestMainnetMemoryStateReadsAcrossRollback(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	// This is the state schema of the binary before the memory watch.
	type previousState struct {
		Blocks  blockState             `json:"blocks"`
		Halt    *blockState            `json:"halt,omitempty"`
		Unknown map[string]int         `json:"unknown"`
		Alerts  map[string]alertRecord `json:"alerts"`
		Board   *boardState            `json:"board,omitempty"`
		Slashes []slashSample          `json:"slashes,omitempty"`
	}
	old := previousState{Blocks: blockState{Height: 123, Seen: true}, Unknown: map[string]int{"front": 2}}
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(f.dir), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 4)
	if code := f.run(); code != 0 || len(f.posted) != 0 {
		t.Fatalf("first pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	raw, err = os.ReadFile(statePath(f.dir))
	if err != nil {
		t.Fatal(err)
	}
	var reloaded previousState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&reloaded); err != nil {
		t.Fatalf("previous binary would set state aside: %v", err)
	}
	if reloaded.Blocks != old.Blocks || reloaded.Unknown["front"] != old.Unknown["front"] {
		t.Fatalf("previous state was lost: %+v", reloaded)
	}
}

func TestMainnetMemoryStatusUsesSavedOOMBaseline(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "")
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 4)
	if code := f.run(); code != 0 || len(f.posted) != 0 {
		t.Fatalf("first pass exited %d and posted %q; log %s", code, f.posted, out)
	}
	writeMemoryCgroup(t, f, "access", 650<<20, 2688<<20, 5)
	out.Reset()
	if code := f.app.cmdStatus(); code != 1 || len(f.posted) != 0 {
		t.Fatalf("status exited %d and posted %q; output %s", code, f.posted, out)
	}
	contains(t, "status", out.String(), "dendra-node/node oom_kill rose from 4 to 5")
	if code := f.run(); code != 0 || len(f.posted) != 1 {
		t.Fatalf("run after status exited %d and posted %q; log %s", code, f.posted, out)
	}
}

func TestMainnetMemoryMissingCaddyIsNotMeasured(t *testing.T) {
	f, out := mainnetMemoryFixture(t, "DENDRA_ALERT_EXTRA_MEMORY_TARGETS=caddy.service\n")
	writeMemoryCgroup(t, f, "access", 2500<<20, 2688<<20, 0)
	if code := f.run(); code != 0 || len(f.posted) != 1 {
		t.Fatalf("pass with missing Caddy exited %d and posted %q; log %s", code, f.posted, out)
	}
	contains(t, "access node alert", f.posted[0], "firing chain-memory")
	contains(t, "memory log", out.String(), "caddy.service: not measured")
	contains(t, "memory log", out.String(), "system.slice/caddy.service/memory.max")
}

func TestUnreadableNeedsSeveralPassesAndKeepsOldAlerts(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.run()
	if len(f.messages()) != 1 {
		t.Fatalf("setup: %q", f.messages())
	}
	f.status = func() (int, string) { return 500, "" }
	for i := 1; i <= 2; i++ {
		f.advance(5 * time.Minute)
		f.run()
		if len(f.messages()) != 1 {
			t.Fatalf("pass %d unreadable: nothing may be posted yet and the old alert must not resolve: %q", i, f.messages())
		}
	}
	f.advance(5 * time.Minute)
	f.run()
	m := f.messages()
	if len(m) != 2 || !strings.Contains(m[1], "firing grading-unreadable") {
		t.Fatalf("the third failed pass raises the unreadable alert: %q", m)
	}
	// The source answers again: the unreadable alert ends, and the day-3 alert is still there.
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.advance(5 * time.Minute)
	f.run()
	m = f.messages()
	if len(m) != 3 || !strings.Contains(m[2], "resolved grading-unreadable") {
		t.Fatalf("recovery: %q", m)
	}
}

func TestFailedDeliveryIsRetried(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.hookCode = 500
	if c := f.run(); c != 1 {
		t.Fatalf("a failed delivery must exit 1, got %d", c)
	}
	f.hookCode = 204
	f.advance(5 * time.Minute)
	if c := f.run(); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing grading-ungraded") {
		t.Fatalf("the message must go out on the next pass: %q", m)
	}
}

func TestSkippedCheckDropsItsRecordsQuietly(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.run()
	f.setConfig(map[string]string{setSkip: "grading"})
	f.advance(5 * time.Minute)
	f.run()
	if len(f.messages()) != 1 {
		t.Errorf("a skipped check posted: %q", f.messages())
	}
	st, _, _ := loadState(f.dir, f.clock)
	if len(st.Alerts) != 0 {
		t.Errorf("records of a skipped check stayed: %+v", st.Alerts)
	}
}

func TestStatusPostsNothingAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	var out bytes.Buffer
	f.app.out = &out
	if c := f.app.cmdStatus(); c != 1 {
		t.Errorf("a firing condition must exit 1: %d", c)
	}
	contains(t, "status output", out.String(), "firing")
	contains(t, "status output", out.String(), "webhook: ready")
	if f.reached != 0 {
		t.Error("status reached the webhook")
	}
	if _, err := os.Stat(statePath(f.dir)); err == nil {
		t.Error("status wrote state.json")
	}
	if strings.Contains(out.String(), f.hook.URL) {
		t.Error("status printed the webhook")
	}
}

func TestRunRefusesWithoutWebhook(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	os.Remove(webhookPath(f.dir))
	if c := f.run(); c != 2 {
		t.Errorf("no webhook: want exit 2, got %d", c)
	}
	if _, err := os.Stat(statePath(f.dir)); err == nil {
		t.Error("a refused run wrote state")
	}
	if f.reached != 0 {
		t.Error("a refused run reached the network")
	}
}

func TestCorruptStateIsSetAside(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(statePath(f.dir), []byte("{not json"), 0o600)
	st, note, err := loadState(f.dir, f.clock)
	if err != nil || note == "" || len(st.Alerts) != 0 {
		t.Fatalf("a damaged state must be set aside: %v %q", err, note)
	}
	if _, err := os.Stat(statePath(f.dir)); err == nil {
		t.Error("the damaged file was left in place")
	}
	m, _ := filepath.Glob(statePath(f.dir) + ".bad-*")
	if len(m) != 1 {
		t.Errorf("the damaged file must be kept aside: %v", m)
	}
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	un, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockDir(dir); err != errLocked {
		t.Errorf("a second lock must report errLocked, got %v", err)
	}
	un()
	un2, err := lockDir(dir)
	if err != nil {
		t.Fatalf("the lock must free on release: %v", err)
	}
	un2()
}

func TestTestCommand(t *testing.T) {
	f := newFixture(t)
	if c := f.app.cmdTest(); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "test message") {
		t.Errorf("%q", m)
	}
}

func TestMessagesAreCut(t *testing.T) {
	f := newFixture(t)
	if err := f.app.send(context.Background(), f.hook.URL+"/h", strings.Repeat("a", 5000)); err != nil {
		t.Fatal(err)
	}
	if m := f.messages(); len(m) != 1 || len(m[0]) > 2000 {
		t.Errorf("a message over the chat limit: %d", len(m[0]))
	}
}

// No file of this directory spells a whole webhook address, and none holds a local path.
func TestSourceNamesNoWebhookAndNoPath(t *testing.T) {
	whole := regexp.MustCompile(`(?i)discord(app)?\.com/api/webhooks/`)
	local := regexp.MustCompile("/mnt/" + "c/|[A-Z]:" + "[/" + string(rune(92)) + string(rune(92)) + "]Users|/home/[a-z]+/")
	files, _ := filepath.Glob("*.go")
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if whole.Match(b) {
			t.Errorf("%s spells a whole webhook address", name)
		}
		if local.Match(b) {
			t.Errorf("%s holds a local path", name)
		}
	}
}

// The mirror build refuses any published command that runs an internal script. This is the same
// shape, with the directory split so that this file does not match it.
func TestSourceRunsNoInternalScript(t *testing.T) {
	dir := "dendra/onch" + "ain-staging/"
	runs := regexp.MustCompile(dir + `[^ ]*[.](sh|py) *[|] *(bash|sh)|(bash|sh) +` + dir + `|< *` + dir + `[^ ]*[.](sh|py)`)
	files, _ := filepath.Glob("*.go")
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if runs.Match(b) {
			t.Errorf("%s holds a command that runs an internal script", name)
		}
	}
}

func TestHelpListsEverySettingWithItsDefault(t *testing.T) {
	var b bytes.Buffer
	usage(&b)
	for _, s := range settingDefs {
		contains(t, "help", b.String(), s.name)
	}
	contains(t, "help", b.String(), fmt.Sprintf("%-38s 90\n", setMemPercent))
	if strings.Contains(b.String(), "DENDRA_ALERT_CHAIN_MEM_MIB") {
		t.Error("help still lists the retired memory setting")
	}
}
