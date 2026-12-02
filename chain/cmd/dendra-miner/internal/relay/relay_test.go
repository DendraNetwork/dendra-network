package relay

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestSigningFailureSendsNothing(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(201)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	chaincli.Use(nil)
	c := &Client{URL: server.URL, ID: "m"}
	s := &Signer{Chain: &chaincli.Chain{ID: "m", Backend: "test"}, Address: "dendra1x", Dir: dir}
	if c.Put("job__m", wire.Object{"ct": "00"}, nil, s) {
		t.Fatal("deposit reported as sent without a signature")
	}
	if c.Put("job__m", wire.Object{"ct": "00"}, nil, nil) {
		t.Fatal("deposit reported as sent without a signer")
	}
	if posts.Load() != 0 {
		t.Fatal("an unsigned deposit reached the relay")
	}
}

func TestLocalVerification(t *testing.T) {
	key := secp256k1.GenPrivKey()
	address, err := bech32.ConvertAndEncode("dendra", key.PubKey().Address())
	if err != nil {
		t.Fatal(err)
	}
	memo, err := CanonicalDigest("res", "job__m", "m", []byte(`{"ct":"00"}`))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := SignBytes(memo, address, 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	pub := key.PubKey().Bytes()
	if err := Verify(pub, sig, memo, address, 7, 3); err != nil {
		t.Fatal("valid signature refused:", err)
	}
	other := secp256k1.GenPrivKey()
	otherAddr, _ := bech32.ConvertAndEncode("dendra", other.PubKey().Address())
	// A valid signature by this key over a document naming another identity: only the key binding refuses it.
	foreign, _ := SignBytes(memo, otherAddr, 7, 3)
	foreignSig, err := key.Sign(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if Verify(pub, foreignSig, memo, otherAddr, 7, 3) == nil {
		t.Fatal("a key that is not the identity's was accepted")
	}
	if Verify(pub, sig, memo, address, 7, 4) == nil {
		t.Fatal("a signature over another sequence was accepted")
	}
	h := sha256.Sum256([]byte("other"))
	if Verify(pub, sig, string(h[:]), address, 7, 3) == nil {
		t.Fatal("a signature over another memo was accepted")
	}
	if Verify(pub, sig, memo, "not-an-address", 7, 3) == nil {
		t.Fatal("an unreadable identity address was accepted")
	}
}

func TestSignBytesMatchRelayCarrier(t *testing.T) {
	// The document modea/relay_carrier.py::document_amino_note rebuilds, for these inputs, byte for byte.
	want := `{"account_number":"7","chain_id":"dendra/relay-write/v1","fee":{"amount":[],"gas":"200000"},"memo":"ab","msgs":[{"type":"cosmos-sdk/MsgSend","value":{"amount":[{"amount":"1","denom":"udndr"}],"from_address":"dendra1x","to_address":"dendra1x"}}],"sequence":"3"}`
	got, err := SignBytes("ab", "dendra1x", 7, 3)
	if err != nil || string(got) != want {
		t.Fatalf("%s\n%s", got, want)
	}
}

// TestDigestCarriesTheHeight: the digest of a write is the Python's at the same height
// (modea/relay_canon.py::digest, vectors computed with it), and height 0 is the digest every other write signs.
func TestDigestCarriesTheHeight(t *testing.T) {
	body := []byte(`{"cards":[]}`)
	for _, c := range []struct {
		height uint64
		want   string
	}{
		{123456, "49719ab1cd9d7f5c53e5aac7a798071ef49328093d5f52d6da22a1358bd09f5e"},
		{0, "51dd41d820c10b5cc1a881180c9eb3f9b5db4e209c0f1da955ceadf76ea44d3d"},
	} {
		got, err := CanonicalDigestAt("hw-detail/dendra-mainnet", "dm1abc", "dm1abc", body, c.height)
		if err != nil || got != c.want {
			t.Fatalf("height %d: %s %v, want %s", c.height, got, err, c.want)
		}
	}
	if zero, _ := CanonicalDigest("hw-detail/dendra-mainnet", "dm1abc", "dm1abc", body); zero != "51dd41d820c10b5cc1a881180c9eb3f9b5db4e209c0f1da955ceadf76ea44d3d" {
		t.Fatalf("CanonicalDigest is not the digest at height 0: %s", zero)
	}
}
