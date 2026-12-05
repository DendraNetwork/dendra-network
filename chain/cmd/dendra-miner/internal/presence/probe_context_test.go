package presence

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The probe asks the served model with the context of a served job (Generator.Context, the serve gate's num_ctx),
// so that the engine does not load the model again with another context; without one it asks none.
func TestGeneratorImposesTheContext(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Options map[string]any `json:"options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&d)
		got = d.Options
		_, _ = io.WriteString(w, `{"response":"ready","prompt_eval_count":1,"eval_count":1}`)
	}))
	defer server.Close()
	ctx := 8192
	g := Generator{Endpoint: server.URL, Model: "m", Context: func() int { return ctx }}
	if _, err := g.Generate("ping", 64, time.Second); err != nil {
		t.Fatal(err)
	}
	if n, ok := got["num_ctx"].(float64); !ok || n != 8192 {
		t.Fatalf("options %v: num_ctx 8192 expected", got)
	}
	ctx = 0
	if _, err := g.Generate("ping", 64, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, set := got["num_ctx"]; set {
		t.Fatalf("options %v: no num_ctx expected without a context", got)
	}
	if _, err := (Generator{Endpoint: server.URL, Model: "m"}).Generate("ping", 64, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, set := got["num_ctx"]; set {
		t.Fatalf("options %v: no num_ctx expected without a context reader", got)
	}
}

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReasoningModelPresence(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, tc := range []struct{ response, state string }{
		{"ready", Answered}, {"<think>private</think>", Silent}, {"", Silent},
	} {
		http.DefaultTransport = probeTransport(func(r *http.Request) (*http.Response, error) {
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			answer := tc.response
			if answer == "ready" && request["think"] != false {
				answer = ""
			}
			body, _ := json.Marshal(map[string]string{"response": answer, "thinking": "private"})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
		})
		got := ProbeGeneration(Generator{Endpoint: "http://localhost", Model: "bench"}, 1, time.Now)
		if got.State != tc.state {
			t.Errorf("response %q: got %s, want %s", tc.response, got.State, tc.state)
		}
	}
}
