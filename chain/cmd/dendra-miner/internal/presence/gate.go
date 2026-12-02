package presence

import "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"

// KeyDiffers is the reason a proof is not attempted while this node's encryption key is not the anchored one
// (miner.py::main::_presence_turn).
const KeyDiffers = "the encryption key differs from the anchored one"

// Gate is the Allowed of the presence task: the two guards miner.py::main::_presence_turn reads before
// a proof, over one registry reading (identity.Registry) per turn of the challenge clock.
//
//   - registration_allows_proof: only a registered miner, or one whose registry was not read, may prove. A miner
//     the chain answers absent is known not registered, whatever its registration attempt gave (deferred,
//     refused, params_unread): no proof, and nothing said, since the registration says it.
//   - _enc_state == ENC_MISMATCH: a record whose enc_pubkey is not this node's key stops the proof, and the
//     reason is noted. An empty enc_pubkey is no key anchored, never a mismatch (identity.CheckEncKey).
//
// A reading that answers nothing keeps the last one, as the reference keeps reg_state and _enc_state between
// its readings: an unread registry is neither absent nor a match.
type Gate struct {
	ID string
	// Local is this node's X25519 public key, hex (miner.py::main's mypub).
	Local string
	Read  func() identity.Registration

	absent bool
	enc    string
}

// Allowed is Prover.Allowed.
func (g *Gate) Allowed() (bool, string) {
	r := g.Read()
	switch r.State {
	case identity.RegistryPresent:
		g.absent = false
	case identity.RegistryAbsent:
		g.absent = true
	}
	g.enc, _ = identity.CheckEncKey(r, g.ID, g.Local, g.enc, "", nil)
	if g.absent {
		return false, ""
	}
	if g.enc == identity.EncMismatch {
		return false, KeyDiffers
	}
	return true, ""
}
