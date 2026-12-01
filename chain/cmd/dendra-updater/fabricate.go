package main

// Releases made in memory with throwaway keys: the vectors of the self-test (selftest.go) and of the
// benches. Nothing here reads or writes a real key.

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
)

// fabricatedTag is the bytes git writes for an annotated tag signed with an SSH key: the header, a
// blank line, the message, then the armored signature of every byte before it under the namespace git.
func fabricatedTag(signer ed25519.PrivateKey, name, commit string, message []byte) ([]byte, error) {
	payload := []byte(fmt.Sprintf("object %s\ntype commit\ntag %s\ntagger DendraNetwork <releases@dendranetwork.com> 1767225600 +0000\n\n", commit, name))
	payload = append(payload, message...)
	if len(message) > 0 && message[len(message)-1] != '\n' {
		payload = append(payload, '\n')
	}
	if signer == nil {
		return payload, nil
	}
	blob, err := signSSHSig(signer, nsGit, payload)
	if err != nil {
		return nil, err
	}
	return append(payload, armorSSHSig(blob)...), nil
}

// fabricatedMessage is a release statement with one cosign line per cosigner.
func fabricatedMessage(tag, commit string, kit, epoch int64, urgent bool, cosigners ...ed25519.PrivateKey) ([]byte, error) {
	st := formatStatement(tag, commit, kit, epoch, urgent)
	msg := append([]byte{}, st...)
	for _, c := range cosigners {
		blob, err := signSSHSig(c, nsStatement, st)
		if err != nil {
			return nil, err
		}
		msg = append(msg, []byte(cosignPrefix+base64.StdEncoding.EncodeToString(blob)+"\n")...)
	}
	return msg, nil
}
