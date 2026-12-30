// Package netsig signs and verifies the kit's network files (G102): the declaration of one network (its chain
// id, its node, its relay and its addresses) that the miner signs for, read from deploy/networks/<name>.conf and
// copied into the miner image under /app/networks.
//
// A network file is signed by a detached SSH signature, <name>.conf.sig, made under the namespace
// dendra-network by a key of docker/RELEASE_SIGNERS whose line allows that namespace. The text signed is not the
// file alone: it is Payload(name, content), which names the network, so that the signature of one network's file
// is never read as the signature of another's (a different file and its signature copied over mainnet.conf are
// refused). A signer signs it with ssh-keygen:
//
//	dendra-updater network payload <name>.conf | ssh-keygen -Y sign -n dendra-network -f <key> > <name>.conf.sig
//
// Two readers verify it: the miner (internal/config/config.go::LoadNetwork) with this package, and the kit
// updater (dendra-updater network verify) with its own verifier of release signatures (sshsig.go). The
// updater's bench holds the two equal, and equal to ssh-keygen -Y verify.
//
// The signers file is read strictly, as the updater reads it (signers.go::parseSigners): one key line is a
// principal, at most the option namespaces="...", the type ssh-ed25519, the key and an optional comment. Any other
// option, any other key type and a wildcard are refused. Only ssh-ed25519 signatures are verified.
package netsig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	// Namespace is the SSH signature namespace of a network file: a namespace of its own, so that no signature
	// of a release (git, dendra-release, dendra-release-statement, dendra-revocation) is read as one.
	Namespace = "dendra-network"
	// SigSuffix names the signature of <name>.conf: <name>.conf.sig, beside it.
	SigSuffix = ".sig"
	// SignersName is the signers file the miner image carries beside its network directory (/app/RELEASE_SIGNERS),
	// a copy of docker/RELEASE_SIGNERS.
	SignersName = "RELEASE_SIGNERS"
	// MaxSigBytes bounds a signature file: an armored ed25519 signature is about 300 bytes.
	MaxSigBytes = 8 << 10
	// MaxSignersBytes bounds a signers file.
	MaxSignersBytes = 64 << 10
	// payloadHeader starts the text a signer signs; its version names the framing.
	payloadHeader = "dendra network file v1\n"
	version       = 1
	armorDashes   = "-----"
)

var (
	// The magic preamble and the armor words are composed, so that this file writes no word in capitals and no
	// key-block marker whole (the same rule as dendra-updater/sshsig.go).
	magic      = strings.ToUpper("sshsig")
	armorTag   = strings.ToUpper("ssh signature")
	armorBegin = armorDashes + "BEGIN " + armorTag + armorDashes
	armorEnd   = armorDashes + "END " + armorTag + armorDashes

	// networkName is the miner's rule for a network name (internal/config/config.go::networkName): no line feed,
	// no path separator, so the payload has one reading.
	networkName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
	namespacesOpt = regexp.MustCompile(`^(?i:namespaces)="([^"]*)"$`)
)

// Payload is the text a signer signs for the network file of name: a header that names the framing, the
// network's name on a line of its own, then the file's bytes as they are.
func Payload(name string, content []byte) ([]byte, error) {
	if !networkName.MatchString(name) && !networkName.MatchString(strings.TrimSuffix(name, "-checkpoint")) {
		return nil, fmt.Errorf("%q is not a network name", name)
	}
	out := make([]byte, 0, len(payloadHeader)+len(name)+6+len(content))
	out = append(out, payloadHeader...)
	out = append(out, "name="+name+"\n"...)
	return append(out, content...), nil
}

// Signer is one key line of a signers file.
type Signer struct {
	Principal   string
	Namespaces  []string // nil: every namespace
	Key         ssh.PublicKey
	Fingerprint string // SHA256:<base64, no padding>, as ssh-keygen -l prints it
}

func (s *Signer) allows(namespace string) bool {
	if s.Namespaces == nil {
		return true
	}
	for _, ns := range s.Namespaces {
		if ns == namespace {
			return true
		}
	}
	return false
}

