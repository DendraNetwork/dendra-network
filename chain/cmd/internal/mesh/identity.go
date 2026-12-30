package mesh

import (
	"bytes"
	stded25519 "crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
)

// Certificate presents a witness under its own identity, the key that the signed network file already names. No
// authority issues it, it shares no key with the public front, and nothing has to renew it.
func Certificate(key ed25519.PrivKey) (tls.Certificate, error) {
	if len(key) != stded25519.PrivateKeySize {
		return tls.Certificate{}, errors.New("the witness identity is not an Ed25519 key")
	}
	private := stded25519.PrivateKey(key)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private}, nil
}

// identityTLS accepts the declared witness and nothing else. The handshake proves that the server holds the key of the
// certificate it shows, so the comparison below replaces the check of an authority. It makes no exception for a
// certificate that an authority did issue.
func identityTLS(want ed25519.PubKey) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // #nosec G402 -- VerifyConnection compares the key with the one the signed file names
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) > 0 {
				if got, ok := state.PeerCertificates[0].PublicKey.(stded25519.PublicKey); ok && len(want) == stded25519.PublicKeySize && bytes.Equal(got, want) {
					return nil
				}
			}
			return errors.New("the server does not hold the key declared for this witness")
		},
	}
}
