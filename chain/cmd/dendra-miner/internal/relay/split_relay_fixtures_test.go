package relay

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func (c *Client) Get(key string) wire.Object {
	d, _ := c.ReadRequest(key)
	return d
}

func (c *Client) Put(key string, body wire.Object, kit *uint64, s *Signer) bool {
	return c.PutResponse(key, body, kit, s) == nil
}

func (c *Client) Listing() wire.Object {
	d, _ := c.ReadListing()
	return d
}
