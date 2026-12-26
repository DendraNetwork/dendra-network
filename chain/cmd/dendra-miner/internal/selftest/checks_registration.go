package selftest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

func c3Registration(_ context.Context, c *Ctx) Result {
	const id = "C3"
	check := func(state, measured, reason string) Result {
		return result(id, Names[id], state, measured, reason, "")
	}
	if c.MID == "" || filepath.Base(c.MID) != c.MID || c.MID == "." || c.MID == ".." {
		return check(Unmeasured, "no readable miner identity", "")
	}
	k, err := identity.OpenKeyring(identity.KeyringDirFor(c.Opts.Keydir))
	if err != nil {
		return check(KO, "the signing keyring does not open", err.Error())
	}
	state, addr := k.ReadKey(c.MID)
	if state != identity.KeyPresent && !strings.HasPrefix(addr, "dendrad could not be run:") {
		return check(KO, "the signing key of "+c.MID+" does not open", addr)
	}
	reg := c.minerRecord()
	switch reg.state {
	case "notfound":
		return check(KO, c.MID+" is not registered on chain", reg.why)
	case "ok":
	default:
		return check(Unmeasured, "the registration of "+c.MID+" was not read", reg.why)
	}
	if state != identity.KeyPresent {
		return check(Unmeasured, "the signing key of "+c.MID+" was not read", addr)
	}
	if reg.rec.Operator != addr {
		return check(KO, "the signing address differs from the registered operator", "A different keys volume may be mounted. Check "+hostcmd.Docker("volume ls")+", restore the original volume and rerun "+hostcmd.Miner("selftest --only C3")+".")
	}
	anchored, err := hex.DecodeString(strings.TrimSpace(reg.rec.VRFPubkey))
	if err != nil || len(anchored) != ed25519.PublicKeySize {
		return check(KO, "the chain has no valid VRF key for "+c.MID, "availability proofs need an anchored public key")
	}
	path := filepath.Join(c.Opts.Keydir, c.MID+".vrf")
	raw, err := identity.LoadSecret(path, k.OpenWith(), identity.AADVRF, "")
	if err != nil {
		return check(KO, "the VRF secret of "+c.MID+" does not open", err.Error())
	}
	defer clear(raw)
	sk := make([]byte, ed25519.PrivateKeySize)
	defer clear(sk)
	secret := bytes.TrimSpace(raw)
	if len(secret) != hex.EncodedLen(len(sk)) {
		return check(KO, "the VRF secret of "+c.MID+" is invalid", "")
	}
	if _, err := hex.Decode(sk, secret); err != nil {
		return check(KO, "the VRF secret of "+c.MID+" is invalid", "")
	}
	if !bytes.Equal(anchored, sk[ed25519.SeedSize:]) {
		return check(KO, "VRF key mismatch for "+c.MID, "the local secret does not match the anchored key")
	}
	derived := ed25519.NewKeyFromSeed(sk[:ed25519.SeedSize])
	defer clear(derived)
	if !bytes.Equal(derived, sk) {
		return check(KO, "the VRF secret of "+c.MID+" is inconsistent", "the secret does not derive the stored public key")
	}
	return check(OK, c.MID+" is registered by "+addr+" with the VRF key held here", "")
}
