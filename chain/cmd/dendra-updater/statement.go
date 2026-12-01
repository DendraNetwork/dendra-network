package main

// The release statement: the first lines of an annotated release tag's message, read strictly.
//
//	dendra-release-statement: 1
//	tag: v1.4.3
//	commit: <40 hexadecimal digits>
//	kit_version: 23
//	consensus_epoch: 16
//	urgency: normal            (or urgent)
//
// Then zero or more lines "cosign: <base64 of an SSH signature blob>", each a signature of the statement's bytes
// under the namespace dendra-release; then the end of the message, or a blank line and free text. A line
// and not an armored block: the message then holds no line that opens an armored block, so git's own signature stays the
// last block of the object (tagObject). git signs the whole message, so the tag's signer signs the statement
// too, and each cosigner adds one key (trustOf counts them).
//
// The revocation statement, the message of an annotated tag revoke-<n>:
//
//	dendra-revocation: 1
//	tag: v1.4.3                 (zero or more)
//	key: SHA256:<fingerprint>   (zero or more; at least one line of the two kinds)
//
// then zero or more lines "cosign: <base64 of an SSH signature blob>", each a signature of the statement's
// bytes under the namespace dendra-revocation, then the end, or a blank line and free text.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	statementHead  = "dendra-release-statement: 1"
	revocationHead = "dendra-revocation: 1"
	cosignPrefix   = "cosign: "
)

var (
	releaseTagRE    = regexp.MustCompile(`^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$`)
	revocationTagRE = regexp.MustCompile(`^revoke-(0|[1-9][0-9]*)$`)
	commitRE        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	decimalRE       = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)
	fingerprintRE   = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
)

type statement struct {
	Tag, Commit       string
	KitVersion, Epoch int64
	Urgent            bool
	Bytes             []byte   // the six lines, each ended by a line feed: what a cosignature signs
	Cosigns           [][]byte // the SSH signature blobs of the cosign lines
}

func statementField(line, key string) (string, error) {
	p := key + ": "
	if !strings.HasPrefix(line, p) {
		return "", fmt.Errorf("the release statement has no line %q where it is expected", key+":")
	}
	return line[len(p):], nil
}

