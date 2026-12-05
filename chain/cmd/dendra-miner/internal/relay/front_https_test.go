package relay

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The mainnet relay is served in https by the host's front, on the route /relay/* of the API name, the prefix
// stripped (dendra/ops/hote/mainnet-host/dendra_host.sh::render_caddyfile). This is the miner's side of that route:
// the real client, its real transport, a relay address with a path, in https only.
//
// It needs a running front and relay, so dendra/onchain-staging/dendra_host_test.sh::u25 drives it: the real relay
// behind a real Caddy with its own certificate authority (SSL_CERT_FILE names it), DENDRA_FRONT_E2E_URL the relay
// address as the network file would write it (https://<front>/relay). Alone, the test has nothing to reach and skips;
// u25 fails when it was skipped.
func TestRelayThroughHTTPSFront(t *testing.T) {
	base := os.Getenv("DENDRA_FRONT_E2E_URL")
	if base == "" {
		t.Skip("driven by dendra_host_test.sh u25: no front to reach")
	}
	if !strings.HasPrefix(base, "https://") || !strings.HasSuffix(base, "/relay") {
		t.Fatalf("DENDRA_FRONT_E2E_URL=%q is not an https address ending in /relay", base)
	}
	c := &Client{URL: base, ID: "m1"}

	// A deposit and its read, through the front: the body, its length and the route all reach the relay.
	if _, status, err := Call("POST", c.URL+"/req/job__m1", []byte(`{"ct":"sealed"}`), Headers(c.URL), 15*time.Second, MaxItem); err != nil || status < 200 || status > 299 {
		t.Fatalf("deposit through the front: status %d, %v", status, err)
	}
	if d := c.Get("job__m1"); d == nil || wire.Text(d["ct"]) != "sealed" {
		t.Fatalf("the deposit is not read back through the front: %v", d)
	}
	l := c.Listing()
	reqs, _ := l["req"].([]any)
	if len(reqs) != 1 || reqs[0] != "job__m1" {
		t.Fatalf("listing through the front: %v", l)
	}

	// A deposit of the relay's own bound (1 MiB, config.go::maxBody) less its envelope: above a decimal megabyte, so a
	// front that counted in MB would refuse what the relay stores.
	big := `{"ct":"` + strings.Repeat("a", 1_040_000) + `"}`
	if _, status, err := Call("POST", c.URL+"/req/job__m2", []byte(big), Headers(c.URL), 30*time.Second, MaxItem); err != nil || status < 200 || status > 299 {
		t.Fatalf("a deposit of %d bytes through the front: status %d, %v", len(big), status, err)
	}
	if d := c.Get("job__m2"); d == nil || len(wire.Text(d["ct"])) != 1_040_000 {
		t.Fatal("the large deposit is not read back whole through the front")
	}

	// The transport rule is not loosened by the route: the same name over plain HTTP is refused before any dial.
	clear := &Client{URL: "http://api.dendranetwork.com/relay", ID: "m1"}
	if _, _, err := Call("GET", clear.URL+"/list", nil, Headers(clear.URL), 5*time.Second, MaxItem); !errors.Is(err, wire.ErrClearRemote) {
		t.Fatalf("the relay over plain HTTP on a remote name: %v, want ErrClearRemote", err)
	}
}
