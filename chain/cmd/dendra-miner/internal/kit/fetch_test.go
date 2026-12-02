package kit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// G33: the network-info text is read over TLS only (StatusOf refuses a config URL that is not https), and a
// redirect does not take the read off TLS: a redirect to plain http is refused before any request is made there.
func TestFetchFollowsHTTPSRedirectsOnly(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		_, _ = w.Write([]byte("KIT_MIN=999\n"))
	}))
	defer plain.Close()
	var tlsSrv *httptest.Server
	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-plain":
			http.Redirect(w, r, plain.URL+"/info", http.StatusFound)
		case "/to-tls":
			http.Redirect(w, r, tlsSrv.URL+"/info", http.StatusFound)
		default:
			_, _ = w.Write([]byte("KIT_VERSION=18\n"))
		}
	}))
	defer tlsSrv.Close()

	saved := fetchClient.Transport
	fetchClient.Transport = tlsSrv.Client().Transport
	defer func() { fetchClient.Transport = saved }()

	if got, err := Fetch(tlsSrv.URL + "/to-tls"); err != nil || !strings.Contains(got, "KIT_VERSION=18") {
		t.Fatalf("an https redirect to https: %q, %v", got, err)
	}
	if got, err := Fetch(tlsSrv.URL + "/to-plain"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("a redirect to plain http was followed: %q, %v", got, err)
	}
	if n := plainHits.Load(); n != 0 {
		t.Fatalf("the plain http server was reached %d time(s)", n)
	}
}
