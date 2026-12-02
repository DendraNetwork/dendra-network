package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// testKey is a throwaway ed25519 key: its private key file (for ssh-keygen and git) and its public line.
type testKey struct {
	Priv    ed25519.PrivateKey
	File    string
	PubLine string // "ssh-ed25519 AAAA..."
	FP      string
}

func newTestKey(t *testing.T, dir, name string) testKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, name)
	if err := os.WriteFile(f, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, _ := ssh.NewPublicKey(priv.Public())
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	if err := os.WriteFile(f+".pub", []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return testKey{Priv: priv, File: f, PubLine: line, FP: ssh.FingerprintSHA256(pub)}
}

func (k testKey) ssh(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, err := ssh.NewPublicKey(k.Priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// ecdsaPubLine is the public line of a throwaway ecdsa key: a key type this tool refuses.
func ecdsaPubLine(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func signersLine(principal, namespaces string, k testKey) string {
	if namespaces == "" {
		return principal + " " + k.PubLine
	}
	return principal + ` namespaces="` + namespaces + `" ` + k.PubLine
}

// needTools skips a bench whose tools are absent, and says so: a skipped interop case is a blind spot
// that is printed, never a silent pass.
func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, x := range tools {
		if _, err := exec.LookPath(x); err != nil {
			t.Skipf("blind spot: %s is not installed, this interop case is not measured", x)
		}
	}
}

func run(t *testing.T, dir string, stdin []byte, name string, args ...string) ([]byte, error) {
	t.Helper()
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	return c.CombinedOutput()
}

func mustRun(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	out, err := run(t, dir, nil, name, args...)
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}
