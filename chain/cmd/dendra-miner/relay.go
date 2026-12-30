package main

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

func (m *miner) relayClient() *relay.Client {
	m.relayOnce.Do(func() { m.relayReader = &relay.Client{URL: m.relay, ID: m.id} })
	return m.relayReader
}

func (m *miner) relaySigner() *relay.Signer {
	if m.signer == nil {
		m.signer = &relay.Signer{Chain: &m.chain.Chain, Address: m.address, Dir: m.dir}
	}
	return m.signer
}

func resolveKeyring(dir string) (string, string, error) { return identity.ResolveKeyring(dir) }
