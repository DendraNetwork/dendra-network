package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	pinned12     = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	pinned12Addr = "dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr" // the miner kit's pinned vector for the same path
	goodPass     = "correct horse battery staple"
)

func testKey(t *testing.T) (priv []byte, addr string, path string) {
	t.Helper()
	k, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ = addressOf(k)
	return append([]byte(nil), k.Key...), addr, filepath.Join(t.TempDir(), "sub", "key.json")
}

func TestPhraseDerivationIsTheVectorOfTheKit(t *testing.T) {
	_, addr, _ := testKey(t)
	if addr != pinned12Addr {
		t.Fatalf("address %s, want %s (the wallet's derivation path and prefix)", addr, pinned12Addr)
	}
	if _, err := keyFromPhrase(strings.Replace(pinned12, "about", "abandon", 1)); err == nil {
		t.Fatal("a phrase whose checksum does not hold was accepted")
	}
	p, err := newPhrase()
	if err != nil || len(strings.Fields(p)) != 24 {
		t.Fatalf("new phrase %q, %v", p, err)
	}
}

func TestKeyFileRoundTripAndNothingInClear(t *testing.T) {
	raw, addr, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	got, err := writeKeyFile(path, k, goodPass)
	if err != nil || got != addr {
		t.Fatalf("write: %v %s", err, got)
	}
	file, _ := os.ReadFile(path)
	for _, enc := range []string{hex.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw), string(raw)} {
		if bytes.Contains(file, []byte(enc)) {
			t.Fatal("the private key is in the file in the clear")
		}
	}
	if strings.Contains(string(file), goodPass) {
		t.Fatal("the passphrase is in the file")
	}
	key, a, err := readKeyFile(path, goodPass)
	if err != nil || a != addr || !bytes.Equal(key.Key, raw) {
		t.Fatalf("read: %v %s", err, a)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %o, want 600", st.Mode().Perm())
		}
	}
}

func TestKeyFileRefusesAWrongPassphrase(t *testing.T) {
	_, _, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	if _, err := writeKeyFile(path, k, goodPass); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readKeyFile(path, goodPass+"x"); err == nil {
		t.Fatal("a wrong passphrase opened the key")
	}
}

func TestKeyFileIsNeverOverwrittenAndNeedsALongPassphrase(t *testing.T) {
	_, _, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	if _, err := writeKeyFile(path, k, "short"); err == nil {
		t.Fatal("a short passphrase was accepted")
	}
	if _, err := writeKeyFile(path, k, goodPass); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if _, err := writeKeyFile(path, k, goodPass); err == nil {
		t.Fatal("an existing key file was overwritten")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("the key file changed")
	}
}

// edit rewrites a field of the key file and says whether the file still opens.
func editedKeyOpens(t *testing.T, mutate func(f map[string]any)) bool {
	t.Helper()
	_, _, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	if _, err := writeKeyFile(path, k, goodPass); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	mutate(f)
	out, _ := json.Marshal(f)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := readKeyFile(path, goodPass)
	return err == nil
}

func TestKeyFileTamperingIsRefused(t *testing.T) {
	cases := map[string]func(f map[string]any){
		"another address in the header": func(f map[string]any) {
			f["address"] = "dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"
		},
		"a flipped ciphertext":     func(f map[string]any) { f["sealed"] = "00" + f["sealed"].(string)[2:] },
		"another salt":             func(f map[string]any) { f["salt"] = strings.Repeat("ab", 16) },
		"a cost below the floor":   func(f map[string]any) { f["n"] = float64(1 << 10) },
		"a cost above the ceiling": func(f map[string]any) { f["n"] = float64(1 << 24) },
		"another version":          func(f map[string]any) { f["version"] = float64(2) },
		"an unknown field":         func(f map[string]any) { f["extra"] = "x" },
		"another derivation":       func(f map[string]any) { f["kdf"] = "pbkdf2" },
		"a cost that is no power":  func(f map[string]any) { f["n"] = float64(1<<15 + 1) },
	}
	for name, m := range cases {
		if editedKeyOpens(t, m) {
			t.Errorf("%s: the file still opened", name)
		}
	}
	if !editedKeyOpens(t, func(map[string]any) {}) {
		t.Fatal("the unedited file does not open: the cases above prove nothing")
	}
}

// Every header field is part of what the ciphertext authenticates: a change to any of them changes
// the associated data (the derivation and the address check would catch most of them first, which
// is why this is asserted on the data itself).
func TestKeyFileAssociatedDataCoversEveryHeaderField(t *testing.T) {
	base := keyFile{Version: 1, Address: "dendra1x", KDF: "scrypt", N: 1 << 15, R: 8, P: 1, Salt: "00"}
	for name, mutate := range map[string]func(f *keyFile){
		"version": func(f *keyFile) { f.Version = 2 },
		"address": func(f *keyFile) { f.Address = "dendra1y" },
		"kdf":     func(f *keyFile) { f.KDF = "pbkdf2" },
		"n":       func(f *keyFile) { f.N = 1 << 16 },
		"r":       func(f *keyFile) { f.R = 9 },
		"p":       func(f *keyFile) { f.P = 2 },
		"salt":    func(f *keyFile) { f.Salt = "01" },
	} {
		other := base
		mutate(&other)
		if bytes.Equal(base.aad(), other.aad()) {
			t.Errorf("a change of the %s leaves the associated data unchanged", name)
		}
	}
}

// A file whose cost is below the floor, sealed correctly at that cost, would open if the floor were
// not applied before any derivation: the reader refuses it for its header alone.
func TestKeyFileCostBelowTheFloorIsRefusedEvenWhenItIsSealedAtThatCost(t *testing.T) {
	_, _, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	if _, err := writeKeyFileCost(path, k, goodPass, scryptNMin/2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readKeyFile(path, goodPass); err == nil || !strings.Contains(err.Error(), "cost") {
		t.Fatalf("a key file sealed below the cost floor was read: %v", err)
	}
	_, _, control := testKey(t)
	if _, err := writeKeyFileCost(control, k, goodPass, scryptNMin); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readKeyFile(control, goodPass); err != nil {
		t.Fatalf("a key file at the floor itself was refused: %v", err)
	}
}

func TestKeyFileReadableByOthersIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	_, _, path := testKey(t)
	k, _ := keyFromPhrase(pinned12)
	if _, err := writeKeyFile(path, k, goodPass); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readKeyFile(path, goodPass); err == nil {
		t.Fatal("a key file readable by other users was opened")
	}
}

// A key file that could not be written completely is removed, and a removal that fails is reported
// with the cause: init refuses to overwrite a key file, so a partial one left behind must be reported.
func TestDiscardKeyFileReportsWhatItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file in a read-only directory")
	}
	cause := errors.New("no space left on device")
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardKeyFile(out, path, cause); !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("a clean removal changed the error: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the partial key file was left behind")
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	err = discardKeyFile(nil, path, cause)
	if !errors.Is(err, cause) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the removal that failed was not reported with the cause: %v", err)
	}
}
