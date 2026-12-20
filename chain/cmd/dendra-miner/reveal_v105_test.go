package main

// SessionKey and Open from v1.0.5:chain/cmd/dendra-miner/internal/reveal/seal.go.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func v105SessionKey(sk, pk []byte, info string) ([]byte, error) {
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

var errV105NoEnvelope = errors.New("no envelope")

// Open opens an envelope {client_eph_pk?, nonce, ct} sealed to sk under aad, as the miner sealed it when
// it served the job (reveal_worker.py::_decrypt_from_relay). An undecodable or unauthenticated envelope is
// an error, as the Python raises; an absent one is errV105NoEnvelope.
func v105Open(blob wire.Object, sk []byte, ephHex, aad string) (string, string, error) {
	if blob == nil {
		return "", "", errV105NoEnvelope
	}
	if _, has := blob["ct"]; !has {
		return "", "", errV105NoEnvelope
	}
	if v, has := blob["client_eph_pk"]; has {
		ephHex = wire.Text(v)
	}
	if ephHex == "" {
		return "", "", errV105NoEnvelope
	}
	eph, err := hex.DecodeString(ephHex)
	if err != nil {
		return "", "", err
	}
	k, err := v105SessionKey(sk, eph, aad)
	if err != nil {
		return "", "", err
	}
	defer clear(k)
	nonce, err := hex.DecodeString(wire.Text(blob["nonce"]))
	if err != nil {
		return "", "", err
	}
	ct, err := hex.DecodeString(wire.Text(blob["ct"]))
	if err != nil {
		return "", "", err
	}
	// cryptography's `AESGCM` takes a nonce of 8 to 128 bytes; the miner seals with 12.
	if len(nonce) < 8 || len(nonce) > 128 {
		return "", "", errors.New("invalid nonce")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", "", err
	}
	a, err := cipher.NewGCMWithNonceSize(block, len(nonce))
	if err != nil {
		return "", "", err
	}
	pt, err := a.Open(nil, nonce, ct, []byte(aad))
	if err != nil {
		return "", "", err
	}
	defer clear(pt)
	return strings.ToValidUTF8(string(pt), "\uFFFD"), ephHex, nil
}
