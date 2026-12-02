package main

// docker/RELEASE_SIGNERS, read two ways.
//
// parseSigners is the strict reader the signatures are verified with: one key line is a principal, at
// most the option namespaces="...", the type ssh-ed25519, the key, and an optional comment. Any other
// option (cert-authority, valid-after, valid-before), any other key type, and a wildcard in a principal
// or a namespace is refused, since this verifier would otherwise have to follow rules of ssh-keygen it
// does not implement. Blank lines and comment lines are not read.
//
// keyLines, effectiveLines and changedBeyondKeys are the rotation reader of kit_update.sh, the same rules
// in Go (kit_update.sh::keylines, kit_update.sh::effective, kit_update.sh::changed_beyond_keys): only
// whole key lines may come and go between the running clone's file and the candidate's.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/crypto/ssh"
)

// signerKey is one key line of the strict reader.
type signerKey struct {
	Principal   string
	Namespaces  []string // nil: every namespace
	Key         ssh.PublicKey
	Fingerprint string // SHA256:<base64, no padding>, as ssh-keygen -l prints it
}

// signerSet is a parsed signers file. Keys holds one entry per line; a key named on two lines is
// one signer (distinctSigners counts fingerprints).
type signerSet struct {
	Keys []signerKey
}

func stripCR(b []byte) string { return strings.ReplaceAll(string(b), "\r", "") }

func isBlankOrComment(line string) bool {
	t := strings.TrimLeft(line, " \t\v\f")
	return t == "" || strings.HasPrefix(t, "#")
}

var namespacesOpt = regexp.MustCompile(`^(?i:namespaces)="([^"]*)"$`)

// parseSigners reads a signers file strictly.
func parseSigners(raw []byte) (*signerSet, error) {
	set := &signerSet{}
	for n, line := range strings.Split(stripCR(raw), "\n") {
		if isBlankOrComment(line) {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			return nil, fmt.Errorf("line %d holds fewer than a principal, a key type and a key", n+1)
		}
		k := signerKey{Principal: f[0]}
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
		k.Key = pub
		k.Fingerprint = ssh.FingerprintSHA256(pub)
		set.Keys = append(set.Keys, k)
	}
	return set, nil
}

// permits answers the line that allows pub under namespace, or nil.
func (s *signerSet) permits(pub ssh.PublicKey, namespace string) *signerKey {
	want := string(pub.Marshal())
	for i := range s.Keys {
		k := &s.Keys[i]
		if string(k.Key.Marshal()) != want {
			continue
		}
		if k.Namespaces == nil {
			return k
		}
		for _, ns := range k.Namespaces {
			if ns == namespace {
				return k
			}
		}
	}
	return nil
}

// allows answers whether the line allows one of the namespaces (a line with no namespaces= allows all).
func (k *signerKey) allows(namespaces ...string) bool {
	if k.Namespaces == nil {
		return true
	}
	for _, have := range k.Namespaces {
		for _, ns := range namespaces {
			if have == ns {
				return true
			}
		}
	}
	return false
}

// signersFor counts the distinct keys a line of which allows one of the namespaces.
func (s *signerSet) signersFor(namespaces ...string) int {
	seen := map[string]bool{}
	for i := range s.Keys {
		if s.Keys[i].allows(namespaces...) {
			seen[s.Keys[i].Fingerprint] = true
		}
	}
	return len(seen)
}

// allowsFingerprint answers whether a line of the key fp allows one of the namespaces.
func (s *signerSet) allowsFingerprint(fp string, namespaces ...string) bool {
	for i := range s.Keys {
		if s.Keys[i].Fingerprint == fp && s.Keys[i].allows(namespaces...) {
			return true
		}
	}
	return false
}

// signersShort answers why a signers file could not vouch for a release under need signatures, or "": it
// names no key that may sign a release tag (namespace git), or fewer than need distinct keys that may sign
// or cosign one (namespaces git and dendra-release-statement). A key named only under dendra-release, the
// checksum lists' namespace, signs nothing this tool reads.
func signersShort(set *signerSet, need int) string {
	tags, all := set.signersFor(nsGit), set.signersFor(nsGit, nsStatement)
	switch {
	case tags == 0:
		return "names no key that may sign a release tag (namespace " + nsGit + ")"
	case all < need:
		return fmt.Sprintf("names %d key(s) that may sign or cosign a release, and a release needs %d", all, need)
	}
	return ""
}

