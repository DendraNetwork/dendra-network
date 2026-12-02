package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	sdkmath "cosmossdk.io/math"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
)

// The signer: the key of `judge_weights_signer`, read from a file, and the transactions it signs. The format of the
// file is the one the card attestor reads: 32 bytes of hexadecimal on one line, mode 0600,
// outside every data directory. Its name and path come from the key ceremony.

const addressPrefix = "dendra"

// readKey reads the signer key. forbidden are directories the key must not lie in (the node's home): a key there
// would be copied by every backup of the chain data.
func readKey(path string, forbidden ...string) (*secp256k1.PrivKey, error) {
	if path == "" {
		return nil, errors.New("no key path")
	}
	// Both sides resolved, links included: a link to a key inside the node's home, or a forbidden directory named
	// through a link, is still inside.
	abs, err := resolve(path)
	if err != nil {
		return nil, errors.New("the key cannot be read")
	}
	for _, dir := range forbidden {
		if dir == "" {
			continue
		}
		d, err := resolve(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a directory that does not exist holds no key
		}
		sep := string(filepath.Separator)
		if err != nil || abs == d || strings.HasPrefix(abs, strings.TrimSuffix(d, sep)+sep) {
			return nil, errors.New("the key lies inside a data directory")
		}
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the key cannot be read")
	}
	// Mode 0600 or 0400, or the systemd credential: 0440 where the group bits are an ACL mask that grants read to
	// this process's user alone (keyacl_linux.go).
	if perm := info.Mode().Perm(); perm&0o077 != 0 && !readableByOwnerAndMe(abs, perm) {
		return nil, errors.New("the key is readable by others than its owner")
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, errors.New("the key cannot be read")
	}
	bz, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(bz) != 32 {
		return nil, errors.New("the key is not 32 bytes of hexadecimal")
	}
	return &secp256k1.PrivKey{Key: bz}, nil
}

// resolve is the absolute path with every link followed; a path that does not exist is refused.
func resolve(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func addressOf(key *secp256k1.PrivKey) (string, error) {
	return bech32.ConvertAndEncode(addressPrefix, key.PubKey().Address())
}

// signTx builds and signs, in SIGN_MODE_DIRECT, one transaction of msgs: the bytes the ante handler verifies
// (x/auth/ante/sigverify.go) against the account number, the sequence and the chain id. The card attestor builds
// its own the same way, in a binary this one cannot import.
func signTx(key *secp256k1.PrivKey, chainID string, account, sequence, feeUdndr, gas uint64, msgs ...sdk.Msg) ([]byte, error) {
	if len(msgs) == 0 || chainID == "" {
		return nil, errors.New("nothing to sign")
	}
	anys := make([]*codectypes.Any, 0, len(msgs))
	for _, m := range msgs {
		a, err := codectypes.NewAnyWithValue(m)
		if err != nil {
			return nil, err
		}
		anys = append(anys, a)
	}
	body, err := (&txtypes.TxBody{Messages: anys}).Marshal()
	if err != nil {
		return nil, err
	}
	pub, err := codectypes.NewAnyWithValue(key.PubKey())
	if err != nil {
		return nil, err
	}
	var fee sdk.Coins
	if feeUdndr > 0 {
		fee = sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(feeUdndr)))
	}
	auth, err := (&txtypes.AuthInfo{
		SignerInfos: []*txtypes.SignerInfo{{
			PublicKey: pub,
			ModeInfo:  &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signing.SignMode_SIGN_MODE_DIRECT}}},
			Sequence:  sequence,
		}},
		Fee: &txtypes.Fee{Amount: fee, GasLimit: gas},
	}).Marshal()
	if err != nil {
		return nil, err
	}
	doc, err := (&txtypes.SignDoc{BodyBytes: body, AuthInfoBytes: auth, ChainId: chainID, AccountNumber: account}).Marshal()
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(doc)
	if err != nil {
		return nil, err
	}
	return (&txtypes.TxRaw{BodyBytes: body, AuthInfoBytes: auth, Signatures: [][]byte{sig}}).Marshal()
}

// txHash is the hash CometBFT indexes a transaction by.
func txHash(tx []byte) []byte {
	h := sha256.Sum256(tx)
	return h[:]
}
