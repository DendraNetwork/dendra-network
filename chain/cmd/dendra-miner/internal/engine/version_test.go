package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
)

// The engine's name in a registry compute configuration is "ollama-" and the version GET /api/version answers;
// an answer without a version that reads is an error, never a guess.
func TestVersion(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"read", `{"version":"0.34.4"}`, 200, "ollama-0.34.4"},
		{"candidate", `{"version":"0.35.0-rc1"}`, 200, "ollama-0.35.0-rc1"},
		{"error", `{"error":"x"}`, 500, ""},
		{"no version", `{}`, 200, ""},
		{"not text", `{"version":34}`, 200, ""},
		{"not a version", `{"version":"0.34 4"}`, 200, ""},
		{"upper case", `{"version":"V0.34"}`, 200, ""},
		{"not json", `nope`, 200, ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/version" {
				w.WriteHeader(404)
				return
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		got, err := Version(srv.URL + "/")
		srv.Close()
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
	if _, err := Version(""); err == nil {
		t.Error("no endpoint read as a version")
	}
}

// Every generation carries num_ctx when the gate set the context of the model (Engine.NumCtx), and none when it
// did not, so that a model without a registry record runs as before.
func TestGenerateImposesTheContext(t *testing.T) {
	var options map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Options map[string]any `json:"options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&d)
		options = d.Options
		_, _ = io.WriteString(w, `{"response":"ok","prompt_eval_count":1,"eval_count":1}`)
	}))
	defer srv.Close()
	t.Setenv(hwsend.SpeedFileEnv, filepath.Join(t.TempDir(), "speed.json"))
	e := Engine{Name: "ollama", Endpoint: srv.URL, Model: "text-a", NumCtx: 8192}
	if _, _, _, err := e.Generate("hello", 64, 0); err != nil {
		t.Fatal(err)
	}
	if n, ok := options["num_ctx"].(float64); !ok || n != 8192 {
		t.Fatalf("options %v: num_ctx 8192 expected", options)
	}
	e.NumCtx = 0
	if _, _, _, err := e.Generate("hello", 64, 0); err != nil {
		t.Fatal(err)
	}
	if _, set := options["num_ctx"]; set {
		t.Fatalf("options %v: no num_ctx expected without a context", options)
	}
}
