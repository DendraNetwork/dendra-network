package main

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

// The relay client and its signer live in internal/relay since step 0 of G73.

func (m *miner) relayClient() *relay.Client { return &relay.Client{URL: m.relay, ID: m.id} }

func (m *miner) relaySigner() *relay.Signer {
	if m.signer == nil {
		m.signer = &relay.Signer{Chain: &m.chain.Chain, Address: m.address, Dir: m.dir}
	}
	return m.signer
}

func (m *miner) listing() object                 { return m.relayClient().Listing() }
func onlyListing(d object, suffix string) object { return relay.OnlyListing(d, suffix) }
func (m *miner) get(key string) object           { return m.relayClient().Get(key) }
func (m *miner) put(key string, body object) bool {
	return m.relayClient().Put(key, body, m.kit, m.relaySigner())
}
func canonicalDigest(kind, key, id string, body []byte) (string, error) {
	return relay.CanonicalDigest(kind, key, id, body)
}
func resolveKeyring(dir string) (string, string, error) { return identity.ResolveKeyring(dir) }
