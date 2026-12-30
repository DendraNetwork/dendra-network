package main

import (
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

// The front check: the public https front must answer a CometBFT /status. Every server here is a TLS server on
// loopback, and the app trusts its certificate through the transport of its client, so the real client policy
// (timeout, no redirect) is the one under test.

const frontGoodBody = `{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"1234567","catching_up":false}}}`

// frontApp builds an app whose front URL is url and whose client trusts srv, when there is one.
func frontApp(t *testing.T, url string, srv *httptest.Server, extra map[string]string) *app {
	t.Helper()
	env := baseEnv(t, extra)
	env[setFrontURL] = url
	cfg, err := loadConfig(envOf(env))
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(cfg, io.Discard)
	if srv != nil {
		a.client.Transport = srv.Client().Transport
	}
	return a
}

func frontServe(t *testing.T, code int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFrontAnswers(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		body    string
		wantErr string // empty: the read must be OK
	}{
		{"ok", 200, frontGoodBody, ""},
		{"ok with a height of one digit", 200, `{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"1"}}}`, ""},
		{"HTTP 500", 500, frontGoodBody, "HTTP 500 instead of 200"},
		{"HTTP 403 from the gate", 403, `{"error":"forbidden"}`, "HTTP 403 instead of 200"},
		{"HTTP 404", 404, "not found", "HTTP 404 instead of 200"},
		{"HTTP 502 from a proxy with a dead upstream", 502, "bad gateway", "HTTP 502 instead of 200"},
		{"a redirect is not followed", 301, frontGoodBody, "HTTP 301 instead of 200"},
		{"HTTP 204 is not 200", 204, "", "HTTP 204 instead of 200"},
		{"not JSON", 200, "<html>Caddy</html>", "the answer is not JSON"},
		{"empty body", 200, "", "the answer is not JSON"},
		{"JSON of another shape", 200, `[1,2,3]`, "the answer is not JSON"},
		{"empty object", 200, `{}`, "lacks result.sync_info.latest_block_height"},
		{"no result", 200, `{"error":{"code":-32603}}`, "lacks result.sync_info.latest_block_height"},
		{"null result", 200, `{"result":null}`, "lacks result.sync_info.latest_block_height"},
		{"no sync_info", 200, `{"result":{"node_info":{}}}`, "lacks result.sync_info.latest_block_height"},
		{"no height", 200, `{"result":{"sync_info":{"catching_up":false}}}`, "lacks result.sync_info.latest_block_height"},
		{"null height", 200, `{"result":{"sync_info":{"latest_block_height":null}}}`, "lacks result.sync_info.latest_block_height"},
		{"height is a number", 200, `{"result":{"sync_info":{"latest_block_height":1234}}}`, "is not a string of digits"},
		{"height is empty", 200, `{"result":{"sync_info":{"latest_block_height":""}}}`, "is not a string of digits"},
		{"height has a letter", 200, `{"result":{"sync_info":{"latest_block_height":"12a4"}}}`, "is not a string of digits"},
		{"height is negative", 200, `{"result":{"sync_info":{"latest_block_height":"-5"}}}`, "is not a string of digits"},
		{"height is fractional", 200, `{"result":{"sync_info":{"latest_block_height":"1.5"}}}`, "is not a string of digits"},
		{"height has spaces", 200, `{"result":{"sync_info":{"latest_block_height":" 12 "}}}`, "is not a string of digits"},
		{"height is too long", 200, `{"result":{"sync_info":{"latest_block_height":"` + strings.Repeat("9", 20) + `"}}}`, "is not a string of digits"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := frontServe(t, c.code, c.body)
			a := frontApp(t, srv.URL+"/rpc/status", srv, nil)
			r := a.checkFront(t.Context())
			if len(r.Findings) != 0 {
				t.Fatalf("a failed read is an error of the check, not a finding: %+v", r.Findings)
			}
			if c.wantErr == "" {
				if r.Err != nil {
					t.Fatalf("a healthy front must read: %v", r.Err)
				}
				contains(t, "note", r.Note, "height")
				return
			}
			if r.Err == nil {
				t.Fatalf("the read must fail with %q", c.wantErr)
			}
			contains(t, "error", r.Err.Error(), c.wantErr)
			contains(t, "error", r.Err.Error(), "the public front "+srv.URL+"/rpc/status is not healthy")
		})
	}
}

func TestFrontOkNamesTheHeight(t *testing.T) {
	srv := frontServe(t, 200, frontGoodBody)
	r := frontApp(t, srv.URL+"/rpc/status", srv, nil).checkFront(t.Context())
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	contains(t, "note", r.Note, "1234567")
}

