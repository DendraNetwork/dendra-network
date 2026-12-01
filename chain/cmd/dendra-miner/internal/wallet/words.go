// Package wallet holds what the kit does with the 24 words of a miner's wallet, the wallet that owns the miner and is
// paid its income: it makes a new phrase and shows it on the interactive terminal of the machine only, it reads
// a phrase typed there, and it derives the wallet's key in memory to sign the registration, then clears it. No word and
// no key of the wallet is ever written: not to a file, a log, the environment, or an output that is not a terminal.
//
// The derivation is the one of the site's wallet and of `dendrad keys add --recover` (BIP-39 with no passphrase,
// BIP-44 path m/44'/118'/0'/0/0, secp256k1), which dendra/onchain-staging/dendra_wallet_vector_test.sh compares with
// an independent derivation; TestDerivationIsTheVector holds this package to the same vector.
package wallet

import (
	"crypto/rand"
	"errors"
	"io"
	"strings"

	"github.com/cosmos/cosmos-sdk/crypto/hd"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	bip39 "github.com/cosmos/go-bip39"
)

// Words is the length of a phrase the kit makes and reads: 24 words, 256 bits of entropy.
const Words = 24

// Path is the account the miner's wallet is, account 0 of the phrase (wave c opens card k at .../0/k).
const Path = "m/44'/118'/0'/0/0"

// Prefix is the chain's account prefix.
const Prefix = "dendra"

// PrivKey is the wallet's key while it signs, in memory only.
type PrivKey = *secp256k1.PrivKey

// Entropy is the source of a new phrase; a variable so that a test can fix the phrase it then looks for everywhere.
var Entropy io.Reader = rand.Reader

// wordIndex is the BIP-39 English list, word -> position.
var wordIndex = func() map[string]int {
	m := make(map[string]int, 2048)
	for i, w := range bip39.EnglishWordList {
		m[w] = i
	}
	return m
}()

// IsWord says whether w is a word of the BIP-39 English list, as typed (lower case, no space).
func IsWord(w string) bool {
	_, ok := wordIndex[w]
	return ok
}

// NewPhrase is a new phrase of 24 words from 256 bits of Entropy. The entropy is cleared before it returns.
func NewPhrase() ([]string, error) {
	ent := make([]byte, 32)
	defer clear(ent)
	if _, err := io.ReadFull(Entropy, ent); err != nil {
		return nil, errors.New("no entropy could be read for a new phrase")
	}
	m, err := bip39.NewMnemonic(ent)
	if err != nil {
		return nil, errors.New("a new phrase could not be made")
	}
	words := strings.Fields(m)
	if len(words) != Words {
		return nil, errors.New("a new phrase does not have 24 words")
	}
	return words, nil
}

// ErrChecksum is the answer to 24 words of the list whose checksum does not hold: one is wrong or out of place.
var ErrChecksum = errors.New("the 24 words do not form a phrase: its checksum does not hold, so a word is wrong or out of place")

// Key is the wallet's key derived from the phrase, and its address. The caller clears the key (Clear) as soon as it
// has signed. The derived bytes are cleared here; the seed, inside hd.Derive, is not reachable to clear.
func Key(words []string) (*secp256k1.PrivKey, string, error) {
	if len(words) != Words {
		return nil, "", errors.New("a phrase of 24 words is required")
	}
	for _, w := range words {
		if !IsWord(w) {
			return nil, "", errors.New("a word is not of the BIP-39 English list")
		}
	}
	return derive(strings.Join(words, " "))
}

// derive is the key and the address of a phrase of any BIP-39 length: the kit makes and reads 24 words only (Key), and
// the 12 words of the pinned vector hold the derivation to the site's.
func derive(m string) (*secp256k1.PrivKey, string, error) {
	if _, err := bip39.MnemonicToByteArray(m); err != nil {
		return nil, "", ErrChecksum
	}
	raw, err := hd.Secp256k1.Derive()(m, "", Path)
	if err != nil {
		return nil, "", errors.New("the key could not be derived from the phrase")
	}
	defer clear(raw)
	if len(raw) != 32 {
		return nil, "", errors.New("the derived key is not 32 bytes")
	}
	key := &secp256k1.PrivKey{Key: append([]byte(nil), raw...)}
	addr, err := bech32.ConvertAndEncode(Prefix, key.PubKey().Address())
	if err != nil {
		Clear(key)
		return nil, "", errors.New("the address of the key could not be written")
	}
	return key, addr, nil
}

// Address is the address the phrase gives, with its key cleared at once.
func Address(words []string) (string, error) {
	key, addr, err := Key(words)
	if err != nil {
		return "", err
	}
	Clear(key)
	return addr, nil
}

// Clear overwrites the key's bytes. The words, Go strings, cannot be overwritten in place: they live only in this
// process, which ends right after the signature, and the memory is locked against the swap where the memlock limit
// allows it (confine.Apply; walletConfine in wallet_cli.go says on the terminal when it does not).
func Clear(key *secp256k1.PrivKey) {
	if key != nil {
		clear(key.Key)
		key.Key = nil
	}
}
