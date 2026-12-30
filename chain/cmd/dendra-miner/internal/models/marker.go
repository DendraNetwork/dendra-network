package models

import (
	"errors"
	"fmt"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// MarkerJudge uses the active judge even on a miner that does not run it. A marker requires no inference.
func MarkerJudge(c Chain) (id, weights, config string, err error) {
	reg, err := ReadRegistry(c)
	if err != nil {
		return "", "", "", err
	}
	if reg.Judge == "" {
		return "", "", "", errors.New("no judge model is in force on the chain: the marker names no model")
	}
	f := reg.Models[reg.Judge].Fiche
	if f.Unreadable != "" {
		return "", "", "", fmt.Errorf("the registry record of the judge %s is unreadable by this kit (%s): update the kit with "+hostcmd.Update(""),
			reg.Judge, f.Unreadable)
	}
	for _, a := range f.Payload() {
		if a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			weights = a.Sha256
			break
		}
		if weights == "" {
			weights = a.Sha256
		}
	}
	if f.HasCompute() && f.Compute.ValidateBasic(f.Engines) == nil {
		config = f.Compute.Digest()
	}
	return reg.Judge, weights, config, nil
}