func TestFrontReadsTheGivenPathOnly(t *testing.T) {
	var path atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.Method + " " + r.URL.RequestURI())
		io.WriteString(w, frontGoodBody)
	}))
	t.Cleanup(srv.Close)
	if r := frontApp(t, srv.URL+"/rpc/status", srv, nil).checkFront(t.Context()); r.Err != nil {
		t.Fatal(r.Err)
	}
	if got := path.Load(); got != "GET /rpc/status" {
		t.Errorf("the front must be read with one GET of the given URL, saw %v", got)
	}
}

// A redirect would carry the read to a host nobody checked, and a front that only redirects is not answering as a node.
func TestFrontDoesNotFollowARedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/good", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, frontGoodBody) })
	mux.HandleFunc("/rpc/status", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/good", http.StatusFound) })
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	r := frontApp(t, srv.URL+"/rpc/status", srv, nil).checkFront(t.Context())
	if r.Err == nil {
		t.Fatal("a redirect to a good answer must not pass")
	}
	contains(t, "error", r.Err.Error(), "HTTP 302 instead of 200")
}

func TestFrontConnectionRefused(t *testing.T) {
	// A closed port refuses, but on a loaded host another process may bind the same ephemeral port between the
	// close and the read, and the read then meets that server instead (red once in the parallel battery of
	// 2026-11-28 on 7280057, green 3000 times alone). Three fresh ports are tried: a check that does not name a
	// refusal as one fails all three.
	var seen []string
	for try := 0; try < 3; try++ {
		srv := frontServe(t, 200, frontGoodBody)
		url := srv.URL + "/rpc/status"
		srv.Close() // the port now refuses
		r := frontApp(t, url, srv, nil).checkFront(t.Context())
		if r.Err != nil && len(r.Findings) == 0 && strings.Contains(r.Err.Error(), "connection refused") {
			return
		}
		seen = append(seen, fmt.Sprintf("%+v", r))
	}
	t.Fatalf("a dead front must be an error of the check that names the refusal; three ports tried: %v", seen)
}

func TestFrontTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	a := frontApp(t, srv.URL+"/rpc/status", srv, map[string]string{setReadS: "1"})
	a.client.Timeout = 150 * time.Millisecond
	start := time.Now()
	r := a.checkFront(t.Context())
	if r.Err == nil || len(r.Findings) != 0 {
		t.Fatalf("a front that does not answer must be an error of the check: %+v", r)
	}
	contains(t, "error", r.Err.Error(), "no answer within 1 s")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the read took %v: the timeout of the client was not honored", d)
	}
}

func TestFrontUsesTheReadTimeoutSetting(t *testing.T) {
	a := frontApp(t, "https://api.example.org/rpc/status", nil, map[string]string{setReadS: "7"})
	if a.client.Timeout != 7*time.Second {
		t.Errorf("the front read must use %s: the client waits %v", setReadS, a.client.Timeout)
	}
}

func TestFrontTLSErrorWhenTheCertificateIsNotTrusted(t *testing.T) {
	srv := frontServe(t, 200, frontGoodBody)
	// No transport of the test server: the default roots do not know its certificate, as for a front that serves
	// an expired or a foreign certificate.
	r := frontApp(t, srv.URL+"/rpc/status", nil, nil).checkFront(t.Context())
	if r.Err == nil || len(r.Findings) != 0 {
		t.Fatalf("an untrusted certificate must be an error of the check: %+v", r)
	}
	contains(t, "error", r.Err.Error(), "TLS error")
}

func TestFrontUnsetIsNotApplicable(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	t.Cleanup(srv.Close)
	a := frontApp(t, "", srv, nil)
	r := a.checkFront(t.Context())
	if r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("an unset URL must be quiet: %+v", r)
	}
	contains(t, "note", r.Note, "dormant")
	contains(t, "note", r.Note, setFrontURL)
	if calls.Load() != 0 {
		t.Errorf("an unset URL must read nothing, the server saw %d calls", calls.Load())
	}
}

func TestFrontURLSetting(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv(t, nil)))
	if err != nil || c.frontURL != "" {
		t.Fatalf("the default must be empty (check off): %v %q", err, c.frontURL)
	}
	for _, ok := range []string{"https://api.dendranetwork.com/rpc/status", "https://127.0.0.1:8443/rpc/status", "https://example.org"} {
		c, err := loadConfig(envOf(baseEnv(t, map[string]string{setFrontURL: ok})))
		if err != nil || c.frontURL != ok {
			t.Errorf("%q must load: %v %q", ok, err, c.frontURL)
		}
	}
	for _, bad := range []string{
		"http://api.dendranetwork.com/rpc/status", "HTTP://api.dendranetwork.com/rpc/status", "api.dendranetwork.com/rpc/status",
		"//api.dendranetwork.com/rpc/status", "/rpc/status", "ftp://api.dendranetwork.com/rpc/status", "https://", "https:///rpc/status",
		"https://user:secret@example.com/rpc/status", "https:api.dendranetwork.com", "  ", "https://exa mple.org/",
	} {
		_, err := loadConfig(envOf(baseEnv(t, map[string]string{setFrontURL: bad})))
		if err == nil {
			t.Errorf("%q was accepted", bad)
			continue
		}
		contains(t, "refusal of "+bad, err.Error(), setFrontURL)
	}
	// A refusal never prints a credential.
	for _, bad := range []string{"https://user:secret@example.com/", "https://user:secret@exa mple.org/", "http://user:secret@example.org/"} {
		_, err = loadConfig(envOf(baseEnv(t, map[string]string{setFrontURL: bad})))
		if err == nil {
			t.Errorf("%q was accepted", bad)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the refusal echoes a credential: %v", err)
		}
	}
}

