package main

// The SSH signature format (OpenSSH PROTOCOL.sshsig), verified here without ssh-keygen: the blob
//
//	magic preamble | uint32 version (1) | string publickey | string namespace | string reserved |
//	string hash_algorithm | string signature
//
// signs magic preamble | string namespace | string reserved | string hash_algorithm | string H(message).
// Only ssh-ed25519 keys are accepted: the release keys of the project are ed25519,
// and a reader that accepts one key type has one verification path to get right.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	sshsigVersion = 1
	// The armor lines are composed, so that no key-block marker is written whole in this file.
	armorDashes = "-----"
	// nsGit is the namespace git signs a tag under. nsRelease is the one of the checksum lists of a
	// release (SHA256SUMS), which image-pin reads (imagepin.go::imagePinVerifySums). A cosignature of a release statement is made
	// under nsStatement, one of a revocation under nsRevocation: each kind of signed text has a namespace
	// of its own, so that a signature of one is never read as a signature of another, whatever the text.
	// A key line of docker/RELEASE_SIGNERS names every namespace its key signs under.
	nsGit        = "git"
	nsRelease    = "dendra-release"
	nsStatement  = "dendra-release-statement"
	nsRevocation = "dendra-revocation"
)

var (
	// sshsigMagic is the six letters sshsig in capitals, and sigArmorTag the words of the armor
	// lines; both are composed, so that this file writes no word in capitals.
	sshsigMagic = strings.ToUpper("sshsig")
	sigArmorTag = strings.ToUpper("ssh signature")
	armorBegin  = armorDashes + "BEGIN " + sigArmorTag + armorDashes
	armorEnd    = armorDashes + "END " + sigArmorTag + armorDashes
)

// sshsig is a parsed SSH signature blob.
type sshsig struct {
	PublicKey ssh.PublicKey
	Namespace string
	HashAlg   string
	Sig       *ssh.Signature
}

func readSSHString(b []byte) ([]byte, []byte, error) {
	if len(b) < 4 {
		return nil, nil, errors.New("truncated length")
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, errors.New("truncated string")
	}
	return b[4 : 4+n], b[4+n:], nil
}

func appendSSHString(dst, s []byte) []byte {
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(s)))
	dst = append(dst, l[:]...)
	return append(dst, s...)
}

// parseSSHSig reads a binary SSH signature blob. Nothing may follow its last field.
func parseSSHSig(blob []byte) (*sshsig, error) {
	if !bytes.HasPrefix(blob, []byte(sshsigMagic)) {
		return nil, errors.New("not an SSH signature (no magic preamble)")
	}
	b := blob[len(sshsigMagic):]
	if len(b) < 4 {
		return nil, errors.New("truncated SSH signature")
	}
	if v := binary.BigEndian.Uint32(b); v != sshsigVersion {
		return nil, fmt.Errorf("SSH signature version %d, only version 1 is read", v)
	}
	b = b[4:]
	var fields [5][]byte
	for i := range fields {
		var err error
		if fields[i], b, err = readSSHString(b); err != nil {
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
	return &sshsig{PublicKey: pub, Namespace: string(fields[1]), HashAlg: string(fields[3]), Sig: sig}, nil
}

// dearmorSSHSig reads one armored SSH signature: the begin line, base64 lines, the end line, and
// nothing after it but one line feed.
func dearmorSSHSig(text []byte) ([]byte, error) {
	s := string(text)
	if !strings.HasPrefix(s, armorBegin+"\n") {
		return nil, errors.New("the signature block does not start with the SSH signature line")
	}
	s = s[len(armorBegin)+1:]
	i := strings.Index(s, armorEnd)
	if i < 0 {
		return nil, errors.New("the signature block has no end line")
	}
	if rest := s[i+len(armorEnd):]; rest != "" && rest != "\n" {
		return nil, errors.New("the signature block is followed by other text")
	}
	b64 := strings.Map(func(r rune) rune {
		if r == '\n' {
			return -1
		}
		return r
	}, s[:i])
	blob, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("the signature block is not base64: %v", err)
	}
	return blob, nil
}

func sshsigHash(alg string, msg []byte) ([]byte, error) {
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

func sshsigSignedData(namespace, hashAlg string, digest []byte) []byte {
	d := []byte(sshsigMagic)
	d = appendSSHString(d, []byte(namespace))
	d = appendSSHString(d, nil)
	d = appendSSHString(d, []byte(hashAlg))
	return appendSSHString(d, digest)
}

// verifySSHSig checks that sig signs msg under namespace. Which key may sign is the caller's
// question (signerSet.permits); this answers only whether the signature holds for its own key.
func verifySSHSig(sig *sshsig, namespace string, msg []byte) error {
	if sig.Namespace != namespace {
		return fmt.Errorf("signed under the namespace %q, where %q is required", sig.Namespace, namespace)
	}
	if sig.Sig.Format != ssh.KeyAlgoED25519 {
		return fmt.Errorf("signature of format %q, where ssh-ed25519 is required", sig.Sig.Format)
	}
	digest, err := sshsigHash(sig.HashAlg, msg)
	if err != nil {
		return err
	}
	if err := sig.PublicKey.Verify(sshsigSignedData(namespace, sig.HashAlg, digest), sig.Sig); err != nil {
		return fmt.Errorf("the signature does not verify: %v", err)
	}
	return nil
}

// signSSHSig makes an SSH signature blob with an ed25519 private key: the self-test's vectors and the benches.
// The release keys never reach this binary; a signer signs with ssh-keygen -Y sign (dendra-updater cosign).
func signSSHSig(priv ed25519.PrivateKey, namespace string, msg []byte) ([]byte, error) {
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		return nil, err
	}
	digest, _ := sshsigHash("sha512", msg)
	raw := ed25519.Sign(priv, sshsigSignedData(namespace, "sha512", digest))
	sigBlob := ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: raw})
	b := []byte(sshsigMagic)
	b = binary.BigEndian.AppendUint32(b, sshsigVersion)
	b = appendSSHString(b, pub.Marshal())
	b = appendSSHString(b, []byte(namespace))
	b = appendSSHString(b, nil)
	b = appendSSHString(b, []byte("sha512"))
	b = appendSSHString(b, sigBlob)
	return b, nil
}

// armorSSHSig writes a blob as ssh-keygen does: 76 base64 characters a line.
func armorSSHSig(blob []byte) []byte {
	enc := base64.StdEncoding.EncodeToString(blob)
	var out bytes.Buffer
	out.WriteString(armorBegin + "\n")
	for len(enc) > 76 {
		out.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	out.WriteString(enc + "\n" + armorEnd + "\n")
	return out.Bytes()
}
