package selftest

import (
	"context"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

// TestQueueCheckRefusesAClearRemoteRelay: C5 reads the relay's queue with the relay token; a relay declared without TLS
// off this machine is refused by the transport rule (wire.CheckTransport, G76) before anything is sent, and the check
// says so instead of reporting a relay that does not answer. Port 0 makes a dial fail at once.
func TestQueueCheckRefusesAClearRemoteRelay(t *testing.T) {
	c := &Ctx{Env: Env{"DENDRA_RELAY": "http://" + testaddr.Host("10.0.0.0/24", 1) + ":0", "DENDRA_RELAY_TOKEN": "t"}}
	r := c5Queue(context.Background(), c)
	if r.State != KO || !strings.Contains(r.Measured, "refused") || !strings.Contains(r.Measured, "read unencrypted") {
		t.Fatalf("C5 on a clear remote relay: %+v", r)
	}
}