// parseStatement reads the statement at the start of a tag message.
func parseStatement(msg []byte) (*statement, error) {
	s := string(msg)
	if strings.Contains(s, "\r") {
		return nil, errors.New("the release statement carries a carriage return")
	}
	lines := strings.Split(s, "\n")
	if len(lines) < 7 || lines[0] != statementHead {
		return nil, errors.New("the tag message does not start with a release statement (dendra-release-statement: 1)")
	}
	st := &statement{}
	var err error
	var v string
	if st.Tag, err = statementField(lines[1], "tag"); err != nil {
		return nil, err
	}
	if !releaseTagRE.MatchString(st.Tag) {
		return nil, fmt.Errorf("the release statement names %q, not a release tag", st.Tag)
	}
	if st.Commit, err = statementField(lines[2], "commit"); err != nil {
		return nil, err
	}
	if !commitRE.MatchString(st.Commit) {
		return nil, errors.New("the release statement names no commit of 40 hexadecimal digits")
	}
	for i, k := range []string{"kit_version", "consensus_epoch"} {
		if v, err = statementField(lines[3+i], k); err != nil {
			return nil, err
		}
		if !decimalRE.MatchString(v) {
			return nil, fmt.Errorf("the release statement's %s is not a decimal number", k)
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		if i == 0 {
			st.KitVersion = n
		} else {
			st.Epoch = n
		}
	}
	if v, err = statementField(lines[5], "urgency"); err != nil {
		return nil, err
	}
	switch v {
	case "normal":
	case "urgent":
		st.Urgent = true
	default:
		return nil, fmt.Errorf("the release statement's urgency is %q, neither normal nor urgent", v)
	}
	st.Bytes = []byte(strings.Join(lines[:6], "\n") + "\n")
	i := 6
	for ; i < len(lines) && strings.HasPrefix(lines[i], cosignPrefix); i++ {
		blob, err := base64.StdEncoding.Strict().DecodeString(lines[i][len(cosignPrefix):])
		if err != nil {
			return nil, fmt.Errorf("cosign line %d is not base64", i-5)
		}
		st.Cosigns = append(st.Cosigns, blob)
	}
	// What follows: nothing, or a blank line and free text.
	if i < len(lines) && lines[i] != "" {
		return nil, fmt.Errorf("the release statement is followed by %q where a cosign line, a blank line or the end is expected", lines[i])
	}
	return st, nil
}

// formatStatement writes the statement of a release, the input of dendra-updater cosign and of the tag.
func formatStatement(tag, commit string, kit, epoch int64, urgent bool) []byte {
	u := "normal"
	if urgent {
		u = "urgent"
	}
	return []byte(fmt.Sprintf("%s\ntag: %s\ncommit: %s\nkit_version: %d\nconsensus_epoch: %d\nurgency: %s\n",
		statementHead, tag, commit, kit, epoch, u))
}

type revocation struct {
	Name    string // the revoke-<n> tag the statement was cosigned for (suite s11, N7)
	Tags    []string
	Keys    []string // fingerprints
	Bytes   []byte   // the statement: its first two lines and its items, each ended by a line feed
	Cosigns [][]byte // the SSH signature blobs of the cosign lines
}

// parseRevocation reads a revocation statement: its head, the line name: revoke-<n> (the tag it was cosigned
// for, so that the cosignatures of one revocation are not followed under another name), then its items.
func parseRevocation(msg []byte) (*revocation, error) {
	s := string(msg)
	if strings.Contains(s, "\r") {
		return nil, errors.New("the revocation carries a carriage return")
	}
	lines := strings.Split(s, "\n")
	if len(lines) < 4 || lines[0] != revocationHead {
		return nil, errors.New("the tag message does not start with a revocation (dendra-revocation: 1)")
	}
	name, ok := strings.CutPrefix(lines[1], "name: ")
	if !ok || !revocationTagRE.MatchString(name) {
		return nil, fmt.Errorf("the revocation's second line is %q, where name: revoke-<n> names the tag it is for", lines[1])
	}
	r := &revocation{Name: name}
	i := 2
	for ; i < len(lines) && (strings.HasPrefix(lines[i], "tag: ") || strings.HasPrefix(lines[i], "key: ")); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "tag: ") && releaseTagRE.MatchString(l[5:]):
			r.Tags = append(r.Tags, l[5:])
		case strings.HasPrefix(l, "key: ") && fingerprintRE.MatchString(l[5:]):
			r.Keys = append(r.Keys, l[5:])
		default:
			return nil, fmt.Errorf("the revocation holds the line %q, neither tag: <release tag> nor key: SHA256:<fingerprint>", l)
		}
	}
	if i == 2 {
		return nil, errors.New("the revocation names nothing (no tag: and no key: line)")
	}
	r.Bytes = []byte(strings.Join(lines[:i], "\n") + "\n")
	for ; i < len(lines) && strings.HasPrefix(lines[i], cosignPrefix); i++ {
		blob, err := base64.StdEncoding.Strict().DecodeString(lines[i][len(cosignPrefix):])
		if err != nil {
			return nil, fmt.Errorf("cosign line %d of the revocation is not base64", len(r.Cosigns)+1)
		}
		r.Cosigns = append(r.Cosigns, blob)
	}
	if i < len(lines) && lines[i] != "" {
		return nil, fmt.Errorf("the revocation holds the line %q, neither tag: <release tag>, key: SHA256:<fingerprint> nor a cosign line", lines[i])
	}
	return r, nil
}

// formatRevocation writes the revocation statement of the tag name (revoke-<n>) from items "tag:<release tag>"
// or "key:<fingerprint>".
func formatRevocation(name string, items []string) ([]byte, error) {
	if !revocationTagRE.MatchString(name) {
		return nil, fmt.Errorf("%q is not a revocation tag name (revoke-<n>)", name)
	}
	var b strings.Builder
	b.WriteString(revocationHead + "\n")
	fmt.Fprintf(&b, "name: %s\n", name)
	for _, it := range items {
		k, v, _ := strings.Cut(it, ":")
		switch {
		case k == "tag" && releaseTagRE.MatchString(v):
		case k == "key" && fingerprintRE.MatchString(v):
		default:
			return nil, fmt.Errorf("%q is neither tag:<release tag> nor key:SHA256:<fingerprint>", it)
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	if len(items) == 0 {
		return nil, errors.New("a revocation names at least one tag or key")
	}
	return []byte(b.String()), nil
}
