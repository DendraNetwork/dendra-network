package relay

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// GetKind reads one stored object of a kind, or nil (relay_client.py::get).
func (c *Client) GetKind(kind, key string) wire.Object {
	b, status, err := Call("GET", c.URL+"/"+kind+"/"+url.PathEscape(key), nil, Headers(c.URL), 15*time.Second, MaxItem)
	if err != nil || status >= 400 {
		return nil
	}
	d, _ := wire.Parse(b)
	return d
}

// The three answers of a deposit (relay_client.py::put_status): a 409 is not a failure on the write-once
// kinds, it is the normal answer to a retry, since every seal draws a fresh ephemeral key.
const (
	Stored  = "ok"
	Exists  = "exists"
	Refused = "refused"
)

// PutStatus deposits one signed object of a kind. As Put, it never sends an unsigned deposit.
func (c *Client) PutStatus(kind, key string, body wire.Object, kit *uint64, s *Signer) string {
	declared := wire.Object{}
	for k, v := range body {
		declared[k] = v
	}
	if _, ok := declared["kit_version"]; !ok && kit != nil {
		declared["kit_version"] = *kit
	}
	b, err := json.Marshal(declared)
	if err != nil {
		return Refused
	}
	h := Headers(c.URL)
	signed, err := s.Sign(kind, key, b)
	if err != nil {
		fmt.Fprintln(os.Stderr, "relay deposit not sent, signing failed:", err)
		return Refused
	}
	for k, v := range signed {
		h[k] = v
	}
	_, status, err := Call("POST", c.URL+"/"+kind+"/"+url.PathEscape(key), b, h, 30*time.Second, MaxItem)
	switch {
	case err == nil && status >= 200 && status < 300:
		return Stored
	case err == nil && status == 409:
		return Exists
	}
	return Refused
}
