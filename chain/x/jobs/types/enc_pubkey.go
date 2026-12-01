package types

import (
	"encoding/hex"
	"fmt"
)

// ValidEncPubkey is the one rule for the encryption key a miner anchors on chain: present, hex-encoded,
// 32 bytes (an X25519 public key). The client encrypts a prompt to the key it reads on chain rather than
// to the one the relay announces, so a miner without a key leaves it nothing to check the relay's word
// against, for every job that miner serves. Every path that writes a key into the registry applies it:
// keeper/msg_server_miner.go::CreateMiner and RotateMinerKeys (where an empty key means unchanged), and the
// genesis import through ValidateMinerEncPubkey. The fee exemption of a registration reads it too
// (keeper/free_work.go::freeWorkMiner), so that a registration it exempts carries a key the handler accepts.
func ValidEncPubkey(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

// ValidateMinerEncPubkey holds a registry entry written at genesis to the key CreateMiner requires
// (ValidEncPubkey). GenesisState.Validate runs it, and keeper/genesis.go::InitGenesis runs it again, since
// InitChain calls InitGenesis and never Validate.
func ValidateMinerEncPubkey(m Miner) error {
	if !ValidEncPubkey(m.EncPubkey) {
		return fmt.Errorf("miner %q: invalid enc_pubkey of %d characters (required: 32 X25519 bytes, hex-encoded)", m.MinerId, len(m.EncPubkey))
	}
	return nil
}
