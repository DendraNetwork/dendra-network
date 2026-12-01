package capacity

import (
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

// TestPostRefusesAClearRemoteRegistry: the capacity report carries the miner's signature; Post holds the registry's
// address to the transport rule (wire.CheckTransport, G76), so that a clear address off this machine is refused by
// the rule and never dialled. Port 0 makes a dial fail at once: a client without the rule answers a dial error.
func TestPostRefusesAClearRemoteRegistry(t *testing.T) {
	post := Post(nil)
	for _, u := range []string{"http://" + testaddr.Host("10.0.0.0/24", 1) + ":0/capacity", "http://registry.example.invalid:0/capacity"} {
		status, msg, body := post(u, []byte(`{}`), map[string]string{"X-Test": "1"})
		if status != 0 || body != "" || !strings.Contains(msg, "read unencrypted") {
			t.Fatalf("%s: status %d, message %q, body %q; want the transport rule's refusal", u, status, msg, body)
		}
	}
}
