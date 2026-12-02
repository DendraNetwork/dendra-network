package identity

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

var (
	vrfSecretPattern = regexp.MustCompile(`^[0-9a-fA-F]{128}$`)
	vrfPublicPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// FileIsSealed says whether a key file starts with the envelope header (modea/crypto.py::file_is_sealed).
func FileIsSealed(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, len(EnvelopeMagic))
	n, _ := f.Read(head)
	return bytes.Equal(head[:n], []byte(EnvelopeMagic)), nil
}

// EncryptionKey is the X25519 key the miner decrypts with: the secret, its public key in hex, and whether
// the file is sealed.
type EncryptionKey struct {
	SK     []byte
	Pub    string
	Sealed bool
}

// OpenEncryptionKey opens or creates <keydir>/<mid>.sk (miner.py::main, "encryption identity"). A
// file that exists and does not open is a refusal, never replaced: a new key would be a second encryption
// identity, and every request sealed to the anchored one would stay closed. A file found unencrypted while
// a passphrase is there to seal it is sealed in place.
func OpenEncryptionKey(keydir, mid string, k *Keyring) (*EncryptionKey, error) {
	path := filepath.Join(keydir, mid+".sk")
	var sk []byte
	if _, err := os.Lstat(path); err == nil {
		sk, err = LoadSecret(path, k.OpenWith(), AADEncryption, k.SealWith())
		if err != nil {
			return nil, Unreadable(fmt.Sprintf("%s: %v", path, err))
		}
	} else if os.IsNotExist(err) {
		key, gerr := ecdh.X25519().GenerateKey(rand.Reader)
		if gerr != nil {
			return nil, gerr
		}
		sk = key.Bytes()
		if err := storeNew(path, sk, k.SealWith(), AADEncryption); err != nil {
			clear(sk)
			return nil, Unreadable(fmt.Sprintf("%s: not created (%v)", path, err))
		}
	} else {
		return nil, Unreadable(fmt.Sprintf("%s: %v", path, err))
	}
	priv, err := ecdh.X25519().NewPrivateKey(sk)
	if err != nil {
		clear(sk)
		return nil, Unreadable(fmt.Sprintf("%s: not an X25519 key", path))
	}
	sealed, err := FileIsSealed(path)
	if err != nil {
		clear(sk)
		return nil, Unreadable(fmt.Sprintf("%s: %v", path, err))
	}
	return &EncryptionKey{SK: sk, Pub: hex.EncodeToString(priv.PublicKey().Bytes()), Sealed: sealed}, nil
}

// VRFKey is the miner's Ed25519 VRF key: the 64-byte secret, both in hex as dendra-vrf prints them.
type VRFKey struct {
	SK      []byte
	SKHex   string
	Pub     string
	Created bool
}

// ErrVRFUnavailable is a VRF key that is neither opened nor created (miner.py::vrf_identity raises
// RuntimeError "VRF identity unavailable").
var ErrVRFUnavailable = errors.New("VRF identity unavailable; registration stopped")

// OpenVRFKey opens or creates <keydir>/<mid>.vrf (miner.py::vrf_identity). The Python asks dendra-vrf
// for the key; here x/jobs/vrf, the package dendra-vrf runs, generates it in process, and the public key is
// the second half of the secret, as `dendra-vrf pubkey` prints it. A sealed file that does not open is a
// keyring refusal; a file that opens to anything else than 128 hexadecimal digits is ErrVRFUnavailable.
// Neither is ever replaced.
func OpenVRFKey(keydir, mid string, k *Keyring) (*VRFKey, error) {
	path := filepath.Join(keydir, mid+".vrf")
	if _, err := os.Lstat(path); err == nil {
		raw, err := LoadSecret(path, k.OpenWith(), AADVRF, k.SealWith())
		if err != nil {
			return nil, Unreadable(fmt.Sprintf("%s: %v", path, err))
		}
		s := strings.TrimSpace(string(raw))
		clear(raw)
		if !vrfSecretPattern.MatchString(s) {
			return nil, fmt.Errorf("%w (%s holds no VRF secret)", ErrVRFUnavailable, path)
		}
		sk, _ := hex.DecodeString(s)
		return &VRFKey{SK: sk, SKHex: s, Pub: strings.ToLower(s[64:])}, nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("%w (%v)", ErrVRFUnavailable, err)
	}
	pk, sk, err := vrf.GenerateKey(nil)
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", ErrVRFUnavailable, err)
	}
	skHex, pkHex := hex.EncodeToString(sk), hex.EncodeToString(pk)
	if !vrfSecretPattern.MatchString(skHex) || !vrfPublicPattern.MatchString(pkHex) {
		return nil, fmt.Errorf("%w (invalid VRF key material)", ErrVRFUnavailable)
	}
	if err := storeNew(path, []byte(skHex), k.SealWith(), AADVRF); err != nil {
		return nil, fmt.Errorf("%w (%s not created: %v)", ErrVRFUnavailable, path, err)
	}
	return &VRFKey{SK: []byte(sk), SKHex: skHex, Pub: pkHex, Created: true}, nil
}
