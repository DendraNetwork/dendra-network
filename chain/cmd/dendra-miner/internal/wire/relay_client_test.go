package wire

import (
	"net/http"
	"testing"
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
