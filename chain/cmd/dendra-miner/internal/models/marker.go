package models

import (
	"errors"
	"fmt"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// MarkerJudge is the model an epoch marker names: the judge in force at the reading (an epoch marker must name a
// judge model active at its height, x/jobs/keeper/job_models.go::commitModelAllowed), the sha256 of its first
// weights artifact (its first adapter when it has no weights) and the digest of its compute configuration, as the
// registry holds them. A marker is no inference: it anchors the root of a list of reveals, so every miner names
// the same judge with the same values, whether it runs the judge or not. A judge whose record does not read, or
// none in force, is an error, and the marker names no model.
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
