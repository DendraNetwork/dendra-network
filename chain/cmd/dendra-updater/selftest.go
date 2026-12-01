package main

// dendra-updater selftest: the verifier proves itself on vectors made in memory with throwaway keys, and
// the kit is read. It runs when the service starts and before a new binary replaces the running one. A
// vector is a release this tool must accept or must refuse with a named rule; a verifier that accepts one
// it must refuse, or refuses the good one, is not ready, and the service does not run on it.

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

type vector struct {
	Name string
	Want string // "" accepted, or the refusal key
	Got  string
}

// vectorCheck evaluates one release made in memory: its tag object, the clone's signers file, the
// revocations, the gates of the clone and of the release. It answers "" when the release would be
// applied as an update, or the rule that stops it.
type vectorCheck func(raw []byte, name, commit string, signersFile []byte, rev revocationSet, kitNow, epochNow, kit, epoch int64) string

// checkVector is the real chain of gates: the strict signers reader, the kind and the signature of the
// tag, the statement and the threshold, then the epoch and kit gate.
func checkVector(raw []byte, name, commit string, signersFile []byte, rev revocationSet, kitNow, epochNow, kit, epoch int64) string {
	set, err := parseSigners(signersFile)
	if err != nil {
		return "signers-strict"
	}
	obj, err := parseTagObject(raw)
	if err != nil || !obj.namesItself(name) {
		return "header"
	}
	signer, ref := tagSignature(obj, name, set)
	if ref != nil {
		return ref.Key
	}
	if _, ref := trustOf(obj, name, commit, kit, epoch, set, signer, rev); ref != nil {
		return ref.Key
	}
	switch c := gateClass(kitNow, epochNow, fmt.Sprint(epochNow), kit, epoch, fmt.Sprint(epoch)); c {
	case "update":
		return ""
	default:
		return c
	}
}

// ecdsaSigned is an SSH signature blob made with an ecdsa key: a key type this tool never verifies.
func ecdsaSigned(msg []byte) ([]byte, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(k)
	if err != nil {
		return nil, err
	}
	digest, _ := sshsigHash("sha512", msg)
	sig, err := signer.Sign(rand.Reader, sshsigSignedData(nsStatement, "sha512", digest))
	if err != nil {
		return nil, err
	}
	b := []byte(sshsigMagic)
	b = append(b, 0, 0, 0, 1)
	b = appendSSHString(b, signer.PublicKey().Marshal())
	b = appendSSHString(b, []byte(nsStatement))
	b = appendSSHString(b, nil)
	b = appendSSHString(b, []byte("sha512"))
	b = appendSSHString(b, ssh.Marshal(sig))
	return b, nil
}

// selfVectors builds the vectors and runs check on each.
func selfVectors(check vectorCheck) ([]vector, error) {
	keys := make([]ed25519.PrivateKey, 2)
	lines := make([]string, 2)
	for i := range keys {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		keys[i] = priv
		pub, _ := ssh.NewPublicKey(priv.Public())
		lines[i] = fmt.Sprintf("k%d@selftest namespaces=\"git,dendra-release-statement,dendra-revocation\" %s", i, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))))
	}
	signers := []byte(lines[0] + "\n" + lines[1] + "\n")
	const name, commit = "v1.2.3", "0123456789abcdef0123456789abcdef01234567"
	none := newRevocationSet()
	build := func(tag string, kit, epoch int64, cosign bool, signer ed25519.PrivateKey) []byte {
		var cos []ed25519.PrivateKey
		if cosign {
			cos = append(cos, keys[1])
		}
		msg, err := fabricatedMessage(tag, commit, kit, epoch, false, cos...)
		if err != nil {
			return nil
		}
		raw, err := fabricatedTag(signer, tag, commit, msg)
		if err != nil {
			return nil
		}
		return raw
	}
	good := build(name, 5, 16, true, keys[0])
	tampered := []byte(strings.Replace(string(good), "kit_version: 5", "kit_version: 6", 1))
	st := formatStatement(name, commit, 5, 16, false)
	eblob, err := ecdsaSigned(st)
	if err != nil {
		return nil, err
	}
	ecdsaTag, _ := fabricatedTag(keys[0], name, commit, append(append([]byte{}, st...), []byte(cosignPrefix+base64.StdEncoding.EncodeToString(eblob)+"\n")...))
	revoked := newRevocationSet()
	revoked.Tags[name] = true
	optionFile := []byte(strings.Replace(lines[0], "namespaces=", "cert-authority,namespaces=", 1) + "\n" + lines[1] + "\n")
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	epub, err := ssh.NewPublicKey(&ek.PublicKey)
	if err != nil {
		return nil, err
	}
	ecdsaFile := []byte(string(signers) + "k2@selftest " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(epub))) + "\n")
	vs := []vector{
		{Name: "two signatures of distinct keys", Want: ""},
		{Name: "one signature", Want: ""},
		{Name: "a tag signed by a key outside the file", Want: "sig-verify"},
		{Name: "a byte changed under the signatures", Want: "sig-verify"},
		{Name: "a cosignature made with an ecdsa key", Want: "cosign"},
		{Name: "a signers line with an option other than namespaces=", Want: "signers-strict"},
		{Name: "a revoked tag", Want: "revoked-tag"},
		{Name: "a release of a higher epoch", Want: "stage"},
		{Name: "a signers file that names an ecdsa key", Want: "signers-strict"},
		{Name: "a tag signed only by a revoked key", Want: "threshold"},
	}
	vs[0].Got = check(good, name, commit, signers, none, 4, 16, 5, 16)
	vs[1].Got = check(build(name, 5, 16, false, keys[0]), name, commit, signers, none, 4, 16, 5, 16)
	_, outside, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	vs[2].Got = check(build(name, 5, 16, false, outside), name, commit, signers, none, 4, 16, 5, 16)
	vs[3].Got = check(tampered, name, commit, signers, none, 4, 16, 6, 16)
	vs[4].Got = check(ecdsaTag, name, commit, signers, none, 4, 16, 5, 16)
	vs[5].Got = check(good, name, commit, optionFile, none, 4, 16, 5, 16)
	vs[6].Got = check(good, name, commit, signers, revoked, 4, 16, 5, 16)
	vs[7].Got = check(build(name, 5, 17, true, keys[0]), name, commit, signers, none, 4, 16, 5, 17)
	vs[8].Got = check(good, name, commit, ecdsaFile, none, 4, 16, 5, 16)
	// The threshold itself: a key revoked before counts for nothing, so its signature alone is short of it.
	pub0, _ := ssh.NewPublicKey(keys[0].Public())
	revokedKey := newRevocationSet()
	revokedKey.Keys[ssh.FingerprintSHA256(pub0)] = true
	vs[9].Got = check(build(name, 5, 16, false, keys[0]), name, commit, signers, revokedKey, 4, 16, 5, 16)
	// A revocation of the other key, signed by one key alone: followed at the launch's threshold of one
	// (trust.go::minSigners), the brake of the key's holder.
	set, _ := parseSigners(signers)
	pub1, _ := ssh.NewPublicKey(keys[1].Public())
	rst, _ := formatRevocation("revoke-1", []string{"key:" + ssh.FingerprintSHA256(pub1)})
	rraw, err := fabricatedTag(keys[0], "revoke-1", commit, rst)
	if err != nil {
		return nil, err
	}
	rv := vector{Name: "a revocation signed by one key", Want: "", Got: "header"}
	// The same revocation, its signer revoked before: no key left to count, refused at the threshold.
	rr := vector{Name: "a revocation signed by a revoked key", Want: "threshold", Got: "header"}
	if robj, err := parseTagObject(rraw); err == nil && set != nil {
		rv.Got, rr.Got = "", ""
		if _, _, ref := revocationTrust(robj, "revoke-1", set, none); ref != nil {
			rv.Got = ref.Key
		}
		if _, _, ref := revocationTrust(robj, "revoke-1", set, revokedKey); ref != nil {
			rr.Got = ref.Key
		}
	}
	return append(vs, rv, rr), nil
}

