package wire

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// One client serves every call while the default transport stays; a new default transport is followed, as the
// judge's benches route their requests through their own server (judge_split_test.go).
func TestRelayClientFollowsTheDefaultTransport(t *testing.T) {
	first := RelayHTTPClient()
	if RelayHTTPClient() != first {
		t.Fatal("the relay client was not kept between calls")
	}
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	http.DefaultTransport = saved.(*http.Transport).Clone()
	if RelayHTTPClient() == first {
		t.Fatal("a new default transport kept the old relay client")
	}
}

// A call made while the relay holds another one opens a second connection, which closes after its use.
func TestRelayClientKeepsOneConnection(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	both := make(chan struct{})
	arrived := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		if arrived++; arrived == 2 {
			close(both)
		}
		mu.Unlock()
		<-both
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if open[c] = true; s == http.StateClosed {
			delete(open, c)
		}
	}
	srv.Start()
	defer srv.Close()
	client := NewRelayHTTPClient()
	defer client.CloseIdleConnections()
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() {
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		})
	}
	calls.Wait()
	kept := 0
	for range 1000 {
		mu.Lock()
		kept = len(open)
		mu.Unlock()
		if kept == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if kept != 1 {
		t.Fatalf("%d connections stay open to the relay", kept)
	}
}
