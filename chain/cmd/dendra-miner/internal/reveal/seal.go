package reveal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"

	"golang.org/x/crypto/hkdf"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Info is the HKDF domain of a reveal, apart from the client-to-miner channel (reveal_helpers.py::REVEAL_INFO).
const Info = "dendra/reveal/v1"

// SessionKey is modea/crypto.py::derive_session_key: X25519, then HKDF-SHA256 without salt, with info.
func SessionKey(sk, pk []byte, info string) ([]byte, error) {
	s, err := ecdh.X25519().NewPrivateKey(sk)
	if err != nil {
		return nil, err
	}
	p, err := ecdh.X25519().NewPublicKey(pk)
	if err != nil {
		return nil, err
	}
	shared, err := s.ECDH(p)
	if err != nil {
		return nil, err
	}
	defer clear(shared)
	out := make([]byte, 32)
	_, err = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte(info)), out)
	return out, err
}

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

var pubHex = regexp.MustCompile(`^[0-9A-Fa-f]{64}$`)

// UsablePub says whether a reveal can be sealed to pub: 64 hex digits and a point X25519 accepts, a
// low-order point included (reveal_helpers.py::usable_pub).
func UsablePub(pub string) bool {
	if !pubHex.MatchString(pub) {
		return false
	}
	raw, _ := hex.DecodeString(pub)
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return false
	}
	k, err := SessionKey(eph.Bytes(), raw, Info)
	clear(k)
	return err == nil
}

// pythonJSON is json.dumps(obj) with Python's defaults: ", " and ": " separators, every non-ASCII
// character escaped, keys in insertion order. The juror parses it, so only its meaning has to agree; the
// form is kept so the plaintext is the reference's byte for byte.
func pythonJSON(pairs [][2]string) []byte {
	var b strings.Builder
	b.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyString(p[0]))
		b.WriteString(": ")
		b.WriteString(pyString(p[1]))
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || (r >= 0x7f && r < 0x10000): // ensure_ascii escapes all but space to tilde
			b.WriteString(`\u` + hex4(r))
		case r >= 0x10000:
			r -= 0x10000
			b.WriteString(`\u` + hex4(0xd800+(r>>10)) + `\u` + hex4(0xdc00+(r&0x3ff)))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func hex4(r rune) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[(r>>12)&15], digits[(r>>8)&15], digits[(r>>4)&15], digits[r&15]})
}

// SealTo seals plaintext to an X25519 key with an ephemeral key (reveal_helpers.py::_seal_to).
func SealTo(pub string, plaintext []byte) (wire.Object, error) {
	raw, err := hex.DecodeString(pub)
	if err != nil {
		return nil, err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	k, err := SessionKey(eph.Bytes(), raw, Info)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	a, err := gcm(k)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := a.Seal(nil, nonce, plaintext, nil)
	return wire.Object{"client_eph_pk": hex.EncodeToString(eph.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce),
		"ct": hex.EncodeToString(ct)}, nil
}

// errNoEnvelope is a relay blob without a ciphertext or without the client's key.
var errNoEnvelope = errors.New("no envelope")

// A request supplies the nonce against which its result must authenticate.
type requestEnvelope wire.Object

func (req requestEnvelope) Open(result wire.Object, sk []byte, ephHex, job string) (string, error) {
	nonce, err := hex.DecodeString(wire.Text(req["nonce"]))
	if err != nil || len(nonce) != 12 {
		return "", errors.New("invalid request nonce")
	}
	return openEnvelope(result, sk, ephHex, job, nonce)
}

// openEnvelope opens the request in the job domain, or its result under the request's
// authenticated key and nonce. A result cannot supply its own client key.
func openEnvelope(blob wire.Object, sk []byte, ephHex, job string, promptNonce []byte) (string, error) {
	if _, has := blob["ct"]; !has {
		return "", errNoEnvelope
	}
	if ephHex == "" {
		return "", errNoEnvelope
	}
	eph, err := hex.DecodeString(ephHex)
	if err != nil {
		return "", err
	}
	k, err := SessionKey(sk, eph, job)
	if err != nil {
		return "", err
	}
	defer clear(k)
	nonce, err := hex.DecodeString(wire.Text(blob["nonce"]))
	if err != nil {
		return "", err
	}
	ct, err := hex.DecodeString(wire.Text(blob["ct"]))
	if err != nil {
		return "", err
	}
	a, err := gcm(k)
	if err != nil {
		return "", err
	}
	var pt []byte
	if promptNonce == nil {
		if len(nonce) != a.NonceSize() {
			return "", errors.New("invalid request nonce")
		}
		pt, err = a.Open(nil, nonce, ct, []byte(job))
	} else {
		pt, _, err = seal.OpenAnswerBytes(a, job, promptNonce, seal.Sealed{Nonce: nonce, CT: ct})
	}
	if err != nil {
		return "", err
	}
	defer clear(pt)
	return strings.ToValidUTF8(string(pt), "\uFFFD"), nil
}

// PromptSalt is modea/crypto.py::prompt_salt, the salt of the prompt commitment the daemon anchored.
func PromptSalt(sk []byte, job string) string {
	in := append(append(append([]byte{}, sk...), []byte("dendra-prompt-commit-v1")...), []byte(job)...)
	defer clear(in)
	return wire.Digest(in)
}
