package wire

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

// G76 (audit M2): an unencrypted network address reaches only this machine or a service of the kit's own Docker
// network; anything else goes over TLS, its certificate verified by the system roots.
func TestCheckTransportClearOnlyToLocal(t *testing.T) {
	for _, ok := range []string{
		"https://rpc.example.com", "https://rpc.example.com:443/rpc", "https://203.0.113.7:26657",
		"http://127.0.0.1:26657", "tcp://127.0.0.1:1", "http://127.9.9.9", "tcp://localhost:26657",
		"http://LOCALHOST:1", "tcp://[::1]:26657",
		"HTTPS://rpc.example.com",
	} {
		if err := CheckTransport(ok); err != nil {
			t.Errorf("%s: %v, want accepted", ok, err)
		}
	}
	for _, clear := range []string{
		"http://rpc.example.com", "tcp://203.0.113.7:26657", "http://" + testaddr.Host("192.168.1.0/24", 10) + ":26657", "tcp://" + testaddr.Host("10.0.0.0/24", 1) + ":26657",
		"http://" + testaddr.Host("172.16.0.0/24", 1), "http://[fe80::1]:1", "http://[2001:db8::1]:1", "tcp://node.invalid:26657",
		"http://localhost.example.com", "http://localhost.", "tcp://3232235777:26657", "http://0x7f000001",
		"http://2130706433", "http://0177.0.0.1", "HTTP://rpc.example.com", "http://0.0.0.0:1",
		// A one-label name the kit does not define is resolved by the host's DNS, the home router's search domain
		// included (security review C1). dendra-node too: the mainnet kit's compose declares no such service and joins
		// no network that does, so the name goes to the resolver like any other (second review K1).
		"http://node:26657", "http://relay:8080", "http://corp:8080", "http://ai/", "http://ollama_cpu:11434",
		"tcp://dendra-node:26657", "tcp://DENDRA-NODE:26657", "http://dendra-node:8080", "tcp://dendra-node2:26657",
	} {
		err := CheckTransport(clear)
		if !errors.Is(err, ErrClearRemote) {
			t.Errorf("%s: %v, want ErrClearRemote", clear, err)
		}
	}
	for _, bad := range []string{"", "https://", "ftp://rpc.example.com", "rpc.example.com:26657", "https://u@example.com",
		"tcp://u:p@127.0.0.1:1", "ws://127.0.0.1:1", "://x"} {
		err := CheckTransport(bad)
		if err == nil || errors.Is(err, ErrClearRemote) {
			t.Errorf("%q: %v, want a refusal of the form", bad, err)
		}
	}
}

// A redirect is never followed: a relay or a registry behind https that answers 302 to a plain URL would
// otherwise take the token and the signed headers off TLS. The target is never reached.
func TestHTTPJSONFollowsNoRedirect(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer target.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/elsewhere", code)
		}))
		for _, call := range []func() error{
			func() error { _, _, err := HTTPJSON("GET", from.URL+"/req/k", nil, nil, 5*time.Second); return err },
			func() error {
				_, _, err := NetworkJSON("POST", from.URL+"/res/k", []byte(`{}`), map[string]string{"X-Dendra-Token": "t"}, 5*time.Second, 1<<10)
				return err
			},
		} {
			if err := call(); !errors.Is(err, ErrRedirect) {
				t.Errorf("HTTP %d: %v, want ErrRedirect", code, err)
			}
		}
		from.Close()
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect target was reached %d times", n)
	}
}

// An answer longer than its bound is refused by name, never handed on truncated; an answer of exactly the
// bound is read whole.
func TestHTTPJSONRefusesAnAnswerPastItsBound(t *testing.T) {
	const limit = 1 << 10
	size := atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", int(size.Load()))))
	}))
	defer srv.Close()
	size.Store(limit)
	if b, code, err := NetworkJSON("GET", srv.URL, nil, nil, 5*time.Second, limit); err != nil || code != 200 || len(b) != limit {
		t.Fatalf("an answer of the bound: %d bytes, %d, %v", len(b), code, err)
	}
	size.Store(limit + 1)
	if b, _, err := NetworkJSON("GET", srv.URL, nil, nil, 5*time.Second, limit); !errors.Is(err, ErrBodyBound) || b != nil {
		t.Fatalf("an answer past the bound: %d bytes, %v, want ErrBodyBound and nothing", len(b), err)
	}
	size.Store(MaxHTTPBody + 1)
	if b, _, err := HTTPJSON("GET", srv.URL, nil, nil, 30*time.Second); !errors.Is(err, ErrBodyBound) || b != nil {
		t.Fatalf("an engine answer past MaxHTTPBody: %d bytes, %v, want ErrBodyBound", len(b), err)
	}
}

