package relay

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// PostPiece sends one sealed piece of an answer that is being written. It gives back the status, and the word of a refusal.
// The token is the proof the relay asks for: a piece carries no signature.
func (c *Client) PostPiece(key, token string, frame []byte) (status int, word string, err error) {
	headers := Headers(c.URL)
	headers[live.TokenHeader] = token
	headers["Content-Type"] = "application/octet-stream"
	target := c.URL + "/" + live.Route + "/" + url.PathEscape(key)
	b, status, _, err := call(context.Background(), http.MethodPost, target, frame, headers, 5*time.Second, 4<<10, "")
	if err != nil {
		return status, "", transportError("live piece transport failed", target, status, err)
	}
	d, _ := wire.Parse(b)
	return status, wire.Text(d["error"]), nil
}
