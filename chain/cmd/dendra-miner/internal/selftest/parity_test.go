package selftest

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestC3ChecksTheLocalAndAnchoredVRFKey(t *testing.T) {
	dir := t.TempDir()
	const mid = "dm1bench"
	const addr = "dendra1bench"
	local := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	public := hex.EncodeToString(local[ed25519.SeedSize:])
	wrong := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	wrong[0] = 1
	wrong = ed25519.NewKeyFromSeed(wrong[:ed25519.SeedSize])
	bin := filepath.Join(dir, "dendrad")
	script := "#!/bin/sh\ncase $1 in\nkeys) echo " + addr + " ;;\nquery) echo '{\"miner\":{\"miner_id\":\"dm1bench\",\"creator\":\"dendra1bench\",\"operator\":\"" + addr + "\",\"vrf_pubkey\":\"" + public + "\"}}' ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DENDRA_KEYRING_DIR", dir)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	chaincli.Use(nil)
	opts := Options{ID: mid, Keydir: dir, Only: map[string]bool{"C3": true}}
	run := func(want, message string) {
		t.Helper()
		r := Run(context.Background(), opts, Env{})
		if len(r.Checks) != 1 || r.Checks[0].State != want || !strings.Contains(r.Checks[0].Measured, message) {
			t.Fatalf("C3 = %+v, want %s and %q", r.Checks, want, message)
		}
	}
	run(KO, "VRF secret")
	if err := os.WriteFile(filepath.Join(dir, mid+".vrf"), []byte(hex.EncodeToString(wrong)), 0600); err != nil {
		t.Fatal(err)
	}
	run(KO, "VRF key mismatch")
	if err := os.WriteFile(filepath.Join(dir, mid+".vrf"), []byte(hex.EncodeToString(local)), 0600); err != nil {
		t.Fatal(err)
	}
	pass := filepath.Join(dir, "phrase")
	if err := os.WriteFile(pass, []byte("bench phrase"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", pass)
	if err := os.Mkdir(filepath.Join(dir, "keyring-test"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keyring-test", "bench.info"), []byte("record"), 0600); err != nil {
		t.Fatal(err)
	}
	run(OK, "VRF key")
	got, err := os.ReadFile(filepath.Join(dir, mid+".vrf"))
	if err != nil || string(got) != hex.EncodeToString(local) {
		t.Fatal("C3 rewrote the plaintext VRF key")
	}
}

func TestC10AndC11ReportAMuteJudge(t *testing.T) {
	opts := Options{Keydir: t.TempDir(), StatusPath: filepath.Join(t.TempDir(), "missing.json"), Only: map[string]bool{"C10": true, "C11": true}}
	r := Run(context.Background(), opts, Env{"DENDRA_MINER_JUDGE": "1", "OLLAMA_ENDPOINT": ""})
	if len(r.Checks) != 2 || r.Checks[0].State != KO || r.Checks[1].State != KO ||
		!strings.Contains(r.Checks[0].Measured, "no judge endpoint") || !strings.Contains(r.Checks[1].Measured, "mute") {
		t.Fatalf("judge checks = %+v, want a missing engine and a mute judge", r.Checks)
	}
}
