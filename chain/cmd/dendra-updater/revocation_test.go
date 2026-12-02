package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

// fabricatedRevocationTag is a revoke-<n> tag signed by git with signer, its statement cosigned by cosigners.
func fabricatedRevocationTag(t *testing.T, name string, items []string, signer ed25519.PrivateKey, cosigners ...ed25519.PrivateKey) *tagObject {
	t.Helper()
	st, err := formatRevocation(name, items)
	if err != nil {
		t.Fatal(err)
	}
	msg := append([]byte{}, st...)
	for _, c := range cosigners {
		blob, err := signSSHSig(c, nsRevocation, st)
		if err != nil {
			t.Fatal(err)
		}
		msg = append(msg, []byte(cosignPrefix+base64.StdEncoding.EncodeToString(blob)+"\n")...)
	}
	raw, err := fabricatedTag(signer, name, testCommit, msg)
	if err != nil {
		t.Fatal(err)
	}
	// A revocation tag names a commit like any annotated tag; its header is read by hasHeader.
	obj, err := parseTagObject(raw)
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// TestRevocationThreshold: a revocation, of a tag or of a key, is followed under the threshold of a
// release (finding C3 of the review of 2026-11-08): one key at the launch (R187), its count of keys
// held for the day it rises.
func TestRevocationThreshold(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	cases := []struct {
		name   string
		obj    *tagObject
		rev    revocationSet
		want   string
		nKeys  int
		revKey string
	}{
		{"a tag, by one key", fabricatedRevocationTag(t, "revoke-1", []string{"tag:v1.1.0"}, f.a.Priv), none, "", 1, ""},
		{"a key, by another one key", fabricatedRevocationTag(t, "revoke-1", []string{"key:" + f.b.FP}, f.a.Priv), none, "", 1, ""},
		{"a key, by the same key twice", fabricatedRevocationTag(t, "revoke-1", []string{"key:" + f.b.FP}, f.a.Priv, f.a.Priv), none, "", 1, ""},
		{"a tag, by two keys", fabricatedRevocationTag(t, "revoke-1", []string{"tag:v1.1.0"}, f.a.Priv, f.b.Priv), none, "", 2, ""},
		{"a key, by two keys", fabricatedRevocationTag(t, "revoke-1", []string{"key:" + f.c.FP}, f.a.Priv, f.b.Priv), none, "", 2, ""},
		{"by two keys, one revoked before", fabricatedRevocationTag(t, "revoke-2", []string{"tag:v1.1.0"}, f.a.Priv, f.b.Priv), revoked(f.b.FP), "", 1, ""},
		{"by one key, revoked before", fabricatedRevocationTag(t, "revoke-2", []string{"tag:v1.1.0"}, f.a.Priv, f.a.Priv), revoked(f.a.FP), "threshold", 0, ""},
		{"a cosigner outside the file", fabricatedRevocationTag(t, "revoke-1", []string{"tag:v1.1.0"}, f.a.Priv, f.outside.Priv), none, "cosign", 0, ""},
		{"unsigned", fabricatedRevocationTag(t, "revoke-1", []string{"tag:v1.1.0"}, nil, f.a.Priv, f.b.Priv), none, "sig-format", 0, ""},
	}
	for _, c := range cases {
		_, keys, ref := revocationTrust(c.obj, "revoke-1", f.set, c.rev)
		got := ""
		if ref != nil {
			got = ref.Key
		}
		if strings.HasSuffix(c.name, "revoked before") {
			_, keys, ref = revocationTrust(c.obj, "revoke-2", f.set, c.rev)
			got = ""
			if ref != nil {
				got = ref.Key
			}
		}
		if got != c.want || (c.want == "" || c.want == "threshold") && len(keys) != c.nKeys {
			t.Errorf("%s: %q with %d keys, want %q with %d", c.name, got, len(keys), c.want, c.nKeys)
		}
	}
	// A cosignature of a release statement is not a cosignature of a revocation (namespaces of their own).
	st, _ := formatRevocation("revoke-1", []string{"tag:v1.1.0"})
	blob, _ := signSSHSig(f.b.Priv, nsStatement, st)
	raw, _ := fabricatedTag(f.a.Priv, "revoke-1", testCommit, append(append([]byte{}, st...), []byte(cosignPrefix+base64.StdEncoding.EncodeToString(blob)+"\n")...))
	obj, _ := parseTagObject(raw)
	if _, _, ref := revocationTrust(obj, "revoke-1", f.set, none); ref == nil || ref.Key != "cosign" {
		t.Errorf("a revocation cosigned under the statement namespace: %v, want cosign", ref)
	}
}

func revoked(fps ...string) revocationSet {
	r := newRevocationSet()
	for _, fp := range fps {
		r.Keys[fp] = true
	}
	return r
}

func TestRevocationFormat(t *testing.T) {
	good := "dendra-revocation: 1\nname: revoke-3\ntag: v1.1.0\nkey: SHA256:" + strings.Repeat("A", 43) + "\n"
	r, err := parseRevocation([]byte(good + "cosign: " + base64.StdEncoding.EncodeToString([]byte("x")) + "\n\nnotes\n"))
	if err != nil || r.Name != "revoke-3" || len(r.Tags) != 1 || len(r.Keys) != 1 || len(r.Cosigns) != 1 || string(r.Bytes) != good {
		t.Fatalf("a good revocation: %v %+v", err, r)
	}
	for _, s := range []string{
		"dendra-revocation: 1\nname: revoke-1\n",
		"dendra-revocation: 1\nname: revoke-1\ntag: main\n",
		"revocation\nname: revoke-1\ntag: v1.0.0\n",
		"dendra-revocation: 1\nname: revoke-1\ntag: v1.0.0\nother\n",
		"dendra-revocation: 1\nname: revoke-1\ntag: v1.0.0\ncosign: ***\n",
		"dendra-revocation: 1\r\nname: revoke-1\ntag: v1.0.0\n",
		// The name line (suite s11): absent, out of place, or not a revocation tag name.
		"dendra-revocation: 1\ntag: v1.0.0\n",
		"dendra-revocation: 1\ntag: v1.0.0\nname: revoke-1\n",
		"dendra-revocation: 1\nname: v1.0.0\ntag: v1.0.0\n",
		"dendra-revocation: 1\nname: revoke-01\ntag: v1.0.0\n",
		"dendra-revocation: 1\nname:revoke-1\ntag: v1.0.0\n",
	} {
		if _, err := parseRevocation([]byte(s)); err == nil {
			t.Errorf("revocation %q accepted", s)
		}
	}
	if _, err := formatRevocation("revoke-1", nil); err == nil {
		t.Error("an empty revocation was formatted")
	}
	if _, err := formatRevocation("revoke-1", []string{"tag:main"}); err == nil {
		t.Error("a revocation of a branch name was formatted")
	}
	if _, err := formatRevocation("v1.0.0", []string{"tag:v1.0.0"}); err == nil {
		t.Error("a revocation named by a release tag was formatted")
	}
}

// TestRevocationNamesItsTag: the statement of a revocation names the tag it was cosigned for, so that its
// cosignatures, published again under another revoke-<n> by one key, are not followed (suite s11, N7).
func TestRevocationNamesItsTag(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	st, err := formatRevocation("revoke-1", []string{"tag:v1.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	msg := append([]byte{}, st...)
	for _, c := range []ed25519.PrivateKey{f.a.Priv, f.b.Priv} {
		blob, _ := signSSHSig(c, nsRevocation, st)
		msg = append(msg, []byte(cosignPrefix+base64.StdEncoding.EncodeToString(blob)+"\n")...)
	}
	for _, c := range []struct {
		tag, want string
	}{{"revoke-1", ""}, {"revoke-2", "revocation"}} {
		raw, err := fabricatedTag(f.b.Priv, c.tag, testCommit, msg)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := parseTagObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if _, _, ref := revocationTrust(obj, c.tag, f.set, none); ref != nil {
			got = ref.Key
		}
		if got != c.want {
			t.Errorf("the statement of revoke-1 under %s: %q, want %q", c.tag, got, c.want)
		}
	}
}