// The certificate of an https address is verified by the system roots: a certificate they do not know is a
// refusal, before any byte of the request leaves.
func TestNetworkJSONRefusesAnUnknownCertificate(t *testing.T) {
	var reached atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	_, _, err := NetworkJSON("GET", srv.URL+"/list", nil, map[string]string{"X-Dendra-Token": "t"}, 5*time.Second, 1<<10)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a self-signed certificate: %v, want a certificate refusal", err)
	}
	if _, _, err := HTTPJSON("GET", srv.URL, nil, nil, 5*time.Second); err == nil {
		t.Fatal("the engine client accepted a self-signed certificate")
	}
	if reached.Load() != 0 {
		t.Fatal("the handler ran: the request crossed an unverified TLS session")
	}
}

// NetworkJSON and NetworkClient hold every request to the transport rule before it is dialled: a clear address
// of a remote host is refused, and nothing is sent (the token of the relay never leaves unencrypted).
func TestNetworkClientRefusesClearRemoteBeforeDialling(t *testing.T) {
	if _, _, err := NetworkJSON("GET", "http://relay.example.invalid/list", nil, map[string]string{"X-Dendra-Token": "t"},
		5*time.Second, 1<<10); !errors.Is(err, ErrClearRemote) {
		t.Fatalf("NetworkJSON to a clear remote: %v, want ErrClearRemote", err)
	}
	req, _ := http.NewRequest("POST", "http://203.0.113.9:1/report", nil)
	t0 := time.Now()
	if _, err := NetworkClient(30*time.Second, nil).Do(req); !errors.Is(err, ErrClearRemote) {
		t.Fatalf("NetworkClient to a clear remote: %v, want ErrClearRemote", err)
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatal("the refusal waited for a dial")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	if _, code, err := NetworkJSON("GET", srv.URL, nil, nil, 5*time.Second, 1<<10); err != nil || code != 200 {
		t.Fatalf("an unencrypted loopback address: %d, %v, want served", code, err)
	}
}

// A request built by hand is judged on the fields the client dials, not on the string they print: an Opaque
// that prints a local address while the Host is remote is refused before any dial (security review C4).
func TestNetworkClientJudgesTheDialledFields(t *testing.T) {
	req := &http.Request{Method: "GET", Header: http.Header{"X-Dendra-Token": {"t"}},
		URL: &url.URL{Scheme: "http", Host: "203.0.113.7:0", Opaque: "//localhost/list"}}
	if got := req.URL.String(); got != "http://localhost/list" {
		t.Fatalf("the hand-built URL prints %q: the case no longer hides its host", got)
	}
	_, err := NetworkClient(5*time.Second, nil).Do(req)
	if err == nil || !strings.Contains(err.Error(), "is not a tcp, http or https address") {
		t.Fatalf("a hand-built request whose Host is remote: %v, want the transport rule's refusal", err)
	}
}

// An unencrypted request never crosses the environment's proxy, which would read it whole, the relay token included;
// an https request still may (security review C3). The proxy settings are read once per process: the case runs in a
// child process that starts with them set.
func TestNetworkClientNeverProxiesClear(t *testing.T) {
	if os.Getenv("KIT_TLS_PROXY_CHILD") == "1" {
		base := NetworkClient(time.Second, nil).Transport.(checked).base.(*http.Transport)
		// A remote host: Go never proxies a loopback one, so only a remote host tells tlsOnlyProxy apart. The proxy
		// is asked directly here; the transport rule refuses this request before it, in RoundTrip.
		clear, _ := http.NewRequest("GET", "http://relay.example.invalid:1/list", nil)
		if p, err := base.Proxy(clear); p != nil || err != nil {
			t.Fatalf("a clear request goes through the proxy %v (%v)", p, err)
		}
		tls, _ := http.NewRequest("GET", "https://relay.example.invalid/list", nil)
		if p, err := base.Proxy(tls); err != nil || p == nil || p.Host != "127.0.0.1:9" {
			t.Fatalf("an https request: proxy %v (%v), want the environment's", p, err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNetworkClientNeverProxiesClear$", "-test.count=1")
	cmd.Env = append(os.Environ(), "KIT_TLS_PROXY_CHILD=1", "HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9",
		"http_proxy=http://127.0.0.1:9", "https_proxy=http://127.0.0.1:9", "NO_PROXY=", "no_proxy=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
}
