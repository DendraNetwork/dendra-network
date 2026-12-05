package presence

import (
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

const KeyDiffers = "the encryption key differs from the anchored one"

// Gate checks the keys held by this process against one current registration.
type Gate struct {
	Local, Operator, VRF string
	Read                 func() identity.Registration
}

func (g *Gate) Allowed() (bool, string) {
	r := g.Read()
	switch r.State {
	case identity.RegistryAbsent:
		return false, "the miner is absent from the registry"
	case identity.RegistryPresent:
	default:
		return false, "the miner registration could not be read"
	}
	if g.Operator == "" || r.Operator != g.Operator {
		return false, "the signing address differs from the registered operator"
	}
	if g.Local == "" || !strings.EqualFold(strings.TrimSpace(r.EncPubkey), g.Local) {
		return false, KeyDiffers
	}
	if g.VRF == "" || !strings.EqualFold(strings.TrimSpace(r.VRFPubkey), g.VRF) {
		return false, "the VRF key differs from the anchored one"
	}
	return true, ""
}
