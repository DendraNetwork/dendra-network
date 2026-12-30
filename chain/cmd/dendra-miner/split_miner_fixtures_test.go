package main

import (
	"encoding/json"
	"os"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
)

const envelopeMagic = identity.EnvelopeMagic

func sealSecret(raw []byte, pass, aad string) ([]byte, error) {
	return identity.SealSecret(raw, pass, aad)
}

func featureEmbed(s string) string { return enginepkg.FeatureEmbed(s) }

func quantize(v []float64) (string, error) { return enginepkg.Quantize(v) }

const kitFloorRefusalMarker = kit.FloorRefusalMarker

func (m *miner) anchor(key string, e object, tries int) bool {
	return m.anchorFailure(key, e, tries) == ""
}

func (m *miner) listing() object {
	list, _ := m.relayClient().ReadListing()
	return list
}

func (s *webSearch) keeps() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.kept)
}

func (s *webSearch) payees() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behind
}

func journalFlags(e object) []string {
	return journalFlagsWith(e, commitAnswerFlags(text(e["answer_hash"])))
}

func readUPnPResult(path string) (upnpResult, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return upnpResult{}, false
	}
	var r upnpResult
	if json.Unmarshal(b, &r) != nil {
		return upnpResult{}, false
	}
	return r, true
}

func sessionKey(sk, pk []byte, info string) ([]byte, error) {
	return reveal.SessionKey(sk, pk, info)
}
