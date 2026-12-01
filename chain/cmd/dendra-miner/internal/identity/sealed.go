package identity

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"

	"golang.org/x/crypto/scrypt"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// EnvelopeMagic starts a sealed key file.
const EnvelopeMagic = "DENDRA-SKENC1\n"

// GCM is AES-GCM under key.
func GCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// LoadSecret opens a sealed key file, or reads a plain one and seals it in place when a sealing passphrase
// is given (the first argument of sealing, or pass).
func LoadSecret(path, pass, aad string, sealing ...string) ([]byte, error) {
	sealWith := pass
	if len(sealing) > 0 {
		sealWith = sealing[0]
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(b, []byte(EnvelopeMagic)) {
		if sealWith != "" {
			sealed, err := SealSecret(b, sealWith, aad)
			if err != nil {
				clear(b)
				return nil, err
			}
			if err := wire.PrivateWrite(path, sealed); err != nil {
				clear(b)
				return nil, err
			}
		}
		return b, nil
	}
	if pass == "" {
		return nil, errors.New("encrypted key needs its passphrase")
	}
	b = b[len(EnvelopeMagic):]
	if len(b) < 16+12+16 {
		return nil, errors.New("truncated key envelope")
	}
	k, err := scrypt.Key([]byte(pass), b[:16], 1<<15, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	a, err := GCM(k)
	if err != nil {
		return nil, err
	}
	out, err := a.Open(nil, b[16:28], b[28:], []byte(aad))
	if err != nil {
		return nil, errors.New("key envelope did not open")
	}
	return out, nil
}

// SealSecret seals raw under pass, bound to aad.
func SealSecret(raw []byte, pass, aad string) ([]byte, error) {
	salt, nonce := make([]byte, 16), make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	k, err := scrypt.Key([]byte(pass), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	a, err := GCM(k)
	if err != nil {
		return nil, err
	}
	b := append([]byte(EnvelopeMagic), salt...)
	b = append(b, nonce...)
	return a.Seal(b, nonce, raw, []byte(aad)), nil
}
