package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidatorForwarderOnlySubmitsReports(t *testing.T) {
	dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "r")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	seen := make(chan string, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
		w.WriteHeader(204)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- forwardReports(ctx, path, upstream.URL+"/hw-report") }()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	defer client.CloseIdleConnections()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		stat, err := os.Stat(path)
		if err == nil && stat.Mode().Perm() == 0600 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("private observer socket did not start")
		}
	}
	for route, expected := range map[string]int{"/v1/report": 204, "/v1/enroll": 404, "/view": 404} {
		req, err := http.NewRequest(http.MethodPost, "http://localhost"+route, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "private-fixture")
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != expected {
			t.Fatalf("%s returned %d", route, r.StatusCode)
		}
	}
	select {
	case out := <-seen:
		if out != "POST /hw-report/v1/report " {
			t.Fatalf("forwarded request was not isolated: %q", out)
		}
	default:
		t.Fatal("upstream did not receive a report")
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