// selftest answers 0 ready, 2 refused (a vector or the kit), 3 not measured.
func selftest(w io.Writer, k *kit, check vectorCheck) int {
	vs, err := selfVectors(check)
	if err != nil {
		fmt.Fprintf(w, "selftest: not measured: the vectors could not be made: %v\n", err)
		return codeUnmeasured
	}
	bad := 0
	for _, v := range vs {
		mark := "ok  "
		if v.Got != v.Want {
			mark = "FAIL"
			bad++
		}
		want := v.Want
		if want == "" {
			want = "accepted"
		}
		got := v.Got
		if got == "" {
			got = "accepted"
		}
		fmt.Fprintf(w, "%s vector %-55s want %-16s got %s\n", mark, v.Name, want, got)
	}
	if bad > 0 {
		fmt.Fprintf(w, "selftest: refused: %d vector(s) answered wrongly; this binary does not run the service\n", bad)
		return codeRefused
	}
	if k == nil {
		fmt.Fprintln(w, "selftest: ready (vectors only: no kit named)")
		return codeOK
	}
	code := codeOK
	note := func(c int, s string) {
		fmt.Fprintln(w, s)
		if c > code {
			code = c
		}
	}
	if !have("git") {
		note(codeUnmeasured, "selftest: git is not installed")
	}
	if !have("docker") {
		fmt.Fprintln(w, "selftest: note: docker is not on this host (the miner's heartbeat will read as unmeasured)")
	}
	if _, err := os.Stat(k.env()); err != nil {
		note(codeRefused, "selftest: no kit here ("+k.env()+")")
	}
	if b, err := os.ReadFile(k.Repo + "/docker/RELEASE_SIGNERS"); err != nil {
		note(codeRefused, "selftest: docker/RELEASE_SIGNERS is not readable in the clone")
	} else if set, err := parseSigners(b); err != nil {
		note(codeRefused, "selftest: docker/RELEASE_SIGNERS is not a file this tool verifies with: "+err.Error())
	} else if set.distinctSigners() < minSigners {
		fmt.Fprintf(w, "selftest: note: docker/RELEASE_SIGNERS names %d key(s): no release applies by itself until it names %d\n", set.distinctSigners(), minSigners)
	}
	if err := os.MkdirAll(k.own(), 0o755); err != nil {
		note(codeRefused, "selftest: "+k.own()+" cannot be made")
	} else if f, err := os.CreateTemp(k.own(), ".selftest-*"); err != nil {
		note(codeRefused, "selftest: "+k.own()+" is not writable")
	} else {
		f.Close()
		os.Remove(f.Name())
	}
	switch code {
	case codeOK:
		fmt.Fprintln(w, "selftest: ready")
	case codeRefused:
		fmt.Fprintln(w, "selftest: refused")
	default:
		fmt.Fprintln(w, "selftest: not measured")
	}
	return code
}
