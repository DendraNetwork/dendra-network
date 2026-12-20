package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// A request nonce of the wrong size must be refused as an invalid envelope. GCM panics on
// such a nonce, so without the size check one malformed request would stop the miner.
func TestRequestNonceSizeRefused(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := sessionKey(client.Bytes(), sk.PublicKey().Bytes(), "nonce-job")
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(k)
	if err != nil {
		t.Fatal(err)
	}
	ct := a.Seal(nil, make([]byte, a.NonceSize()), []byte("A local test question."), []byte("nonce-job"))
	m := miner{id: "dm1test", sk: sk.Bytes(), engine: engine{Name: "mock", EmbedMode: "hash"}}
	for _, size := range []int{0, a.NonceSize() - 1, a.NonceSize() + 1, 32} {
		req := object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()),
			"nonce": hex.EncodeToString(make([]byte, size)), "ct": hex.EncodeToString(ct), "max_out": json.Number("1")}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("nonce of %d bytes: the miner panicked: %v", size, r)
				}
			}()
			_, _, _, _, err := m.handle("nonce-job", req, "")
			stage, ok := err.(jobStageError)
			if !ok || stage.stage != "decrypt" || stage.reason != "invalid request envelope nonce" {
				t.Fatalf("nonce of %d bytes: got %v, want the invalid nonce refusal", size, err)
			}
		}()
	}
}