// ParseSigners reads a signers file strictly.
func ParseSigners(raw []byte) ([]Signer, error) {
	if len(raw) > MaxSignersBytes {
		return nil, fmt.Errorf("the signers file exceeds %d bytes", MaxSignersBytes)
	}
	var out []Signer
	for n, line := range strings.Split(strings.ReplaceAll(string(raw), "\r", ""), "\n") {
		if t := strings.TrimLeft(line, " \t\v\f"); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			return nil, fmt.Errorf("line %d holds fewer than a principal, a key type and a key", n+1)
		}
		k := Signer{Principal: f[0]}
		if strings.ContainsAny(k.Principal, "*?!,") {
			return nil, fmt.Errorf("line %d names a principal pattern (%s): only one plain principal a line is read", n+1, k.Principal)
		}
		i := 1
		if !strings.HasPrefix(f[1], "ssh-") && !strings.HasPrefix(f[1], "sk-") && !strings.HasPrefix(f[1], "ecdsa-") {
			m := namespacesOpt.FindStringSubmatch(f[1])
			if m == nil {
				return nil, fmt.Errorf("line %d carries the option %q: only namespaces=\"...\" is read", n+1, f[1])
			}
			for _, ns := range strings.Split(m[1], ",") {
				if ns == "" || strings.ContainsAny(ns, "*?!") {
					return nil, fmt.Errorf("line %d names the namespace %q: only plain names are read", n+1, ns)
				}
				k.Namespaces = append(k.Namespaces, ns)
			}
			i = 2
		}
		if len(f) < i+2 {
			return nil, fmt.Errorf("line %d holds no key after its options", n+1)
		}
		if f[i] != ssh.KeyAlgoED25519 {
			return nil, fmt.Errorf("line %d names a %s key: only ssh-ed25519 keys are verified", n+1, f[i])
		}
		blob, err := base64.StdEncoding.DecodeString(f[i+1])
		if err != nil {
			return nil, fmt.Errorf("line %d: its key is not base64", n+1)
		}
		pub, err := ssh.ParsePublicKey(blob)
		if err != nil || pub.Type() != f[i] {
			return nil, fmt.Errorf("line %d: its key does not parse as %s", n+1, f[i])
		}
		k.Key, k.Fingerprint = pub, ssh.FingerprintSHA256(pub)
		out = append(out, k)
	}
	return out, nil
}

type signature struct {
	pub       ssh.PublicKey
	namespace string
	hashAlg   string
	sig       *ssh.Signature
}

func readString(b []byte) ([]byte, []byte, error) {
	if len(b) < 4 {
		return nil, nil, errors.New("truncated length")
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, errors.New("truncated string")
	}
	return b[4 : 4+n], b[4+n:], nil
}

