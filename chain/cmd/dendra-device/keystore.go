package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cosmos/cosmos-sdk/crypto/hd"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	bip39 "github.com/cosmos/go-bip39"
	"golang.org/x/crypto/scrypt"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// The device's key, encrypted at rest. One secp256k1 key in one file, sealed with AES-256-GCM
// under a key derived from the passphrase with scrypt. The header (version, address, scrypt
// parameters, salt) is the associated data: a file whose address or parameters were edited does not
// open, so a tampered header can neither weaken the derivation nor swap the address shown to the
// user. The passphrase is never read from the environment (a process environment is readable by
// other processes of the user): from a file the user names, or typed on a terminal.

const (
	keyFileVersion = 1
	addrPrefix     = "dendra"
	// derivationPath is the account the 24 words open, the one `dendrad keys add --recover` and the
	// site's wallet open (BIP-44, coin type 118).
	derivationPath = "m/44'/118'/0'/0/0"
	minPassphrase  = 12
	// scrypt cost for a new file: about 64 MiB and a tenth of a second on a laptop. The cost is
	// stored in the file, and a file asking for less than the floor, or for more than the ceiling a
	// hostile file could use to exhaust memory, is refused.
	scryptN, scryptR, scryptP = 1 << 15, 8, 1
	scryptNMin, scryptNMax    = 1 << 14, 1 << 20
)

type keyFile struct {
	Version int    `json:"version"`
	Address string `json:"address"`
	KDF     string `json:"kdf"`
	N       int    `json:"n"`
	R       int    `json:"r"`
	P       int    `json:"p"`
	Salt    string `json:"salt"`
	Nonce   string `json:"nonce"`
	Sealed  string `json:"sealed"`
}

// aad is the associated data of the key ciphertext: every header field that matters.
func (f *keyFile) aad() []byte {
	return []byte(fmt.Sprintf("dendra-device-key/v%d|%s|%s|%d|%d|%d|%s", f.Version, f.Address, f.KDF, f.N, f.R, f.P, f.Salt))
}

// addressOf is the account address of a key.
func addressOf(k *secp256k1.PrivKey) (string, error) {
	return bech32.ConvertAndEncode(addrPrefix, k.PubKey().Address())
}

// newPhrase is a new 24-word phrase from 256 bits of entropy.
func newPhrase() (string, error) {
	ent := make([]byte, 32)
	defer clear(ent)
	if _, err := io.ReadFull(rand.Reader, ent); err != nil {
		return "", errors.New("no entropy could be read for a new phrase")
	}
	return bip39.NewMnemonic(ent)
}

// keyFromPhrase derives the device key from a phrase (BIP-39, no passphrase, derivationPath).
func keyFromPhrase(phrase string) (*secp256k1.PrivKey, error) {
	if _, err := bip39.MnemonicToByteArray(phrase); err != nil {
		return nil, errors.New("the words do not form a phrase: its checksum does not hold")
	}
	raw, err := hd.Secp256k1.Derive()(phrase, "", derivationPath)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("the key could not be derived from the phrase")
	}
	defer clear(raw)
	return &secp256k1.PrivKey{Key: append([]byte(nil), raw...)}, nil
}

func clearKey(k *secp256k1.PrivKey) {
	if k != nil {
		clear(k.Key)
		k.Key = nil
	}
}

// writeKeyFile seals the key under the passphrase and writes it to path, which must not exist: a
// key is never overwritten, and the file is created readable by its owner only.
func writeKeyFile(path string, key *secp256k1.PrivKey, passphrase string) (string, error) {
	return writeKeyFileCost(path, key, passphrase, scryptN)
}

