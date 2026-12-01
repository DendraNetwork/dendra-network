package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Integration tests for the hardening of the chat-completions gateway, against a live server
// on the loopback address, exactly as the prototype's bench drives it: a Bearer token is
// mandatory, /health stays public so a probe does not need a credential, the request body is
// capped, a body that is not application/json is refused before any job opens, and CORS is
// closed by default and limited to exactly one configured origin when set. Each of these
// fails open if it regresses, which is why they are asserted against a live server rather
// than against the handler in isolation.

// envReader answers like os.Getenv over a fixed map: a name the map does not carry reads as
// unset, which is what a reload of the module would see.
func envReader(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// bootGateway loads the configuration from the values, builds the gateway and serves it on an
// ephemeral loopback port, the two things the prototype's _boot does with an import and a
// reload. The returned cleanup closes the server.
func bootGateway(t *testing.T, values map[string]string) (*gateway, string) {
	t.Helper()
	cfg, err := loadConfig(envReader(values))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, srv.URL
}

// request returns (status, headers) of one call, and the body the caller asks for.
func request(t *testing.T, url, method, path string, headers map[string]string, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header, buf.String()
}

func Test_bearer_required_and_caps(t *testing.T) {
	g, url := bootGateway(t, map[string]string{
		"DENDRA_API_KEY": "sk-test", "DENDRA_MAX_BODY": "100",
	})
	// /v1/models asks the chain's registry through the job engine (model_accepted_test.go holds
	// those cases); this bench is about the Bearer, so the engine is a stub that names no models.
	g.jobs = &stubJobs{}
	// health stays public: a probe does not need a credential
	if code, _, _ := request(t, url, "GET", "/health", nil, nil); code != 200 {
		t.Errorf("/health answered %d, want 200", code)
	}
	if code, _, _ := request(t, url, "GET", "/v1/models", nil, nil); code != 401 {
		t.Errorf("/v1/models without a Bearer answered %d, want 401", code)
	}
	if code, _, _ := request(t, url, "GET", "/v1/models",
		map[string]string{"Authorization": "Bearer sk-test"}, nil); code != 200 {
		t.Errorf("/v1/models with the right Bearer answered %d, want 200", code)
	}
	if code, _, _ := request(t, url, "GET", "/v1/models",
		map[string]string{"Authorization": "Bearer wrong"}, nil); code != 401 {
		t.Errorf("/v1/models with a wrong Bearer answered %d, want 401", code)
	}
	if code, _, _ := request(t, url, "POST", "/v1/chat/completions", nil, []byte("{}")); code != 401 {
		t.Errorf("POST without a Bearer answered %d, want 401", code)
	}
	big := append([]byte(`{"messages":"`), bytes.Repeat([]byte("a"), 300)...)
	big = append(big, '"', '}')
	code, _, _ := request(t, url, "POST", "/v1/chat/completions", map[string]string{
		"Authorization": "Bearer sk-test", "Content-Type": "application/json",
	}, big)
	if code != 413 {
		t.Errorf("a body over MAX_BODY answered %d, want 413", code)
	}
}

// stubRun replaces the whole flow, the way the prototype's bench replaces run_dendra, so the
// media-type check is measured with no job behind it.
func stubRun(g *gateway, calls *int) {
	g.run = func([]chatMessage, string, string, string) (string, outcome) {
		*calls++
		return "ok", outcome{}
	}
}

func Test_only_a_json_body_opens_a_job(t *testing.T) {
	g, url := bootGateway(t, map[string]string{
		"DENDRA_API_KEY": "sk-test", "DENDRA_MAX_BODY": "1000",
	})
	calls := 0
	stubRun(g, &calls)
	// A third-party page can make a browser send text/plain, a form encoding or multipart
	// without a preflight. Each of them must stop at 415, before the body is read and before
	// any job is opened.
	body := []byte(`{"model":"dendra","messages":[{"role":"user","content":"hello"}]}`)
	for _, ct := range []string{
		"text/plain", "text/plain;charset=UTF-8", "application/x-www-form-urlencoded",
		"multipart/form-data; boundary=x", "application/jsonx", "",
	} {
		headers := map[string]string{"Authorization": "Bearer sk-test", "Content-Type": ct}
		if code, _, _ := request(t, url, "POST", "/v1/chat/completions", headers, body); code != 415 {
			t.Errorf("Content-Type %q answered %d, want 415", ct, code)
		}
	}
	if calls != 0 {
		t.Errorf("a refused body opened %d job(s)", calls)
	}
	// The check runs before the body is read: an oversized text/plain body is a 415, not a 413.
	if code, _, _ := request(t, url, "POST", "/v1/chat/completions", map[string]string{
		"Authorization": "Bearer sk-test", "Content-Type": "text/plain",
	}, bytes.Repeat([]byte("a"), 5000)); code != 415 {
		t.Errorf("an oversized text/plain body answered %d, want 415", code)
	}
	// Without the Bearer, the 401 still comes first.
	if code, _, _ := request(t, url, "POST", "/v1/chat/completions", map[string]string{
		"Authorization": "Bearer wrong", "Content-Type": "text/plain",
	}, body); code != 401 {
		t.Errorf("a wrong Bearer answered %d, want 401", code)
	}
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "Application/JSON"} {
		if code, _, _ := request(t, url, "POST", "/v1/chat/completions", map[string]string{
			"Authorization": "Bearer sk-test", "Content-Type": ct,
		}, body); code != 200 {
			t.Errorf("Content-Type %q answered %d, want 200", ct, code)
		}
	}
	if calls != 3 {
		t.Errorf("%d job(s) opened, want one per JSON request", calls)
	}
}

func Test_cors_off_by_default(t *testing.T) {
	_, url := bootGateway(t, map[string]string{})
	_, headers, _ := request(t, url, "GET", "/health", nil, nil)
	if headers.Get("Access-Control-Allow-Origin") != "" {
		t.Error("no CORS header may be emitted by default")
	}
}

func Test_cors_restricted_when_set(t *testing.T) {
	_, url := bootGateway(t, map[string]string{"DENDRA_CORS_ORIGIN": "http://localhost:8080"})
	_, headers, _ := request(t, url, "GET", "/health", nil, nil)
	if got := headers.Get("Access-Control-Allow-Origin"); got != "http://localhost:8080" {
		t.Errorf("Access-Control-Allow-Origin = %q, want exactly the configured origin", got)
	}
}