func TestFrontURLSettingFromTheSettingsFile(t *testing.T) {
	home := t.TempDir()
	if err := writeSettings(home, setFrontURL+"=http://api.dendranetwork.com/rpc/status\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(envOf(map[string]string{"HOME": home})); err == nil {
		t.Error("an http:// URL in the settings file was accepted")
	}
	if err := writeSettings(home, setFrontURL+"=https://api.dendranetwork.com/rpc/status\n"); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(envOf(map[string]string{"HOME": home}))
	if err != nil || c.frontURL != "https://api.dendranetwork.com/rpc/status" {
		t.Errorf("the settings file must set the front URL: %v %q", err, c.frontURL)
	}
}

func TestFrontIsListedEverywhere(t *testing.T) {
	if !strings.Contains(settingsHelp(), setFrontURL) {
		t.Errorf("%s is not in the help", setFrontURL)
	}
	if got := checkNames[len(checkNames)-1]; got != "front" {
		t.Errorf("front must be the last check, the last is %q", got)
	}
	env := baseEnv(t, map[string]string{setSkip: "front"})
	c, err := loadConfig(envOf(env))
	if err != nil || !c.skip["front"] {
		t.Errorf("front must be a name %s accepts: %v", setSkip, err)
	}
	for _, d := range settingDefs {
		if d.name == setSkip {
			contains(t, "doc of "+setSkip, d.doc, "disk, front")
		}
	}
}

// Whole passes through the fixture: a front that fails is counted like an unreadable node, fires after
// DENDRA_ALERT_UNKNOWN_PASSES passes, and is resolved when the front answers again.
func TestFrontFailureFiresAfterUnknownPasses(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	var code atomic.Int32
	code.Store(200)
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(code.Load()))
		if code.Load() == 200 {
			io.WriteString(w, frontGoodBody)
		}
	}))
	t.Cleanup(front.Close)
	f.app.client.Transport = front.Client().Transport
	f.setConfig(map[string]string{setFrontURL: front.URL + "/rpc/status", setSkip: "proof,interval"})

	f.advance(5 * time.Minute)
	if c := f.run(); c != 0 || len(f.messages()) != 0 {
		t.Fatalf("a healthy front must be quiet: exit %d, %q", c, f.messages())
	}
	code.Store(500)
	for i := 0; i < 2; i++ {
		f.advance(5 * time.Minute)
		f.run()
	}
	if len(f.messages()) != 0 {
		t.Fatalf("two failed passes must stay quiet, as for the node: %q", f.messages())
	}
	f.advance(5 * time.Minute)
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "firing front-unreadable") {
		t.Fatalf("the third failed pass must fire front-unreadable: %q", m)
	}
	contains(t, "alert", m[0], "HTTP 500 instead of 200")
	code.Store(200)
	f.advance(5 * time.Minute)
	f.run()
	m = f.messages()
	if len(m) != 2 || !strings.Contains(m[1], "resolved front-unreadable") {
		t.Fatalf("an answering front must resolve the alert: %q", m)
	}
}

func TestFrontOffByDefaultInAPass(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	st := newState()
	for _, nr := range f.app.evaluate(t.Context(), &st) {
		if nr.name != "front" {
			continue
		}
		if nr.res.Err != nil || len(nr.res.Findings) != 0 || !strings.Contains(nr.res.Note, "dormant") {
			t.Errorf("an unset front must be dormant: %+v", nr.res)
		}
		return
	}
	t.Error("the front check did not run")
}

func TestFrontSkip(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	var calls atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	t.Cleanup(front.Close)
	f.app.client.Transport = front.Client().Transport
	f.setConfig(map[string]string{setFrontURL: front.URL, setSkip: "proof,interval,front"})
	st := newState()
	for _, nr := range f.app.evaluate(t.Context(), &st) {
		if nr.name == "front" {
			t.Error("a skipped front check ran")
		}
	}
	if calls.Load() != 0 {
		t.Errorf("a skipped front check still read the front %d times", calls.Load())
	}
}

// writeSettings puts a settings file in the state directory of home.
func writeSettings(home, text string) error {
	dir := filepath.Join(home, ".dendra-alert")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "settings"), []byte(text), 0o600)
}