// writeKeyFileCost is writeKeyFile at a stated scrypt cost; the benches write files at a cost the
// reader must refuse.
func writeKeyFileCost(path string, key *secp256k1.PrivKey, passphrase string, n int) (string, error) {
	if len(passphrase) < minPassphrase {
		return "", fmt.Errorf("the passphrase must have at least %d characters", minPassphrase)
	}
	addr, err := addressOf(key)
	if err != nil {
		return "", err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	f := &keyFile{Version: keyFileVersion, Address: addr, KDF: "scrypt", N: n, R: scryptR, P: scryptP, Salt: hex.EncodeToString(salt)}
	wrap, err := scrypt.Key([]byte(passphrase), salt, f.N, f.R, f.P, 32)
	if err != nil {
		return "", err
	}
	defer clear(wrap)
	aead, err := seal.AESGCM(wrap)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	f.Nonce = hex.EncodeToString(nonce)
	f.Sealed = hex.EncodeToString(aead.Seal(nil, nonce, key.Key, f.aad()))
	doc, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%s already exists: a key is never overwritten", path)
		}
		return "", err
	}
	if _, err := out.Write(append(doc, '\n')); err != nil {
		return "", discardKeyFile(out, path, err)
	}
	if err := out.Close(); err != nil {
		return "", discardKeyFile(nil, path, err)
	}
	return addr, nil
}

// discardKeyFile removes a key file that could not be written completely (out is closed first when it
// is still open) and returns the cause together with whatever the clean-up itself failed at: a partial
// key file left behind is reported, not hidden, since init refuses to overwrite it.
func discardKeyFile(out *os.File, path string, cause error) error {
	var closeErr error
	if out != nil {
		closeErr = out.Close()
	}
	return errors.Join(cause, closeErr, os.Remove(path))
}

type privateFileModeError struct {
	path string
	mode os.FileMode
}

func (e *privateFileModeError) Error() string {
	return fmt.Sprintf("%q has mode %03o. Run chmod 600 on this file", e.path, e.mode)
}

// checkPrivateFile refuses a file that other users can access, on systems that have file modes: the
// key file and the passphrase file are both secrets, and neither is read from a file open to others.
func checkPrivateFile(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return &privateFileModeError{path: path, mode: st.Mode().Perm()}
	}
	return nil
}

// readKeyFile opens the key file. A file readable by another user is refused on systems that have
// file modes, and so is a header that asks for a cost outside the bounds or a version unknown.
func readKeyFile(path, passphrase string) (*secp256k1.PrivKey, string, error) {
	if err := checkPrivateFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("no key at %s: run `dendra-device init` first", path)
		}
		return nil, "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("no key at %s: run `dendra-device init` first", path)
	}
	var f keyFile
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, "", errors.New("the key file is not a key file of this client")
	}
	if f.Version != keyFileVersion || f.KDF != "scrypt" {
		return nil, "", errors.New("the key file is of a version or a derivation this client does not read")
	}
	if f.N < scryptNMin || f.N > scryptNMax || f.N&(f.N-1) != 0 || f.R != scryptR || f.P != scryptP {
		return nil, "", errors.New("the key file asks for a derivation cost outside what this client accepts")
	}
	salt, err1 := hex.DecodeString(f.Salt)
	nonce, err2 := hex.DecodeString(f.Nonce)
	ct, err3 := hex.DecodeString(f.Sealed)
	if err1 != nil || err2 != nil || err3 != nil || len(salt) != 16 {
		return nil, "", errors.New("the key file is damaged")
	}
	wrap, err := scrypt.Key([]byte(passphrase), salt, f.N, f.R, f.P, 32)
	if err != nil {
		return nil, "", err
	}
	defer clear(wrap)
	aead, err := seal.AESGCM(wrap)
	if err != nil {
		return nil, "", err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, "", errors.New("the key file is damaged")
	}
	pt, err := aead.Open(nil, nonce, ct, f.aad())
	if err != nil {
		return nil, "", errors.New("wrong passphrase, or the key file was altered")
	}
	defer clear(pt)
	if len(pt) != 32 {
		return nil, "", errors.New("the key file is damaged")
	}
	key := &secp256k1.PrivKey{Key: append([]byte(nil), pt...)}
	addr, err := addressOf(key)
	if err != nil || addr != f.Address {
		clearKey(key)
		return nil, "", errors.New("the key does not match the address of its file")
	}
	return key, addr, nil
}
