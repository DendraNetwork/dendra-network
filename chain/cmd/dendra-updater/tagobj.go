package main

// An annotated tag object, as git cat-file tag prints it: header lines, a blank line, the message, and a
// signature block appended to the message. git takes the signature to start at the last line that opens a
// signature block (git's parse_signed_buffer), and signs every byte before it; kit_update.sh reads the kind
// of the last line that opens any armored block (kit_update.sh::tag_sig_format). Both readings are kept here.

import (
	"bytes"
	"errors"
	"strings"
)

type tagObject struct {
	Raw     []byte
	Header  map[string][]string // first word of a header line -> the rest, in order
	Message []byte              // between the blank line and the signature block
	Payload []byte              // what the signature signs: every byte before the block
	SigText []byte              // the block, from its first line to the end
	SigKind string              // ssh | pgp | none | other (kit_update.sh::tag_sig_format)
}

// gitSigMarkers are the lines git takes for the start of a signature block.
var gitSigMarkers = []string{
	armorDashes + "BEGIN PGP SIGNATURE" + armorDashes,
	armorDashes + "BEGIN PGP MESSAGE" + armorDashes,
	armorDashes + "BEGIN SIGNED MESSAGE" + armorDashes,
	armorBegin,
}

func parseTagObject(raw []byte) (*tagObject, error) {
	t := &tagObject{Raw: raw, Header: map[string][]string{}, SigKind: "none"}
	end := bytes.Index(raw, []byte("\n\n"))
	var head, body []byte
	if end < 0 {
		head, body = raw, nil
	} else {
		head, body = raw[:end], raw[end+2:]
	}
	for _, l := range strings.Split(string(head), "\n") {
		if l == "" {
			continue
		}
		k, v, _ := strings.Cut(l, " ")
		t.Header[k] = append(t.Header[k], v)
	}
	// The kind of the last line that opens any armored block, whatever its word (kit_update.sh::tag_sig_format).
	lastAny := ""
	// The start of the last block git recognises (parse_signed_buffer).
	match := len(raw)
	off := 0
	for off < len(raw) {
		eol := bytes.IndexByte(raw[off:], '\n')
		line := raw[off:]
		next := len(raw)
		if eol >= 0 {
			line = raw[off : off+eol]
			next = off + eol + 1
		}
		ls := string(line)
		if strings.HasPrefix(ls, armorDashes+"BEGIN ") {
			lastAny = ls
		}
		for _, m := range gitSigMarkers {
			if strings.HasPrefix(ls, m) {
				match = off
				break
			}
		}
		off = next
	}
	switch lastAny {
	case "":
		t.SigKind = "none"
	case armorBegin:
		t.SigKind = "ssh"
	case armorDashes + "BEGIN PGP SIGNATURE" + armorDashes:
		t.SigKind = "pgp"
	default:
		t.SigKind = "other"
	}
	t.Payload = raw[:match]
	t.SigText = raw[match:]
	if end >= 0 {
		bodyStart := end + 2
		if match >= bodyStart {
			t.Message = raw[bodyStart:match]
		} else {
			t.Message = nil
		}
	}
	_ = body
	if len(t.Header["object"]) == 0 {
		return nil, errors.New("the tag object names no object")
	}
	return t, nil
}

// one answers the single value of a header field, or "" when it is absent or repeated.
func (t *tagObject) one(k string) string {
	if v := t.Header[k]; len(v) == 1 {
		return v[0]
	}
	return ""
}

// namesItself is the check of kit_update.sh (the lines "tag=<name>" and "type=commit" among the header's
// tag and type fields): a signature covers the header, not the name a forge publishes the object under.
func (t *tagObject) namesItself(name string) bool {
	hasTag, hasType := false, false
	for _, v := range t.Header["tag"] {
		if f := strings.Fields(v); len(f) > 0 && f[0] == name {
			hasTag = true
		}
	}
	for _, v := range t.Header["type"] {
		if f := strings.Fields(v); len(f) > 0 && f[0] == "commit" {
			hasType = true
		}
	}
	return hasTag && hasType
}

// gitSignature verifies the tag's own signature (namespace git) and answers the line of the signers
// file that permits its key. Only an SSH block is verified, as git does with gpg.program pointed at
// /bin/false (kit_update.sh, the gate after tag_sig_format).
func (t *tagObject) gitSignature(signers *signerSet) (*signerKey, error) {
	// SigText starts at the last block git recognises; dearmorSSHSig refuses one that is not SSH.
	blob, err := dearmorSSHSig(t.SigText)
	if err != nil {
		return nil, err
	}
	sig, err := parseSSHSig(blob)
	if err != nil {
		return nil, err
	}
	k := signers.permits(sig.PublicKey, nsGit)
	if k == nil {
		return nil, errors.New("its key is not named in docker/RELEASE_SIGNERS for the namespace git")
	}
	if err := verifySSHSig(sig, nsGit, t.Payload); err != nil {
		return nil, err
	}
	return k, nil
}
