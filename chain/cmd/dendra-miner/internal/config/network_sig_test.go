package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G102: the network file the miner signs for is the one the release key signed. Every case below starts from a
// file that LoadNetwork accepts once signed, and changes one thing.

const sigDecl = "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n"

func signedTree(t *testing.T, names ...string) string {
	t.Helper()
	nets := filepath.Join(t.TempDir(), "networks")
	if err := os.MkdirAll(nets, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(nets, n+".conf"), []byte(sigDecl), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, nets, n)
	}
	return nets
}

func wantSigRefusal(t *testing.T, err error, why string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || !strings.Contains(e.Error(), why) {
		t.Fatalf("got %v; want a refusal saying %q", err, why)
	}
}

func TestSignedNetworkFileIsRead(t *testing.T) {
	nets := signedTree(t, "net9")
	n, err := LoadNetwork(nets, "net9")
	if err != nil || n.ChainID != "dendra-9" {
		t.Fatalf("signed file: %v, %v", n, err)
	}
}

func TestUnsignedNetworkFileIsRefused(t *testing.T) {
	nets := signedTree(t, "net9")
	if err := os.Remove(filepath.Join(nets, "net9.conf.sig")); err != nil {
		t.Fatal(err)
	}
	_, err := LoadNetwork(nets, "net9")
	wantSigRefusal(t, err, "not signed")
}

func TestChangedNetworkFileIsRefused(t *testing.T) {
	nets := signedTree(t, "net9")
	changed := strings.Replace(sigDecl, "relay.invalid", "relay.evil.invalid", 1)
	if err := os.WriteFile(filepath.Join(nets, "net9.conf"), []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadNetwork(nets, "net9")
	wantSigRefusal(t, err, "does not verify")
}

// The signature names its network: the file and signature of one network copied under another name are refused.
func TestAnotherNetworksSignatureIsRefused(t *testing.T) {
	nets := signedTree(t, "testnet")
	for _, suffix := range []string{".conf", ".conf.sig"} {
		b, err := os.ReadFile(filepath.Join(nets, "testnet"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nets, "mainnet"+suffix), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := LoadNetwork(nets, "mainnet")
	wantSigRefusal(t, err, "does not verify")
}

func TestNetworkSignedByAnUnknownKeyIsRefused(t *testing.T) {
	nets := signedTree(t, "net9")
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	sig, err := netsig.Sign(other, "net9", []byte(sigDecl))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nets, "net9.conf.sig"), sig, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadNetwork(nets, "net9")
	wantSigRefusal(t, err, "does not allow")
}

// A key the signers file names for the release namespaces only signs no network file.
func TestKeyNotAllowedForNetworksIsRefused(t *testing.T) {
	nets := signedTree(t, "net9")
	path := filepath.Join(filepath.Dir(nets), netsig.SignersName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	only := strings.Replace(string(b), `namespaces="`+netsig.Namespace+`"`, `namespaces="git,dendra-release"`, 1)
	if only == string(b) {
		t.Fatal("the fixture's signers line has no namespaces option")
	}
	if err := os.WriteFile(path, []byte(only), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadNetwork(nets, "net9")
	wantSigRefusal(t, err, "does not allow")
}

// The signers come from beside the networks directory, not from inside it: a directory mounted over
// /app/networks cannot bring its own key.
func TestSignersInsideTheNetworksDirectoryAreNotRead(t *testing.T) {
	nets := signedTree(t, "net9")
	path := filepath.Join(filepath.Dir(nets), netsig.SignersName)
	if err := os.Rename(path, filepath.Join(nets, netsig.SignersName)); err != nil {
		t.Fatal(err)
	}
	_, err := LoadNetwork(nets, "net9")
	wantSigRefusal(t, err, "signers file unreadable")
}

// A relative networks directory has its signers beside it too: `--networks .` does not read RELEASE_SIGNERS in
// the directory it names (relecture-g102.md, C2).
func TestRelativeNetworksDirectoryReadsSignersBesideIt(t *testing.T) {
	nets := signedTree(t, "net9")
	path := filepath.Join(filepath.Dir(nets), netsig.SignersName)
	if err := os.Rename(path, filepath.Join(nets, netsig.SignersName)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nets)
	_, err := LoadNetwork(".", "net9")
	wantSigRefusal(t, err, "signers file unreadable")
	if got, want := SignersFile("."), path; got != want {
		t.Fatalf("SignersFile(.) = %s, want %s", got, want)
	}
}

func TestOversizedSignatureIsRefused(t *testing.T) {
	nets := signedTree(t, "net9")
	big := make([]byte, netsig.MaxSigBytes+1)
	if err := os.WriteFile(filepath.Join(nets, "net9.conf.sig"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadNetwork(nets, "net9")
	// Refused by the bounded read, before the whole file is held: the verifier's own bound says otherwise.
	wantSigRefusal(t, err, "unreadable: exceeds")
}
