package engine

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
)

// G109: each generation the engine answers notes its speed, which the hardware report then carries
// (step_hwsend_bench.py, case hwsend:engine-speed-writer); before, a Go miner sent null.
func TestGenerateNotesTheEngineSpeed(t *testing.T) {
	hwsend.ResetSpeeds()
	defer hwsend.ResetSpeeds()
	path := filepath.Join(t.TempDir(), "speed.json")
	t.Setenv(hwsend.SpeedFileEnv, path)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`{"response": "one two three four five six", "eval_duration": 3000000000, "prompt_eval_count": 4, "eval_count": 6}`))
	}))
	defer srv.Close()
	e := &Engine{Name: "ollama", Endpoint: srv.URL, Model: "bench-model"}
	if _, _, _, err := e.Generate("hello", 64, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	got := hwsend.ReadSpeeds(path, time.Now())
	if got.Why != "" || got.Values["bench-model"] != 2 {
		t.Fatalf("speed read back: %+v", got)
	}
	// The mock engine answers no generation of a card: it notes nothing.
	hwsend.ResetSpeeds()
	other := filepath.Join(t.TempDir(), "speed.json")
	t.Setenv(hwsend.SpeedFileEnv, other)
	if _, _, _, err := (&Engine{Name: "mock", Model: "m"}).Generate("hello", 64, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := hwsend.ReadSpeeds(other, time.Now()); got.Why != hwsend.NoWriter {
		t.Fatalf("the mock engine noted a speed: %+v", got)
	}
}