func appendString(dst, s []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

// dearmor reads one armored SSH signature: the begin line, base64 lines, the end line, and nothing after it but
// one line feed.
func dearmor(text []byte) ([]byte, error) {
	s := string(text)
	if !strings.HasPrefix(s, armorBegin+"\n") {
		return nil, errors.New("the signature does not start with the SSH signature line")
	}
	s = s[len(armorBegin)+1:]
	i := strings.Index(s, armorEnd)
	if i < 0 {
		return nil, errors.New("the signature has no end line")
	}
	if rest := s[i+len(armorEnd):]; rest != "" && rest != "\n" {
		return nil, errors.New("the signature is followed by other text")
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(strings.ReplaceAll(s[:i], "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("the signature is not base64: %v", err)
	}
	return blob, nil
}

// parse reads a binary SSH signature blob; nothing may follow its last field.
func parse(blob []byte) (*signature, error) {
	if !bytes.HasPrefix(blob, []byte(magic)) {
		return nil, errors.New("not an SSH signature (no magic preamble)")
	}
	b := blob[len(magic):]
	if len(b) < 4 {
		return nil, errors.New("truncated SSH signature")
	}
	if v := binary.BigEndian.Uint32(b); v != version {
		return nil, fmt.Errorf("SSH signature version %d, only version 1 is read", v)
	}
	b = b[4:]
	var fields [5][]byte
	for i := range fields {
		var err error
		if fields[i], b, err = readString(b); err != nil {
			return nil, fmt.Errorf("SSH signature: %v", err)
		}
	}
	if len(b) != 0 {
		return nil, errors.New("SSH signature: bytes after its last field")
	}
	pub, err := ssh.ParsePublicKey(fields[0])
	if err != nil {
		return nil, fmt.Errorf("SSH signature: its public key does not parse: %v", err)
	}
	if pub.Type() != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("SSH signature made with a %s key: only ssh-ed25519 keys are verified", pub.Type())
	}
	if len(fields[2]) != 0 {
		return nil, errors.New("SSH signature: its reserved field is not empty")
	}
	sig := new(ssh.Signature)
	if err := ssh.Unmarshal(fields[4], sig); err != nil {
		return nil, fmt.Errorf("SSH signature: its signature field does not parse: %v", err)
	}
	if len(sig.Rest) != 0 {
		return nil, errors.New("SSH signature: bytes after its signature")
	}
	return &signature{pub: pub, namespace: string(fields[1]), hashAlg: string(fields[3]), sig: sig}, nil
}

func digest(alg string, msg []byte) ([]byte, error) {
	switch alg {
	case "sha256":
		h := sha256.Sum256(msg)
		return h[:], nil
	case "sha512":
		h := sha512.Sum512(msg)
		return h[:], nil
	}
	return nil, fmt.Errorf("SSH signature hash %q: only sha256 and sha512 are read", alg)
}

func signedData(namespace, hashAlg string, d []byte) []byte {
	out := appendString([]byte(magic), []byte(namespace))
	out = appendString(out, nil)
	out = appendString(out, []byte(hashAlg))
	return appendString(out, d)
}

// Verify checks that sig, an armored SSH signature, signs the network file of name with the bytes content, under
// Namespace, by a key of the signers file signers whose line allows Namespace. It answers that line.
func Verify(signers []byte, name string, content, sig []byte) (*Signer, error) {
	if len(sig) > MaxSigBytes {
		return nil, fmt.Errorf("the signature exceeds %d bytes", MaxSigBytes)
	}
	set, err := ParseSigners(signers)
	if err != nil {
		return nil, fmt.Errorf("the signers file is not one this reader verifies with: %v", err)
	}
	if len(set) == 0 {
		return nil, errors.New("the signers file names no key")
	}
	msg, err := Payload(name, content)
	if err != nil {
		return nil, err
	}
	blob, err := dearmor(sig)
	if err != nil {
		return nil, err
	}
	s, err := parse(blob)
	if err != nil {
		return nil, err
	}
	if s.namespace != Namespace {
		return nil, fmt.Errorf("signed under the namespace %q, where %q is required", s.namespace, Namespace)
	}
	if s.sig.Format != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("signature of format %q, where ssh-ed25519 is required", s.sig.Format)
	}
	var signer *Signer
	want := string(s.pub.Marshal())
	for i := range set {
		if string(set[i].Key.Marshal()) == want && set[i].allows(Namespace) {
			signer = &set[i]
			break
		}
	}
	if signer == nil {
		return nil, fmt.Errorf("signed by %s, a key the signers file does not allow under %s", ssh.FingerprintSHA256(s.pub), Namespace)
	}
	d, err := digest(s.hashAlg, msg)
	if err != nil {
		return nil, err
	}
	if err := s.pub.Verify(signedData(Namespace, s.hashAlg, d), s.sig); err != nil {
		return nil, fmt.Errorf("the signature does not verify for network %q: %v", name, err)
	}
	return signer, nil
}

// Sign makes the armored signature of the network file of name with an ed25519 private key, as ssh-keygen -Y sign
// writes it (sha512, 76 base64 characters a line). It serves the benches: the release keys never reach a binary
// of the kit, a signer signs with ssh-keygen.
func Sign(priv ed25519.PrivateKey, name string, content []byte) ([]byte, error) {
	msg, err := Payload(name, content)
	if err != nil {
		return nil, err
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		return nil, err
	}
	d, _ := digest("sha512", msg)
	raw := ed25519.Sign(priv, signedData(Namespace, "sha512", d))
	b := binary.BigEndian.AppendUint32([]byte(magic), version)
	b = appendString(b, pub.Marshal())
	b = appendString(b, []byte(Namespace))
	b = appendString(b, nil)
	b = appendString(b, []byte("sha512"))
	b = appendString(b, ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: raw}))
	enc := base64.StdEncoding.EncodeToString(b)
	var out bytes.Buffer
	out.WriteString(armorBegin + "\n")
	for len(enc) > 76 {
		out.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	out.WriteString(enc + "\n" + armorEnd + "\n")
	return out.Bytes(), nil
}

// SignerLine is the signers-file line of an ed25519 public key under principal, allowed under Namespace: what a
// bench writes beside a network file it signs with Sign.
func SignerLine(principal string, pub ed25519.PublicKey) (string, error) {
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	return principal + ` namespaces="` + Namespace + `" ` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))), nil
}
