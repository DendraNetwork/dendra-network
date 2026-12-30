package selftest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

// C5 reads the queue with the relay token, through the network client, which never hands a clear request to the
// environment's proxy (second review K2). The relay is declared as http://`LOCALHOST`:<port>: the transport rule takes
// it as local (wire.LocalHost ignores the case), but Go exempts from the proxy only the exact name localhost and the
// loopback IPs, so a client on the environment's proxy (http.ProxyFromEnvironment) sends this read, token included,
// to the proxy. The case holds C5 whatever the list of local names says. The proxy settings are read once per
// process: the read runs in a child process that starts with them set.
func TestQueueCheckGivesTheTokenToNoProxyInClear(t *testing.T) {
	if os.Getenv("KIT_TLS_C5_CHILD") == "1" {
		endpoint := os.Getenv("KIT_TLS_C5_RELAY")
		path := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(path, []byte("bench-token"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := relay.ConfigureToken(path, endpoint); err != nil {
			t.Fatal(err)
		}
		c := &Ctx{Env: Env{"DENDRA_RELAY": endpoint}}
		if r := c5Queue(context.Background(), c); r.State != OK {
			t.Fatalf("C5 through the bench relay: %+v", r)
		}
		return
	}
	var proxied, served atomic.Int32
	var token atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1) // a `CONNECT` counts too
		_, _ = w.Write([]byte(`{"req":[],"res":[]}`))
	}))
	defer proxy.Close()
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		token.Store(r.Header.Get("X-Dendra-Token"))
		_, _ = w.Write([]byte(`{"req":[],"res":[]}`))
	}))
	defer relay.Close()
	u, err := url.Parse(relay.URL)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestQueueCheckGivesTheTokenToNoProxyInClear$", "-test.count=1")
	cmd.Env = append(os.Environ(), "KIT_TLS_C5_CHILD=1", "KIT_TLS_C5_RELAY=http://LOCALHOST:"+u.Port(),
		"HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL, "HTTPS_PROXY="+proxy.URL, "https_proxy="+proxy.URL,
		"NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	if n := proxied.Load(); n != 0 {
		t.Fatalf("the proxy of the environment received %d request(s) of C5, the relay token with them", n)
	}
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if served.Load() == 0 || token.Load() != "bench-token" {
		t.Fatalf("the relay was read %d time(s), token %v: the case did not reach it", served.Load(), token.Load())
	}
}

// dendra-node is not a service of the mainnet kit (second review K1): C5 refuses it unencrypted, like any other name.
func TestQueueCheckRefusesDendraNodeInClear(t *testing.T) {
	c := &Ctx{Env: Env{"DENDRA_RELAY": "http://dendra-node:8080", "DENDRA_RELAY_TOKEN": "t"}}
	if r := c5Queue(context.Background(), c); r.State != KO || !strings.Contains(r.Measured, "refused") {
		t.Fatalf("C5 on a clear relay named dendra-node: %+v", r)
	}
}
