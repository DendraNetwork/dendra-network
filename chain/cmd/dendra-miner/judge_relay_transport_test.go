package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

// relayGet carries the relay token: a relay declared without TLS off this machine is refused by the transport rule
// before anything is sent, even when the environment names a proxy that would read the request whole (second
// review K3: the judge's relay read put back on wire.HTTPJSON, the engines' client, passed every other test). The
// proxy settings are read once per process: the case runs in a child process that starts with them set.
func TestJudgeRelayGetRefusesAClearRemoteRelay(t *testing.T) {
	if os.Getenv("KIT_TLS_RELAYGET_CHILD") == "1" {
		w := &judgeWorker{relay: "http://relay.example.invalid"}
		path := filepath.Join(t.TempDir(), "relay-token")
		if err := os.WriteFile(path, []byte("bench-token"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := relay.ConfigureToken(path, w.relay); err != nil {
			t.Fatal(err)
		}
		if d := w.relayGet("req", "job__m"); d != nil {
			t.Fatalf("a clear remote relay answered %v", d)
		}
		return
	}
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestJudgeRelayGetRefusesAClearRemoteRelay$", "-test.count=1")
	cmd.Env = append(os.Environ(), "KIT_TLS_RELAYGET_CHILD=1",
		"HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL, "NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	if n := hits.Load(); n != 0 {
		t.Fatalf("the proxy of the environment received %d request(s) carrying the relay token", n)
	}
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
}
