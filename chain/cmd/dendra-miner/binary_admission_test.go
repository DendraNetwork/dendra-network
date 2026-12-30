//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

func TestBootstrapSignsBinarySession(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	session := strings.Repeat("12", 32)
	wantBody := fmt.Sprintf(`{"kit_version":5,"session":%q,"sha256":"%x"}`, session, sha256.Sum256(raw))
	key := secp256k1.GenPrivKey()
	address, err := bech32.ConvertAndEncode("dendra", key.PubKey().Address())
	if err != nil {
		t.Fatal(err)
	}
	memo, err := relay.CanonicalDigestAt("admission", "m1", "m1", []byte(wantBody), 0)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := relay.SignBytes(memo, address, 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	sig64 := base64.StdEncoding.EncodeToString(sig)
	pub64 := base64.StdEncoding.EncodeToString(key.PubKey().Bytes())
	// Only the offline signer and the account query are available in this fixture.
	dir := t.TempDir()
	cli := filepath.Join(dir, "dendrad")
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  "query auth") echo '{"account":{"account_number":"7","sequence":"3"}}' ;;
  "tx sign") echo '{"auth_info":{"signer_infos":[{"public_key":{"key":"%s"},"mode_info":{"single":{"mode":"SIGN_MODE_LEGACY_AMINO_JSON"}}}]},"signatures":["%s"]}' ;;
  *) exit 2 ;;
esac
`, pub64, sig64)
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: cli})
	t.Cleanup(func() { chaincli.Use(nil) })
	var code atomic.Int32
	code.Store(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admission/m1" {
			http.NotFound(w, r)
			return
		}
		if r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(map[string]string{"session": session})
			return
		}
		b, _ := io.ReadAll(r.Body)
		if string(b) != wantBody || r.Header.Get("X-Dendra-Sig") != sig64 || r.Header.Get("X-Dendra-Miner") != "m1" {
			t.Errorf("unexpected signed request: body %s, miner %q", b, r.Header.Get("X-Dendra-Miner"))
		}
		w.WriteHeader(int(code.Load()))
	}))
	defer srv.Close()
	kit := uint64(5)
	m := &miner{id: "m1", relay: srv.URL, dir: dir, kit: &kit}
	c := &chaincli.Chain{ID: m.id, Backend: "test"}
	s := &relay.Signer{Chain: c, Address: address, Dir: dir}
	now := time.Unix(1000, 0)
	b := status.NewBootstrapDeposits()
	_ = b.Record("pub", "ok")
	bootstrapRound(b, m, c, "", s, now, func(line string) { t.Log(line) })
	if b.Status()["attest"] != "ok" {
		t.Fatalf("first signed proof: %v", b.Status())
	}
	if bootstrapDue(true, b, now.Add(time.Minute)) || !bootstrapDue(true, b, now.Add(10*time.Minute)) {
		t.Fatal("attestation was not renewed on time")
	}
	code.Store(409)
	bootstrapRound(b, m, c, "", s, now.Add(10*time.Minute), func(line string) { t.Log(line) })
	if b.Status()["attest"] != "refused" || !bootstrapDue(true, b, now.Add(11*time.Minute)) {
		t.Fatalf("refused renewal must retry: %v", b.Status())
	}
}
