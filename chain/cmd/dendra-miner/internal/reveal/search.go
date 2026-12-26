package reveal

import (
	"encoding/hex"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// SessionField is the field of a reveal that holds the session key of the job, in hexadecimal. Only the reveal of an envelope
// has it: with the key the juror opens the request and sees that it offered to read an envelope. The key is made for one
// job. It opens nothing of any other, and the question and the answer that it opens, the juror is given anyway.
//
// It is the key of the whole job, though, and it seals as well as it opens. A juror who holds it can write an answer that the
// client would take for the miner's, and derive the token and the pieces of a live answer (package live). To use that, he
// would need the relay to hand his bytes to a client that has not read its answer yet: the relay keeps the first answer
// deposited, under the miner's signature. So nothing may take a text for the miner's because this key opens it, once the job
// is disputed.
const SessionField = "session_key"

// envelopeKey is the value of SessionField, or "" for an answer that was sealed as text, whatever its bytes look like.
func envelopeKey(req, res wire.Object, sk []byte, ephHex, job string) string {
	eph, err := hex.DecodeString(ephHex)
	if err != nil {
		return ""
	}
	key, err := SessionKey(sk, eph, job)
	if err != nil {
		return ""
	}
	defer clear(key)
	a, err := gcm(key)
	if err != nil {
		return ""
	}
	asked, _ := hex.DecodeString(wire.Text(req["nonce"]))
	nonce, _ := hex.DecodeString(wire.Text(res["nonce"]))
	ct, _ := hex.DecodeString(wire.Text(res["ct"]))
	answer, form, err := seal.OpenAnswerBytes(a, job, asked, seal.Sealed{Nonce: nonce, CT: ct})
	clear(answer)
	if err != nil || form != seal.FormEnvelope {
		return ""
	}
	return hex.EncodeToString(key)
}
