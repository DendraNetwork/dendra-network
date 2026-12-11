package main

import (
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym/logaudit"
)

// Pseudonymous usage: the relay journals no client address and no request content. Two halves, as
// for the gateway: the real handlers are driven with a canary address and a canary prompt and every
// byte the process writes to its standard streams is read back; and the sources are audited for a
// logging call that is handed a peer or a content name.

const (
	canaryPeer   = "203.0.113.77"            // the client address the proxy reports
	canaryPrompt = "CANARY-PROMPT-7f3a9c1e5" // words that only a prompt would carry
)

// captureStd runs fn with os.Stdout and os.Stderr redirected, and returns what was written.
func captureStd(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() { os.Stdout, os.Stderr = oldOut, oldErr; w.Close() }()
		fn()
	}()
	return <-done
}

func TestRelayJournalCarriesNoClientAddressNorContent(t *testing.T) {
	logged := captureStd(t, func() {
		_, srv := hardeningServer(t, func(c *config) {
			c.token, c.tokenPrev = "current-secret", "previous-secret"
			c.trustedProxy = net.ParseIP("127.0.0.1")
			c.rateMax, c.rateWindow = 2, 100
		})
		hdr := map[string]string{"X-Forwarded-For": canaryPeer}
		// The previous token path logs (the first use of it); a client that sends a prompt-like
		// body, a refused one, a rate-limited burst: every route that can speak.
		prev := map[string]string{"X-Forwarded-For": canaryPeer, "X-Dendra-Token": "previous-secret"}
		postBody(t, srv.URL, "pub/m1", []byte(`{"pub":"ab"}`), prev)
		postBody(t, srv.URL, "req/j1__m1", []byte(`{"ct":"`+canaryPrompt+`"}`), hdr) // 401
		for i := 0; i < 5; i++ {
			getBody(t, srv.URL, "list", hdr) // the rate limit trips
		}
	})
	if !strings.Contains(logged, "previous token still in use") {
		t.Fatalf("the bench is blind: the previous-token line never appeared:\n%s", logged)
	}
	for _, leak := range []string{canaryPeer, "127.0.0.1", canaryPrompt} {
		if strings.Contains(logged, leak) {
			t.Errorf("the relay journal carries %q:\n%s", leak, logged)
		}
	}
}

func TestRelaySourcesLogNoPeerNorContentName(t *testing.T) {
	found, err := logaudit.Audit(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("%s", f)
	}
}

// A server left on the standard error log writes the peer of every failed handshake and of every
// panic. Every http.Server of this command must name its own log.
func TestRelayServersScrubTheirErrorLog(t *testing.T) {
	found, err := logaudit.BareServers(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("%s", f)
	}
}
