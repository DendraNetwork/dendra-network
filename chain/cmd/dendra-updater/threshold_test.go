package main

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"
)

// The threshold of the launch (R187, G121): one valid signature of a key named in the installed
// docker/RELEASE_SIGNERS applies a release. The file is the running clone's, never the one the release
// ships (installed_signers_test.go holds that), and the count is a constant of the code, never read from a
// file: a file of three keys still asks for one.

// verdictRaw runs the two gates on a tag object already made, under the fixture's installed file.
func (f *fixture) verdictRaw(raw []byte, rev revocationSet) (string, *trust) {
	obj, err := parseTagObject(raw)
	if err != nil {
		f.t.Fatal(err)
	}
	k, ref := tagSignature(obj, "v1.2.3", f.set)
	if ref != nil {
		return ref.Key, nil
	}
	tr, ref := trustOf(obj, "v1.2.3", testCommit, 5, 16, f.set, k, rev)
	if ref != nil {
		return ref.Key, tr
	}
	return "", tr
}

func keysOf(tr *trust) []string {
	if tr == nil {
		return nil
	}
	return tr.Keys
}

func TestThresholdIsOne(t *testing.T) {
	if minSigners != 1 {
		t.Fatalf("minSigners is %d: the launch applies a release under one signature of an installed key (R187)", minSigners)
	}
}

// TestOneInstalledSignaturePasses: the tag signed by any one key of the installed file, no cosignature.
func TestOneInstalledSignaturePasses(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	for name, k := range map[string]testKey{"a": f.a, "b": f.b, "c": f.c} {
		got, tr := f.verdict(k.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16), none)
		if got != "" || len(keysOf(tr)) != 1 || keysOf(tr)[0] != k.FP {
			t.Errorf("one signature of the installed key %s, in a file of three: %q with keys %v, want accepted with %s", name, got, keysOf(tr), k.FP)
		}
	}
	// The file of the launch: one key, under the namespaces docker/RELEASE_SIGNERS gives it.
	one, err := parseSigners([]byte(signersLine("releases@dendranetwork.com", "git,dendra-release", f.a) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	f.set = one
	if got, tr := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16), none); got != "" || len(keysOf(tr)) != 1 {
		t.Errorf("one signature under the launch's one-key file: %q with keys %v, want accepted", got, keysOf(tr))
	}
}

// TestNoValidSignatureRefused: no signature block, or a signature whose key is revoked and no other.
func TestNoValidSignatureRefused(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	raw, err := fabricatedTag(nil, "v1.2.3", testCommit, mustMsg(t, "v1.2.3", testCommit, 5, 16))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f.verdictRaw(raw, none); got != "sig-format" {
		t.Errorf("a tag with no signature: %q, want sig-format", got)
	}
	revA := revoked(f.a.FP)
	for name, m := range map[string][]byte{
		"alone":                    mustMsg(t, "v1.2.3", testCommit, 5, 16),
		"cosigned by itself":       mustMsg(t, "v1.2.3", testCommit, 5, 16, f.a.Priv),
		"cosigned by itself twice": mustMsg(t, "v1.2.3", testCommit, 5, 16, f.a.Priv, f.a.Priv),
	} {
		if got, tr := f.verdict(f.a.Priv, m, revA); got != "threshold" || len(keysOf(tr)) != 0 {
			t.Errorf("a revoked key %s: %q with keys %v, want threshold with none", name, got, keysOf(tr))
		}
	}
}

// TestSignatureOutsideInstalledFileRefused: a key the installed file does not name signs nothing, as the
// tag's signer or as a cosigner, and a cosignature of an installed key does not carry an outside signer.
func TestSignatureOutsideInstalledFileRefused(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	if got, _ := f.verdict(f.outside.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16), none); got != "sig-verify" {
		t.Errorf("a tag signed by a key outside the installed file: %q, want sig-verify", got)
	}
	if got, _ := f.verdict(f.outside.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.a.Priv), none); got != "sig-verify" {
		t.Errorf("an outside signer, cosigned by an installed key: %q, want sig-verify", got)
	}
	if got, _ := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.outside.Priv), none); got != "cosign" {
		t.Errorf("an installed signer, cosigned by an outside key: %q, want cosign", got)
	}
}

// TestSignatureOverOtherBytesRefused: a signature valid for other bytes (another tag object, the same one
// with a byte changed, another statement) counts for nothing, and its tag is refused, not passed on the
// strength of another signature.
func TestSignatureOverOtherBytesRefused(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	m5 := mustMsg(t, "v1.2.3", testCommit, 5, 16)
	signed5, err := fabricatedTag(f.a.Priv, "v1.2.3", testCommit, m5)
	if err != nil {
		t.Fatal(err)
	}
	bare5, _ := fabricatedTag(nil, "v1.2.3", testCommit, m5)
	bare6, _ := fabricatedTag(nil, "v1.2.3", testCommit, mustMsg(t, "v1.2.3", testCommit, 6, 16))
	block := signed5[len(bare5):]
	if !bytes.HasPrefix(signed5, bare5) || len(block) == 0 {
		t.Fatal("the signature block of the fabricated tag could not be cut")
	}
	if got, _ := f.verdictRaw(append(append([]byte{}, bare6...), block...), none); got != "sig-verify" {
		t.Errorf("the signature of another tag object, carried over: %q, want sig-verify", got)
	}
	changed := []byte(strings.Replace(string(signed5), "kit_version: 5", "kit_version: 6", 1))
	if bytes.Equal(changed, signed5) {
		t.Fatal("the statement line to change was not found")
	}
	if got, _ := f.verdictRaw(changed, none); got != "sig-verify" {
		t.Errorf("a byte changed under the signature: %q, want sig-verify", got)
	}
	other, _ := fabricatedMessage("v1.2.3", strings.Repeat("f", 40), 5, 16, false, f.b.Priv)
	cos := other[bytes.Index(other, []byte(cosignPrefix)):]
	if got, _ := f.verdict(f.a.Priv, append(append([]byte{}, m5...), cos...), none); got != "cosign" {
		t.Errorf("a valid tag signature beside a cosignature of another statement: %q, want cosign", got)
	}
}

// TestSameKeyCountsOnce: a key that signs the tag and cosigns its statement, once or more, is one key; two
// keys are two. Under a threshold of one this changes nothing today; it holds the count for the day the
// threshold rises.
func TestSameKeyCountsOnce(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	for name, c := range map[string]struct {
		cos  []ed25519.PrivateKey
		want int
	}{
		"the signer cosigns once":           {[]ed25519.PrivateKey{f.a.Priv}, 1},
		"the signer cosigns twice":          {[]ed25519.PrivateKey{f.a.Priv, f.a.Priv}, 1},
		"another key cosigns twice":         {[]ed25519.PrivateKey{f.b.Priv, f.b.Priv}, 2},
		"two other keys, one of them twice": {[]ed25519.PrivateKey{f.b.Priv, f.c.Priv, f.b.Priv}, 3},
	} {
		got, tr := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, c.cos...), none)
		if got != "" || len(keysOf(tr)) != c.want {
			t.Errorf("%s: %q with keys %v, want accepted with %d", name, got, keysOf(tr), c.want)
		}
	}
	_, keys, ref := revocationTrust(fabricatedRevocationTag(t, "revoke-1", []string{"tag:v1.1.0"}, f.a.Priv, f.a.Priv, f.a.Priv), "revoke-1", f.set, none)
	if ref != nil || len(keys) != 1 {
		t.Errorf("a revocation signed and cosigned twice by one key: %v with keys %v, want followed with one", ref, keys)
	}
}
