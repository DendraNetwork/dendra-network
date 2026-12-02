package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSSHSigAgainstSSHKeygen: a signature ssh-keygen makes verifies here, one made here verifies with
// ssh-keygen, and each refuses the same altered inputs (three answers: both accept, both refuse, or a
// disagreement, which fails the bench).
func TestSSHSigAgainstSSHKeygen(t *testing.T) {
	needTools(t, "ssh-keygen")
	dir := t.TempDir()
	k := newTestKey(t, dir, "k")
	other := newTestKey(t, dir, "o")
	msg := []byte("dendra-release-statement: 1\ntag: v1.0.0\n")
	msgFile := filepath.Join(dir, "msg")
	if err := os.WriteFile(msgFile, msg, 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, dir, "ssh-keygen", "-q", "-Y", "sign", "-f", k.File, "-n", nsRelease, msgFile)
	armored, err := os.ReadFile(msgFile + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := dearmorSSHSig(armored)
	if err != nil {
		t.Fatalf("dearmor of ssh-keygen's signature: %v", err)
	}
	sig, err := parseSSHSig(blob)
	if err != nil {
		t.Fatalf("parse of ssh-keygen's signature: %v", err)
	}
	if err := verifySSHSig(sig, nsRelease, msg); err != nil {
		t.Fatalf("ssh-keygen's signature does not verify here: %v", err)
	}
	if verifySSHSig(sig, nsGit, msg) == nil {
		t.Fatal("a signature under dendra-release verified under git")
	}
	if verifySSHSig(sig, nsRelease, append([]byte{}, append(msg, 'x')...)) == nil {
		t.Fatal("a signature verified over an altered message")
	}

	allowed := filepath.Join(dir, "allowed")
	if err := os.WriteFile(allowed, []byte(signersLine("p@x", "git,dendra-release", k)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	keygenVerify := func(sigBlob []byte, ns string, m []byte) bool {
		sf := filepath.Join(dir, "mine.sig")
		if err := os.WriteFile(sf, armorSSHSig(sigBlob), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := run(t, dir, m, "ssh-keygen", "-Y", "verify", "-f", allowed, "-I", "p@x", "-n", ns, "-s", sf)
		return err == nil
	}
	mine, err := signSSHSig(k.Priv, nsRelease, msg)
	if err != nil {
		t.Fatal(err)
	}
	theirs, _ := signSSHSig(other.Priv, nsRelease, msg)
	cases := []struct {
		name string
		blob []byte
		ns   string
		msg  []byte
		want bool
	}{
		{"good", mine, nsRelease, msg, true},
		{"other namespace", mine, nsGit, msg, false},
		{"altered message", mine, nsRelease, append(append([]byte{}, msg...), '!'), false},
		{"other key", theirs, nsRelease, msg, false},
	}
	set, err := parseSigners([]byte(signersLine("p@x", "git,dendra-release", k)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		ks := keygenVerify(c.blob, c.ns, c.msg)
		s, err := parseSSHSig(c.blob)
		// The same three questions ssh-keygen answers: the blob parses, its key is allowed for the
		// namespace, the signature holds.
		here := err == nil && set.permits(s.PublicKey, c.ns) != nil && verifySSHSig(s, c.ns, c.msg) == nil
		if ks != c.want || here != c.want {
			t.Errorf("%s: ssh-keygen %v, here %v, want %v", c.name, ks, here, c.want)
		}
	}
}

// TestSSHSigRefusesOtherKeyTypes: a signature ssh-keygen makes with an ecdsa key is refused when it is
// read, before any key file is consulted.
func TestSSHSigRefusesOtherKeyTypes(t *testing.T) {
	needTools(t, "ssh-keygen")
	dir := t.TempDir()
	key := filepath.Join(dir, "e")
	mustRun(t, dir, "ssh-keygen", "-q", "-t", "ecdsa", "-N", "", "-f", key)
	msg := filepath.Join(dir, "m")
	if err := os.WriteFile(msg, []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, dir, "ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", nsRelease, msg)
	armored, _ := os.ReadFile(msg + ".sig")
	blob, err := dearmorSSHSig(armored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseSSHSig(blob); err == nil || !strings.Contains(err.Error(), "only ssh-ed25519") {
		t.Fatalf("an ecdsa signature: %v", err)
	}
}

// TestSSHSigNamespaceNamed: a signature under another namespace is refused with that cause named.
func TestSSHSigNamespaceNamed(t *testing.T) {
	k := newTestKey(t, t.TempDir(), "k")
	blob, _ := signSSHSig(k.Priv, nsRelease, []byte("m"))
	sig, err := parseSSHSig(blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySSHSig(sig, nsGit, []byte("m")); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("another namespace: %v", err)
	}
}

// TestSSHSigRefusesMalformed: every malformed blob is refused, never read as a signature.
func TestSSHSigRefusesMalformed(t *testing.T) {
	dir := t.TempDir()
	k := newTestKey(t, dir, "k")
	good, _ := signSSHSig(k.Priv, nsRelease, []byte("m"))
	bad := map[string][]byte{
		"empty":          {},
		"no preamble":    append([]byte("SSHSIX"), good[6:]...),
		"version 2":      append(append([]byte{}, good[:6]...), append([]byte{0, 0, 0, 2}, good[10:]...)...),
		"truncated":      good[:len(good)-3],
		"trailing bytes": append(append([]byte{}, good...), 0),
	}
	for name, b := range bad {
		if _, err := parseSSHSig(b); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if _, err := dearmorSSHSig(append(armorSSHSig(good), []byte("tail\n")...)); err == nil {
		t.Error("an armored signature followed by text was read")
	}
}
