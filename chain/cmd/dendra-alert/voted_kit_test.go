package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVotedKitHeight(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "empty")
	if err := os.WriteFile(env, nil, 0600); err != nil {
		t.Fatal(err)
	}
	a := newApp(config{envFile: env, restURL: "https://node.invalid", capacity: "https://node.invalid/capacity"}, io.Discard)
	height := "99"
	a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		data := `{"params":{"min_kit_version":"0","next_min_kit_version":"13","next_min_kit_version_height":"100"}}`
		if r.URL.Path == "/capacity" {
			data = `{"verified":{"live_nodes":1,"kit_versions":{"12":1}}}`
		}
		h := make(http.Header)
		h.Set("X-Cosmos-Block-Height", height)
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	read := func() jobsParamsState { return a.readJobsParams(context.Background(), a.cfg.restURL) }
	before := read()
	view, _ := json.Marshal(dashView(networkState{Params: before}))
	if !strings.Contains(string(view), "kit 13 at block 100") || !strings.Contains(string(view), "1 block left") || !before.MinKitVersion.ok || before.MinKitVersion.n != 0 {
		t.Error("missing the pending vote at height 99")
	}
	r := a.checkKit(context.Background())
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Text, "kit 13 at block 100") {
		t.Errorf("no alert without a relay deadline: %+v", r)
	}
	height = "100"
	if got := read().MinKitVersion; !got.ok || got.n != 13 {
		t.Errorf("wrong floor at activation: %v", got)
	}
	height = ""
	if read().MinKitVersion.ok {
		t.Error("accepted a vote without its response height")
	}
}

func TestConflictingKitHeights(t *testing.T) {
	a := newApp(config{restURL: "http://node.invalid"}, io.Discard)
	a.client.Transport = boardWorkloadTransport(func(*http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Add("X-Cosmos-Block-Height", "100")
		h.Add("Grpc-Metadata-X-Cosmos-Block-Height", "99")
		body := `{"params":{"min_kit_version":"10","next_min_kit_version":"13","next_min_kit_version_height":"100"}}`
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	got := a.readJobsParams(t.Context(), a.cfg.restURL)
	if got.MinKitVersion.ok || len(got.Errs) == 0 {
		t.Errorf("used a disputed activation height: %+v", got)
	}
}
