package main

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// gitRaw is the exact output of a git command (no trimming: a tag object is read byte for byte).
func gitRaw(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := c.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// TestTagSignatureAgainstGit: tags signed by git itself, and objects altered by hand, verify here exactly
// when git verify-tag accepts them (gpg.program pointed at /bin/false, the clone's signers file).
func TestTagSignatureAgainstGit(t *testing.T) {
	needTools(t, "git", "ssh-keygen")
	dir := t.TempDir()
	repo := filepath.Join(dir, "r")
	mustRun(t, dir, "git", "init", "-q", repo)
	mustRun(t, repo, "git", "commit", "-q", "--allow-empty", "-m", "c")
	commit := mustRun(t, repo, "git", "rev-parse", "HEAD")
	a := newTestKey(t, dir, "a")
	b := newTestKey(t, dir, "b")
	outsider := newTestKey(t, dir, "z")
	signersFile := filepath.Join(dir, "signers")
	both := signersLine("releases@x", "git,dendra-release-statement,dendra-revocation", a) + "\n" + signersLine("backup@x", "git,dendra-release-statement,dendra-revocation", b) + "\n"
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(signersFile, both)
	sign := func(name string, k testKey, msg []byte) {
		mf := filepath.Join(dir, "msg-"+name)
		if err := os.WriteFile(mf, msg, 0o644); err != nil {
			t.Fatal(err)
		}
		mustRun(t, repo, "git", "-c", "gpg.format=ssh", "-c", "user.signingkey="+k.File, "tag", "-s", "-F", mf, "--cleanup=verbatim", name)
	}
	plant := func(name string, raw []byte) {
		c := exec.Command("git", "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
		c.Dir = repo
		c.Stdin = bytes.NewReader(raw)
		out, err := c.Output()
		if err != nil {
			t.Fatalf("hash-object: %v", err)
		}
		mustRun(t, repo, "git", "update-ref", "refs/tags/"+name, strings.TrimSpace(string(out)))
	}
	msg, err := fabricatedMessage("v1.0.0", commit, 2, 16, false, b.Priv)
	if err != nil {
		t.Fatal(err)
	}
	sign("v1.0.0", a, msg)
	sign("v1.0.1", outsider, msg)
	sign("v1.0.2", b, []byte("a plain message\n"))
	good := gitRaw(t, repo, "cat-file", "tag", "refs/tags/v1.0.0")
	plant("v1.0.3", bytes.Replace(good, []byte("urgency: normal"), []byte("urgency: urgent"), 1))
	plant("v1.0.4", bytes.Replace(good, []byte(armorBegin), []byte(armorDashes+"BEGIN PGP SIGNATURE"+armorDashes), 1))
	unsigned, _ := fabricatedTag(nil, "v1.0.5", commit, []byte("unsigned\n"))
	plant("v1.0.5", unsigned)
	fabricated, _ := fabricatedTag(a.Priv, "v1.0.6", commit, msg)
	plant("v1.0.6", fabricated)
	// A message that itself holds a signature line: git signs up to the last block, and so does this
	// reader; a reader that stopped at the first would verify another payload.
	decoy, _ := fabricatedTag(nil, "v1.0.7", commit, []byte("notes\n"+armorBegin+"\nnot a signature\n"+armorEnd+"\n"))
	decoyBlob, _ := signSSHSig(a.Priv, nsGit, decoy)
	plant("v1.0.7", append(decoy, armorSSHSig(decoyBlob)...))

	gitSays := func(name, file string) bool {
		_, err := run(t, repo, nil, "git", "-c", "gpg.program=/bin/false", "-c", "gpg.ssh.allowedSignersFile="+file, "verify-tag", "refs/tags/"+name)
		return err == nil
	}
	hereSays := func(name, file string) bool {
		raw := gitRaw(t, repo, "cat-file", "tag", "refs/tags/"+name)
		obj, err := parseTagObject(raw)
		if err != nil {
			return false
		}
		sb, _ := os.ReadFile(file)
		set, err := parseSigners(sb)
		if err != nil {
			return false
		}
		_, ref := tagSignature(obj, name, set)
		return ref == nil
	}
	onlyRelease := filepath.Join(dir, "only-release")
	write(onlyRelease, signersLine("releases@x", "dendra-release", a)+"\n")
	cases := []struct {
		tag, file string
		want      bool
	}{
		{"v1.0.0", signersFile, true},  // signed by git, statement and a cosign line in the message
		{"v1.0.1", signersFile, false}, // a key the file does not name
		{"v1.0.2", signersFile, true},  // the second key, a plain message
		{"v1.0.3", signersFile, false}, // one byte of the message changed under the signature
		{"v1.0.4", signersFile, false}, // a gpg block
		{"v1.0.5", signersFile, false}, // no signature
		{"v1.0.6", signersFile, true},  // made in memory here, read by git
		{"v1.0.7", signersFile, true},  // a signature line inside the message, the real block last
		{"v1.0.0", onlyRelease, false}, // the key is not permitted under the namespace git
	}
	for _, c := range cases {
		g, h := gitSays(c.tag, c.file), hereSays(c.tag, c.file)
		if g != c.want || h != c.want {
			t.Errorf("%s with %s: git %v, here %v, want %v", c.tag, filepath.Base(c.file), g, h, c.want)
		}
	}
	// git's own tag: its statement and cosignature are read here.
	obj, _ := parseTagObject(good)
	set, _ := parseSigners([]byte(both))
	signer, ref := tagSignature(obj, "v1.0.0", set)
	if ref != nil {
		t.Fatal(ref)
	}
	tr, ref := trustOf(obj, "v1.0.0", commit, 2, 16, set, signer, newRevocationSet())
	if ref != nil || len(tr.Keys) != 2 {
		t.Fatalf("git's tag with one cosignature: %v %v", tr, ref)
	}
}

type fixture struct {
	t                *testing.T
	a, b, c, outside testKey
	set              *signerSet
}

func newFixture(t *testing.T) *fixture {
	dir := t.TempDir()
	f := &fixture{t: t, a: newTestKey(t, dir, "a"), b: newTestKey(t, dir, "b"), c: newTestKey(t, dir, "c"), outside: newTestKey(t, dir, "z")}
	set, err := parseSigners([]byte(signersLine("p", "git,dendra-release-statement,dendra-revocation", f.a) + "\n" + signersLine("q", "git,dendra-release-statement,dendra-revocation", f.b) + "\n" + signersLine("r", "git,dendra-release-statement,dendra-revocation", f.c) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	f.set = set
	return f
}

// verdict runs the two gates on a fabricated tag and answers the refusal key, or "" when it passes.
func (f *fixture) verdict(signer ed25519.PrivateKey, msg []byte, rev revocationSet) (string, *trust) {
	raw, err := fabricatedTag(signer, "v1.2.3", testCommit, msg)
	if err != nil {
		f.t.Fatal(err)
	}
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

func TestThreshold(t *testing.T) {
	f := newFixture(t)
	none := newRevocationSet()
	msg := func(cos ...ed25519.PrivateKey) []byte {
		m, err := fabricatedMessage("v1.2.3", testCommit, 5, 16, false, cos...)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// One signature of an installed key is the threshold (R187); the same key twice is still one key.
	if k, tr := f.verdict(f.a.Priv, msg(), none); k != "" || len(tr.Keys) != 1 {
		t.Errorf("one signature: %q, want accepted with one key", k)
	}
	if k, tr := f.verdict(f.a.Priv, msg(f.a.Priv), none); k != "" || len(tr.Keys) != 1 {
		t.Errorf("the same key twice: %q, want accepted with one key", k)
	}
	if k, tr := f.verdict(f.a.Priv, msg(f.b.Priv), none); k != "" || len(tr.Keys) != 2 {
		t.Errorf("two keys: %q", k)
	}
	if k, _ := f.verdict(f.a.Priv, msg(f.outside.Priv), none); k != "cosign" {
		t.Errorf("a cosigner outside the file: %q, want cosign", k)
	}
	revB := newRevocationSet()
	revB.Keys[f.b.FP] = true
	if k, tr := f.verdict(f.a.Priv, msg(f.b.Priv), revB); k != "" || len(tr.Keys) != 1 || tr.Keys[0] != f.a.FP {
		t.Errorf("a revoked cosigner counted: %q", k)
	}
	if k, _ := f.verdict(f.a.Priv, msg(f.b.Priv, f.c.Priv), revB); k != "" {
		t.Errorf("two unrevoked keys out of three: %q", k)
	}
	revT := newRevocationSet()
	revT.Tags["v1.2.3"] = true
	if k, _ := f.verdict(f.a.Priv, msg(f.b.Priv), revT); k != "revoked-tag" {
		t.Errorf("a revoked tag: %q", k)
	}
	// A cosignature over another statement (the commit changed) does not count.
	other, _ := fabricatedMessage("v1.2.3", strings.Repeat("f", 40), 5, 16, false, f.b.Priv)
	cos := other[bytes.Index(other, []byte(cosignPrefix)):]
	if k, _ := f.verdict(f.a.Priv, append(append([]byte{}, msg()...), cos...), none); k != "cosign" {
		t.Errorf("a cosignature of another statement: %q", k)
	}
	// The statement must name the tag, its commit and the tree's gates.
	for name, m := range map[string][]byte{
		"other tag":    mustMsg(t, "v1.2.4", testCommit, 5, 16, f.b.Priv),
		"other commit": mustMsg(t, "v1.2.3", strings.Repeat("e", 40), 5, 16, f.b.Priv),
		"other kit":    mustMsg(t, "v1.2.3", testCommit, 6, 16, f.b.Priv),
		"other epoch":  mustMsg(t, "v1.2.3", testCommit, 5, 17, f.b.Priv),
		"no statement": []byte("release notes\n"),
	} {
		if k, _ := f.verdict(f.a.Priv, m, none); k != "statement" {
			t.Errorf("%s: %q, want statement", name, k)
		}
	}
	// A clone whose file names one key applies a release that key signs (the launch, R187).
	one, _ := parseSigners([]byte(signersLine("p", "git,dendra-release-statement,dendra-revocation", f.a)))
	f.set = one
	if k, _ := f.verdict(f.a.Priv, msg(), none); k != "" {
		t.Errorf("a one-key file: %q", k)
	}
}

// TestCosignNamespace: a cosignature counts only for a key the file permits under dendra-release-statement,
// the namespace of release statements alone: a key named for the checksum lists (dendra-release) or for
// revocations does not cosign a release.
func TestCosignNamespace(t *testing.T) {
	f := newFixture(t)
	set, err := parseSigners([]byte(signersLine("p", "git,dendra-release-statement,dendra-revocation", f.a) + "\n" + signersLine("q", "git", f.b) + "\n" +
		signersLine("r", "dendra-release-statement", f.c) + "\n" + signersLine("s", "dendra-release,dendra-revocation", f.outside) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	f.set = set
	none := newRevocationSet()
	if k, _ := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.b.Priv), none); k != "cosign" {
		t.Errorf("a cosigner permitted under git only: %q, want cosign", k)
	}
	if k, _ := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.outside.Priv), none); k != "cosign" {
		t.Errorf("a cosigner permitted under dendra-release and dendra-revocation only: %q, want cosign", k)
	}
	if k, _ := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.c.Priv), none); k != "" {
		t.Errorf("a cosigner permitted under dendra-release-statement: %q", k)
	}
	if k, _ := f.verdict(f.c.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.a.Priv), none); k != "sig-verify" {
		t.Errorf("a tag signed by a key not permitted under git: %q, want sig-verify", k)
	}
}

// TestSignatureKinds: the kind of the last block is the first gate, with its own cause (tag_sig_format).
func TestSignatureKinds(t *testing.T) {
	f := newFixture(t)
	for kind, msg := range map[string]string{
		"none":  "notes\n",
		"other": "notes\n" + armorDashes + strings.ToUpper("begin foo") + armorDashes + "\n",
		"pgp":   "notes\n" + armorDashes + "BEGIN PGP SIGNATURE" + armorDashes + "\nx\n",
	} {
		raw, _ := fabricatedTag(nil, "v1.2.3", testCommit, []byte(msg))
		obj, err := parseTagObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		if obj.SigKind != kind {
			t.Errorf("%s read as %s", kind, obj.SigKind)
		}
		if _, ref := tagSignature(obj, "v1.2.3", f.set); ref == nil || ref.Key != "sig-format" {
			t.Errorf("%s: %v, want sig-format", kind, ref)
		}
	}
}

// TestRevokedTagSigner: the key of the tag's own signature, once revoked, no longer counts: the cosigner
// alone vouches, and without one the tag is under the threshold (threshold_test.go).
func TestRevokedTagSigner(t *testing.T) {
	f := newFixture(t)
	rev := newRevocationSet()
	rev.Keys[f.a.FP] = true
	if k, tr := f.verdict(f.a.Priv, mustMsg(t, "v1.2.3", testCommit, 5, 16, f.b.Priv), rev); k != "" || len(tr.Keys) != 1 || tr.Keys[0] != f.b.FP {
		t.Errorf("a revoked tag signer counted: %q", k)
	}
}

// TestOneKeyFileApplies: a clone whose file names one key applies a release that key signs, and is not
// told otherwise (the launch, R187).
func TestOneKeyFileApplies(t *testing.T) {
	f := newFixture(t)
	f.set, _ = parseSigners([]byte(signersLine("p", "git,dendra-release-statement,dendra-revocation", f.a)))
	raw, _ := fabricatedTag(f.a.Priv, "v1.2.3", testCommit, mustMsg(t, "v1.2.3", testCommit, 5, 16))
	obj, _ := parseTagObject(raw)
	k, _ := tagSignature(obj, "v1.2.3", f.set)
	_, ref := trustOf(obj, "v1.2.3", testCommit, 5, 16, f.set, k, newRevocationSet())
	if ref != nil {
		t.Fatalf("a one-key file: %v", ref)
	}
}

func mustMsg(t *testing.T, tag, commit string, kit, epoch int64, cos ...ed25519.PrivateKey) []byte {
	m, err := fabricatedMessage(tag, commit, kit, epoch, false, cos...)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStatementStrict(t *testing.T) {
	base := string(formatStatement("v1.0.0", testCommit, 1, 16, true))
	if st, err := parseStatement([]byte(base + "\nnotes\n")); err != nil || !st.Urgent {
		t.Fatalf("a good statement: %v", err)
	}
	for name, s := range map[string]string{
		"leading zero":  strings.Replace(base, "kit_version: 1", "kit_version: 01", 1),
		"urgency other": strings.Replace(base, "urgent", "soon", 1),
		"text after":    base + "notes\n",
		"carriage ret":  strings.Replace(base, "\n", "\r\n", 1),
		"no last line":  strings.TrimSuffix(base, "\n"),
		"bad cosign":    base + "cosign: ***\n",
		"other version": strings.Replace(base, "statement: 1", "statement: 2", 1),
		"order changed": strings.Replace(base, "tag: v1.0.0\ncommit: "+testCommit, "commit: "+testCommit+"\ntag: v1.0.0", 1),
	} {
		if _, err := parseStatement([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseRevocation([]byte("dendra-revocation: 1\nname: revoke-1\ntag: v1.0.0\nkey: SHA256:" + strings.Repeat("A", 43) + "\n")); err != nil {
		t.Errorf("a good revocation: %v", err)
	}
	for _, s := range []string{"dendra-revocation: 1\n", "dendra-revocation: 1\ntag: main\n", "revocation\ntag: v1.0.0\n"} {
		if _, err := parseRevocation([]byte(s)); err == nil {
			t.Errorf("revocation %q accepted", s)
		}
	}
}

func TestUrgencyNeverWithRotation(t *testing.T) {
	st := &statement{Urgent: true}
	if !effectiveUrgency(st, &rotation{}) {
		t.Error("an urgent release with the same signers is not urgent")
	}
	if effectiveUrgency(st, &rotation{Kind: "addition"}) || effectiveUrgency(st, &rotation{Kind: "removal"}) {
		t.Error("an urgent release that rotates the signers stays urgent")
	}
}
