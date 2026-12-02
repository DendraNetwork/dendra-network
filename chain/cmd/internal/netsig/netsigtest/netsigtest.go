// Package netsigtest signs the network files of a bench's fabricated tree with a throwaway key, as the release
// key signs the kit's: <dir>/<name>.conf.sig beside the file, and the key in <parent of dir>/RELEASE_SIGNERS, the
// place the miner reads its signers from (internal/config/config.go::LoadNetwork).
package netsigtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
)

var (
	once sync.Once
	key  ed25519.PrivateKey
)

// Key is the throwaway signing key of the benches, one per test binary.
func Key() ed25519.PrivateKey {
	once.Do(func() {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		key = k
	})
	return key
}

// WriteSigners writes the signers file of the networks directory dir, naming the bench key under netsig.Namespace.
func WriteSigners(t testing.TB, dir string) string {
	t.Helper()
	line, err := netsig.SignerLine("bench@example.com", Key().Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(filepath.Clean(dir)), netsig.SignersName)
	if err := os.WriteFile(path, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Sign signs <dir>/<name>.conf as it is on disk, and writes the signers file beside dir.
func Sign(t testing.TB, dir, name string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, name+".conf"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := netsig.Sign(Key(), name, content)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".conf"+netsig.SigSuffix), sig, 0o644); err != nil {
		t.Fatal(err)
	}
	WriteSigners(t, dir)
}