// distinctSigners counts the keys of the set, a key named twice once.
func (s *signerSet) distinctSigners() int {
	seen := map[string]bool{}
	for _, k := range s.Keys {
		seen[k.Fingerprint] = true
	}
	return len(seen)
}

func (s *signerSet) hasFingerprint(fp string) bool {
	for _, k := range s.Keys {
		if k.Fingerprint == fp {
			return true
		}
	}
	return false
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var keyTypeWord = regexp.MustCompile(`^(sk-)?(ssh|ecdsa)-`)

// keyLines is kit_update.sh::keylines: "principal type key" of each key line, sorted, unique.
func keyLines(raw []byte) []string {
	set := map[string]bool{}
	for _, line := range strings.Split(stripCR(raw), "\n") {
		if isBlankOrComment(line) {
			continue
		}
		f := strings.Fields(line)
		for i := 1; i < len(f); i++ {
			if keyTypeWord.MatchString(f[i]) {
				next := ""
				if i+1 < len(f) {
					next = f[i+1]
				}
				set[f[0]+" "+f[i]+" "+next] = true
				break
			}
		}
	}
	return sortedKeys(set)
}

// effectiveLine is one line of kit_update.sh::effective: the key id ("principal type key", or "-" for a
// line that is not read as a key line) and the line with its whitespace collapsed.
type effectiveLine struct{ ID, Line string }

func effectiveLines(raw []byte) []effectiveLine {
	set := map[effectiveLine]bool{}
	for _, line := range strings.Split(stripCR(raw), "\n") {
		if isBlankOrComment(line) {
			continue
		}
		f := strings.Fields(line)
		id := "-"
		for i := 1; i < len(f); i++ {
			if keyTypeWord.MatchString(f[i]) {
				next := ""
				if i+1 < len(f) {
					next = f[i+1]
				}
				id = f[0] + " " + f[i] + " " + next
				break
			}
		}
		set[effectiveLine{id, strings.Join(f, " ")}] = true
	}
	out := make([]effectiveLine, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID+"\t"+out[i].Line < out[j].ID+"\t"+out[j].Line })
	return out
}

// changedBeyondKeys is kit_update.sh::changed_beyond_keys: the lines that differ for a reason other than
// a whole key line coming or going, "-" for a line of the old file, "+" for one of the new.
func changedBeyondKeys(oldRaw, newRaw []byte) []string {
	o, n := effectiveLines(oldRaw), effectiveLines(newRaw)
	oSet, nSet, oIDs, nIDs := map[effectiveLine]bool{}, map[effectiveLine]bool{}, map[string]bool{}, map[string]bool{}
	for _, l := range o {
		oSet[l], oIDs[l.ID] = true, true
	}
	for _, l := range n {
		nSet[l], nIDs[l.ID] = true, true
	}
	var out []string
	for _, l := range o {
		if !nSet[l] && (l.ID == "-" || nIDs[l.ID]) {
			out = append(out, "-"+l.Line)
		}
	}
	for _, l := range n {
		if !oSet[l] && (l.ID == "-" || oIDs[l.ID]) {
			out = append(out, "+"+l.Line)
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// linesAbsent is kit_update.sh::lines_absent: the lines of a that are not in b.
func linesAbsent(a, b []string) []string {
	in := map[string]bool{}
	for _, l := range b {
		in[l] = true
	}
	var out []string
	for _, l := range a {
		if l != "" && !in[l] {
			out = append(out, l)
		}
	}
	return out
}

// fingerprintOfKeyLine is the fingerprint ssh-keygen -l prints for "principal type key", or "" when the
// key does not parse (kit_update.sh::fp_of_lines skips such a line).
func fingerprintOfKeyLine(l string) string {
	f := strings.Fields(l)
	if len(f) < 3 {
		return ""
	}
	blob, err := base64.StdEncoding.DecodeString(f[2])
	if err != nil {
		return ""
	}
	pub, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(pub)
}
