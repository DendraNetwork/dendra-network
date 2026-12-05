package relay

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// G76: every relay call is held to the transport rule before it is dialled, so that the relay token
// (X-Dendra-Token) never leaves unencrypted for a remote host, whatever address the environment carries.
func TestRelayCallRefusesClearRemote(t *testing.T) {
	headers := map[string]string{"X-Dendra-Token": "fixture-token"}
	for _, u := range []string{"http://relay.example.invalid/list", "http://203.0.113.9:1/req/k", "http://" + testaddr.Host("192.168.1.0/24", 2) + ":8080/res/k"} {
		t0 := time.Now()
		if _, _, err := Call("GET", u, nil, headers, 15*time.Second, MaxItem); !errors.Is(err, wire.ErrClearRemote) {
			t.Fatalf("%s: %v, want ErrClearRemote", u, err)
		}
		if time.Since(t0) > 2*time.Second {
			t.Fatalf("%s: the refusal waited for a dial", u)
		}
	}
	c := &Client{URL: "http://relay.example.invalid", ID: "m"}
	if c.Get("job__m") != nil || c.Listing() != nil || c.GetKind("reveal", "k") != nil {
		t.Fatal("a clear remote relay answered")
	}
}

// A relay item is read up to MaxItem, twice the relay's own bound on a deposit; past it the read is refused,
// never parsed from a truncated body. An item at the relay's bound is read whole (a healthy network).
func TestRelayItemReadIsBounded(t *testing.T) {
	var size atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(size.Load())
		_, _ = w.Write([]byte(`{"ct":"` + strings.Repeat("a", n-9) + `"}`)) // n bytes in all
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, ID: "m"}
	size.Store(relayDepositBound)
	if d := c.Get("job__m"); d == nil || len(wire.Text(d["ct"])) != relayDepositBound-9 {
		t.Fatal("an item of the relay's own bound was not read")
	}
	// The bound is twice the relay's own (chain/cmd/dendra-relay/config.go::maxBody), read from its source so
	// that a bound raised here, or there, is seen; an item past it is refused.
	src, err := os.ReadFile("../../../dendra-relay/config.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*maxBody\s*=\s*1 << 20\s*$`).Match(src) || relayDepositBound != 1<<20 {
		t.Fatalf("the relay's deposit bound is no longer 1 << 20 (relayDepositBound %d): set relayDepositBound to it", relayDepositBound)
	}
	size.Store(2*relayDepositBound + 1)
	if d := c.Get("job__m"); d != nil {
		t.Fatal("an item past twice the relay's bound was read")
	}
	if _, _, err := Call("GET", srv.URL+"/req/k", nil, nil, 15*time.Second, MaxItem); !errors.Is(err, wire.ErrBodyBound) {
		t.Fatalf("an item past MaxItem: %v, want ErrBodyBound", err)
	}
}
