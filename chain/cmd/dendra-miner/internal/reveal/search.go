package reveal

import (
	"encoding/hex"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// SessionField discloses the job key to the jury. Once disclosed, successful decryption alone cannot prove authorship.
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
