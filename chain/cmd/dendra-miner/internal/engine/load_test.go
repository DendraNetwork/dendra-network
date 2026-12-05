package engine

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Ollama ties cold startup to the generate request's context. Advance a 45-second
// startup on a virtual clock so both the client timeout and its cancellation run.
type coldStartTransport struct{}

func (coldStartTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(45 * time.Second):
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"done":true,"done_reason":"load"}`)), Header: make(http.Header)}, nil
	}
}

func TestColdLoadUsesInferenceTimeout(t *testing.T) {
	transport := http.DefaultTransport
	http.DefaultTransport = coldStartTransport{}
	t.Cleanup(func() { http.DefaultTransport = transport })
	for _, tc := range []struct {
		timeout string
		want    bool
		elapsed time.Duration
	}{
		{"60", true, 45 * time.Second}, {"5", false, 5 * time.Second},
	} {
		t.Run(tc.timeout, func(t *testing.T) {
			t.Setenv("OLLAMA_TIMEOUT", tc.timeout)
			synctest.Test(t, func(t *testing.T) {
				e := Engine{Name: "ollama", Endpoint: "http://localhost", Model: "worker"}
				start := time.Now()
				got := e.Load()
				if elapsed := time.Since(start); got != tc.want || elapsed != tc.elapsed {
					t.Fatalf("cold load with %ss budget: loaded=%v after %v", tc.timeout, got, elapsed)
				}
			})
		})
	}
}
