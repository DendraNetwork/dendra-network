package main

import (
	"strings"
	"testing"
)

func TestParseSignersStrict(t *testing.T) {
	dir := t.TempDir()
	a := newTestKey(t, dir, "a")
	b := newTestKey(t, dir, "b")
	good := "# the project's release keys\n\n" + signersLine("releases@x", "git,dendra-release-statement,dendra-revocation", a) + "\r\n" +
		signersLine("backup@x", "", b) + " a comment\n" + signersLine("releases@x", "git", a) + "\n"
	set, err := parseSigners([]byte(good))
	if err != nil {
		t.Fatalf("a good file refused: %v", err)
	}
	if len(set.Keys) != 3 || set.distinctSigners() != 2 {
		t.Fatalf("keys %d distinct %d, want 3 and 2", len(set.Keys), set.distinctSigners())
	}
	if set.permits(a.ssh(t), nsStatement) == nil || set.permits(b.ssh(t), "anything") == nil {
		t.Fatal("a line permits less than it names")
	}
	onlyRelease, _ := parseSigners([]byte(signersLine("p", "dendra-release", a)))
	if onlyRelease.permits(a.ssh(t), nsGit) != nil {
		t.Fatal("a key named for dendra-release alone is permitted under git")
	}

	refused := map[string]string{
		"ecdsa key":      "p " + ecdsaPubLine(t),
		"cert-authority": "p cert-authority " + a.PubLine,
		"valid-before":   `p valid-before="20300101" ` + a.PubLine,
		"two options":    `p namespaces="git",cert-authority ` + a.PubLine,
		"wildcard ns":    `p namespaces="g*" ` + a.PubLine,
		"principal glob": "* " + a.PubLine,
		"no key":         "p ssh-ed25519",
		"bad base64":     "p ssh-ed25519 !!!!",
		"type mismatch":  "p ssh-rsa " + strings.Fields(a.PubLine)[1],
	}
	for name, line := range refused {
		if _, err := parseSigners([]byte(line + "\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestRotationReaderMatchesScript: the rotation reader keeps the shapes of kit_update.sh. The shell texts
// themselves are checked against these functions by the equivalence bench; this holds the cases.
func TestRotationReaderMatchesScript(t *testing.T) {
	dir := t.TempDir()
	a := newTestKey(t, dir, "a")
	b := newTestKey(t, dir, "b")
	c := newTestKey(t, dir, "c")
	ns := "git,dendra-release-statement,dendra-revocation"
	lineA, lineB, lineC := signersLine("p", ns, a), signersLine("p", ns, b), signersLine("p", ns, c)
	cur := []byte(lineA + "\n" + lineB + "\n")
	cases := []struct {
		name, cand string
		vouch      []string
		kind, key  string
	}{
		{"same", lineA + "\n" + lineB + "\n", []string{a.FP, b.FP}, "", ""},
		{"addition", lineA + "\n" + lineB + "\n" + lineC + "\n", []string{a.FP, b.FP}, "addition", ""},
		{"comment only", "# c\n" + lineA + "\n" + lineB + "\n", []string{a.FP, b.FP}, "addition", ""},
		{"addition in the middle", lineA + "\n" + lineC + "\n" + lineB + "\n", nil, "addition", ""},
		{"swap", lineA + "\n" + lineC + "\n", []string{a.FP, b.FP}, "", "signers-rotation"},
		{"option changed", lineA + "\n" + "p " + b.PubLine + "\n", []string{a.FP, b.FP}, "", "signers-rotation"},
		{"comment on a key line", lineA + " note\n" + lineB + "\n", []string{a.FP, b.FP}, "", "signers-rotation"},
		{"no key", "# nothing\n", []string{a.FP, b.FP}, "", "signers-rotation"},
		{"down to one key", lineA + "\n", []string{a.FP, b.FP}, "removal", ""},
	}
	for _, cs := range cases {
		rot, ref := rotationOf("v1.0.1", cur, []byte(cs.cand), a.FP, cs.vouch)
		gotKey, gotKind := "", ""
		if ref != nil {
			gotKey = ref.Key
		} else {
			gotKind = rot.Kind
		}
		if gotKey != cs.key || gotKind != cs.kind {
			t.Errorf("%s: kind %q refusal %q, want %q %q", cs.name, gotKind, gotKey, cs.kind, cs.key)
		}
	}
	// A removal that keeps the signing key, from three keys to two: allowed while minSigners vouching keys
	// stay (one at the launch, R187; the script asked for the signing key alone).
	cur3 := []byte(lineA + "\n" + lineB + "\n" + lineC + "\n")
	if _, ref := rotationOf("v1", cur3, []byte(lineA+"\n"+lineB+"\n"), a.FP, []string{a.FP, b.FP}); ref != nil {
		t.Errorf("removal keeping both vouching keys refused: %v", ref)
	}
	if _, ref := rotationOf("v1", cur3, []byte(lineA+"\n"+lineC+"\n"), a.FP, []string{a.FP, b.FP}); ref != nil {
		t.Errorf("removal of a vouching key, the signing key kept, refused at a threshold of one: %v", ref)
	}
	if _, ref := rotationOf("v1", cur3, []byte(lineA+"\n"+lineC+"\n"), a.FP, []string{b.FP}); ref == nil || ref.Key != "signers-strict" {
		t.Errorf("a removal that keeps none of the vouching keys accepted: %v", ref)
	}
	// The script's own rule stays: a removal that drops the key of the tag's signature is not followed,
	// even when two other vouching keys stay.
	if _, ref := rotationOf("v1", cur3, []byte(lineB+"\n"+lineC+"\n"), a.FP, []string{a.FP, b.FP, c.FP}); ref == nil || ref.Key != "signers-rotation" {
		t.Errorf("removal of the signing key followed: %v", ref)
	}
}

// TestRotationKeepsATagSigner: a rotation this tool follows by itself never leaves the kit's file without a key
// that may sign a release tag (namespace git), and a vouching key the candidate keeps only under other namespaces
// vouches for nothing. A key named on two lines, under two principals, is how such a file is made: an addition
// keeps every line of the installed file, which signed the tag under git, so only a removal can get there.
func TestRotationKeepsATagSigner(t *testing.T) {
	dir := t.TempDir()
	a := newTestKey(t, dir, "a")
	b := newTestKey(t, dir, "b")
	full := "git,dendra-release-statement,dendra-revocation"
	aGit, aSums := signersLine("p", full, a), signersLine("q", "dendra-release", a)
	bFull, bSums := signersLine("p", full, b), signersLine("q", "dendra-release", b)
	// The signing key's git line removed, its checksum line kept: a removal by the script's rule (the signing
	// key is still named), and a tree on which no tag verifies.
	if _, ref := rotationOf("v1", []byte(aGit+"\n"+aSums+"\n"), []byte(aSums+"\n"), a.FP, []string{a.FP}); ref == nil || ref.Key != "signers-strict" {
		t.Errorf("a removal down to no key that may sign a tag followed: %v", ref)
	}
	// The signing key kept only under the checksum namespace, a cosigning key kept: the vouching rule counts the
	// cosigner, and no key of the candidate may sign a tag. Only the tag-signer rule (signersShort) refuses it.
	bCosign := signersLine("q", "dendra-release-statement", b)
	if _, ref := rotationOf("v1", []byte(aGit+"\n"+aSums+"\n"+bCosign+"\n"), []byte(aSums+"\n"+bCosign+"\n"), a.FP, []string{a.FP, b.FP}); ref == nil || ref.Key != "signers-strict" {
		t.Errorf("a removal that leaves only a cosigner followed: %v", ref)
	}
	// The same with a second key that still may sign: followed.
	if rot, ref := rotationOf("v1", []byte(aGit+"\n"+aSums+"\n"+bFull+"\n"), []byte(aSums+"\n"+bFull+"\n"), a.FP, []string{a.FP, b.FP}); ref != nil || rot.Kind != "removal" {
		t.Errorf("a removal that keeps a key that may sign refused: %v", ref)
	}
	// The one vouching key kept only under the checksum namespace vouches for nothing.
	if _, ref := rotationOf("v1", []byte(aGit+"\n"+bFull+"\n"+bSums+"\n"), []byte(aGit+"\n"+bSums+"\n"), a.FP, []string{b.FP}); ref == nil || ref.Key != "signers-strict" {
		t.Errorf("a removal whose only vouching key is kept outside the release namespaces followed: %v", ref)
	}
}

// TestSignersShort: the rule rotationOf applies to a candidate's file, at the launch's threshold and at two (two
// is not yet the code's threshold, so it is measured here through the rule's own parameter).
func TestSignersShort(t *testing.T) {
	dir := t.TempDir()
	a := newTestKey(t, dir, "a")
	b := newTestKey(t, dir, "b")
	full := "git,dendra-release-statement,dendra-revocation"
	cases := []struct {
		name, file string
		need       int
		short      bool
	}{
		{"one key under git", signersLine("p", "git,dendra-release", a), 1, false},
		{"one key with no namespaces=", signersLine("p", "", a), 1, false},
		{"one key under the checksum namespace only", signersLine("p", "dendra-release", a), 1, true},
		{"one key that may only cosign", signersLine("p", "dendra-release-statement", a), 1, true},
		{"one key, two needed", signersLine("p", full, a), 2, true},
		{"one key on two lines, two needed", signersLine("p", full, a) + "\n" + signersLine("q", "dendra-release-statement", a), 2, true},
		{"a signer and a cosigner, two needed", signersLine("p", "git", a) + "\n" + signersLine("p", "dendra-release-statement", b), 2, false},
		{"a signer and a checksum key, two needed", signersLine("p", full, a) + "\n" + signersLine("p", "dendra-release", b), 2, true},
	}
	for _, c := range cases {
		set, err := parseSigners([]byte(c.file + "\n"))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if why := signersShort(set, c.need); (why != "") != c.short {
			t.Errorf("%s: short %q, want short %v", c.name, why, c.short)
		}
	}
}
