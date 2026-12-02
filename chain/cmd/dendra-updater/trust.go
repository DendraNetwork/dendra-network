package main

// Which keys vouch for a release, and whether that is enough to apply it with no hand on the machine: at
// least minSigners distinct keys of the running clone's docker/RELEASE_SIGNERS, none revoked, the key of
// the tag's own signature (namespace git, over the whole object, statement included) and the keys of the
// statement's cosignatures (namespace dendra-release-statement, over the statement's bytes) taken
// together. Finding H1 of the kit security audit of 2026-11-07 (under docs/audits/) asked for two keys
// held apart; the launch has one release key (R187) and a threshold of one, a constant of the code that
// holds whatever the file names, raised to two by a later release once the file names a second key.

import (
	"fmt"
	"strings"
)

// minSigners is the threshold. A constant of the code: never read from a file, the environment or a
// statement, so that nothing a release ships or a host sets can change it, and never derived from the
// number of keys a file names. One at the launch (R187): one valid signature of a key named in the
// running clone's file applies a release, and one revokes. It is also the count the rotation rules keep
// (rotationOf). Raised to two in the release that adds the second key, never before.
const minSigners = 1

// refusal is why a candidate, a clone or a stage is refused. Key names the rule (the equivalence bench
// classes outcomes by it); Permanent marks a refusal of the tag, never a failed read, which the pass then
// keeps under what it depends on (search.go::depOf) and does not fetch again.
type refusal struct {
	Key       string
	Why       string
	Permanent bool
}

func (r *refusal) Error() string { return r.Why }

func refuse(key, format string, a ...any) *refusal {
	return &refusal{Key: key, Why: fmt.Sprintf(format, a...)}
}

func refusePermanent(key, format string, a ...any) *refusal {
	r := refuse(key, format, a...)
	r.Permanent = true
	return r
}

// revocationSet is every revocation this kit has seen, kept for good in its state (kitState.Revoked).
type revocationSet struct {
	Tags map[string]bool
	Keys map[string]bool
}

func newRevocationSet() revocationSet {
	return revocationSet{Tags: map[string]bool{}, Keys: map[string]bool{}}
}

// trust is what trustOf found: the statement and the keys that count.
type trust struct {
	Statement *statement
	TagKey    string   // the fingerprint of the tag's own signature
	Keys      []string // the distinct keys that count, sorted
}

// tagSignature is the gate of kit_update.sh: an SSH block, verified with the running clone's file.
func tagSignature(t *tagObject, name string, signers *signerSet) (*signerKey, *refusal) {
	switch t.SigKind {
	case "ssh":
	case "pgp":
		return nil, refusePermanent("sig-format", "the tag %s carries a gpg signature: the project signs its releases with an SSH key named in docker/RELEASE_SIGNERS, and nothing else is verified", name)
	case "none":
		return nil, refusePermanent("sig-format", "the tag %s carries no signature block", name)
	default:
		return nil, refusePermanent("sig-format", "the tag %s carries a signature block of a kind this tool does not verify (only an SSH signature, named in docker/RELEASE_SIGNERS)", name)
	}
	k, err := t.gitSignature(signers)
	if err != nil {
		return nil, refusePermanent("sig-verify", "the tag %s does not verify with this clone's docker/RELEASE_SIGNERS: %v", name, err)
	}
	return k, nil
}

// trustOf reads the statement of a tag whose own signature verified (signer), checks it against what
// the tag and its tree say, verifies every cosignature, and counts the keys.
func trustOf(t *tagObject, name, commit string, kit, epoch int64, signers *signerSet, signer *signerKey, rev revocationSet) (*trust, *refusal) {
	tr, ref := statementTrust(t, name, commit, signers, signer, rev)
	if ref != nil {
		return tr, ref
	}
	if ref := statementGates(tr.Statement, name, commit, kit, epoch); ref != nil {
		return nil, ref
	}
	return tr, nil
}

// statementGates checks the gates read from a tag's tree against its statement, which the keys signed.
func statementGates(st *statement, name, commit string, kit, epoch int64) *refusal {
	if st.KitVersion != kit || st.Epoch != epoch {
		return refusePermanent("statement", "the release statement of %s (tag %s, commit %s, kit_version=%d consensus_epoch=%d) disagrees with the tag and its tree (tag %s, commit %s, kit_version=%d consensus_epoch=%d)",
			name, st.Tag, st.Commit, st.KitVersion, st.Epoch, name, commit, kit, epoch)
	}
	return nil
}

// statementTrust is trustOf before any read of the tag's tree: the statement against the tag and its
// commit, the revocations, the cosignatures and the threshold. The search runs it first, so that a tree
// git cannot read is only ever read under the project's keys.
func statementTrust(t *tagObject, name, commit string, signers *signerSet, signer *signerKey, rev revocationSet) (*trust, *refusal) {
	st, err := parseStatement(t.Message)
	if err != nil {
		return nil, refusePermanent("statement", "the tag %s carries no readable release statement: %v", name, err)
	}
	if st.Tag != name || st.Commit != commit {
		return nil, refusePermanent("statement", "the release statement of %s (tag %s, commit %s) disagrees with the tag (tag %s, commit %s)",
			name, st.Tag, st.Commit, name, commit)
	}
	if rev.Tags[name] {
		return nil, refusePermanent("revoked-tag", "the tag %s is revoked by a signed revocation this kit has seen", name)
	}
	keys := map[string]bool{}
	if !rev.Keys[signer.Fingerprint] {
		keys[signer.Fingerprint] = true
	}
	for i, blob := range st.Cosigns {
		sig, err := parseSSHSig(blob)
		if err != nil {
			return nil, refusePermanent("cosign", "cosignature %d of %s: %v", i+1, name, err)
		}
		k := signers.permits(sig.PublicKey, nsStatement)
		if k == nil {
			return nil, refusePermanent("cosign", "cosignature %d of %s: its key is not named in docker/RELEASE_SIGNERS for the namespace %s", i+1, name, nsStatement)
		}
		if err := verifySSHSig(sig, nsStatement, st.Bytes); err != nil {
			return nil, refusePermanent("cosign", "cosignature %d of %s: %v", i+1, name, err)
		}
		if !rev.Keys[k.Fingerprint] {
			keys[k.Fingerprint] = true
		}
	}
	tr := &trust{Statement: st, TagKey: signer.Fingerprint, Keys: sortedKeys(keys)}
	if signers.distinctSigners() < minSigners {
		return tr, refusePermanent("threshold", "this clone's docker/RELEASE_SIGNERS names %d key(s): an automatic update needs %d, so no release is applied by this tool until the file names %d", signers.distinctSigners(), minSigners, minSigners)
	}
	if len(tr.Keys) < minSigners {
		return tr, refusePermanent("threshold", "the tag %s carries %d valid signature(s) of distinct, unrevoked keys (%s): an automatic update needs %d", name, len(tr.Keys), strings.Join(tr.Keys, " "), minSigners)
	}
	return tr, nil
}

// revocationTrust reads a revocation tag whose header names it: its own signature (namespace git), its
// statement, and the cosignatures of that statement (namespace dendra-revocation). It is followed only under
// the threshold of a release: at least minSigners distinct keys of the clone's file, none revoked by the
// revocations followed before it (they are read in the order of their number). At the launch's threshold
// of one, any key of the file revokes alone, however many keys the file names: the brake its holder pulls
// when it leaks. Once the threshold is two, one key, stolen, revokes nothing.
func revocationTrust(t *tagObject, name string, signers *signerSet, rev revocationSet) (*revocation, []string, *refusal) {
	signer, ref := tagSignature(t, name, signers)
	if ref != nil {
		return nil, nil, ref
	}
	rv, err := parseRevocation(t.Message)
	if err != nil {
		return nil, nil, refusePermanent("revocation", "%v", err)
	}
	if rv.Name != name {
		return nil, nil, refusePermanent("revocation", "the statement of %s names %s: its cosignatures were made for another revocation", name, rv.Name)
	}
	keys := map[string]bool{}
	if !rev.Keys[signer.Fingerprint] {
		keys[signer.Fingerprint] = true
	}
	for i, blob := range rv.Cosigns {
		sig, err := parseSSHSig(blob)
		if err != nil {
			return nil, nil, refusePermanent("cosign", "cosignature %d of %s: %v", i+1, name, err)
		}
		k := signers.permits(sig.PublicKey, nsRevocation)
		if k == nil {
			return nil, nil, refusePermanent("cosign", "cosignature %d of %s: its key is not named in docker/RELEASE_SIGNERS for the namespace %s", i+1, name, nsRevocation)
		}
		if err := verifySSHSig(sig, nsRevocation, rv.Bytes); err != nil {
			return nil, nil, refusePermanent("cosign", "cosignature %d of %s: %v", i+1, name, err)
		}
		if !rev.Keys[k.Fingerprint] {
			keys[k.Fingerprint] = true
		}
	}
	counted := sortedKeys(keys)
	if len(counted) < minSigners {
		return nil, counted, refusePermanent("threshold", "the revocation %s carries %d valid signature(s) of distinct, unrevoked keys (%s): a revocation needs %d, as a release does", name, len(counted), strings.Join(counted, " "), minSigners)
	}
	return rv, counted, nil
}

// rotation is how the candidate's docker/RELEASE_SIGNERS differs from the running clone's.
type rotation struct {
	Kind   string // "" (same file), addition, removal
	Said   string // the fingerprints added or removed, for the plan
	NewSHA string
}

// rotationOf is the rotation rule of kit_update.sh (the two shapes, whole key lines only) and two rules of
// this tool: the candidate's file parses strictly and can vouch for a release by itself (signersShort), and a
// removal keeps at least minSigners of the keys that vouch for this release, each still allowed to sign or
// cosign one.
func rotationOf(name string, cur, cand []byte, tagKey string, vouching []string) (*rotation, *refusal) {
	rot := &rotation{NewSHA: sha256Hex(cand)}
	if rot.NewSHA == sha256Hex(cur) {
		return rot, nil
	}
	oldKeys, newKeys := keyLines(cur), keyLines(cand)
	if len(newKeys) == 0 {
		return nil, refusePermanent("signers-rotation", "the docker/RELEASE_SIGNERS of %s names no key: a tree that could verify no release is not moved to", name)
	}
	if extra := changedBeyondKeys(cur, cand); len(extra) > 0 {
		if len(extra) > 6 {
			extra = extra[:6]
		}
		return nil, refusePermanent("signers-rotation", "the docker/RELEASE_SIGNERS of %s changes more than whole key lines (- is a line of this kit's file, + a line of the candidate's): %s;. A key kept with other options, a changed comment on a key line, or a line that is not a key line is a change of trust root, and stays a gesture on the machine", name, strings.Join(extra, ";"))
	}
	missing, added := linesAbsent(oldKeys, newKeys), linesAbsent(newKeys, oldKeys)
	fps := func(ls []string) string {
		var out []string
		for _, l := range ls {
			if fp := fingerprintOfKeyLine(l); fp != "" {
				out = append(out, fp+" "+strings.Fields(l)[0])
			}
		}
		return strings.Join(out, " ")
	}
	newFPs := map[string]bool{}
	for _, l := range newKeys {
		if fp := fingerprintOfKeyLine(l); fp != "" {
			newFPs[fp] = true
		}
	}
	switch {
	case len(missing) == 0:
		rot.Kind = "addition"
		rot.Said = fps(added)
		if len(added) == 0 {
			rot.Said = "(none: only comments or blank lines differ)"
		}
	case len(added) == 0 && tagKey != "" && newFPs[tagKey]:
		rot.Kind = "removal"
		rot.Said = fps(missing)
	default:
		return nil, refusePermanent("signers-rotation", "the docker/RELEASE_SIGNERS of %s is neither this kit's file nor a rotation it follows by itself (lines added and none removed; or lines removed, none added, the signing key kept). Added: %s; removed: %s; signed by %s. Compare the fingerprints with the ones the project announced, then move the kit by hand with deploy/join.sh --accept-new-signers", name, fps(added), fps(missing), tagKey)
	}
	set, err := parseSigners(cand)
	if err != nil {
		return nil, refusePermanent("signers-strict", "the docker/RELEASE_SIGNERS of %s is not a file this tool verifies with: %v", name, err)
	}
	if why := signersShort(set, minSigners); why != "" {
		return nil, refusePermanent("signers-strict", "the docker/RELEASE_SIGNERS of %s %s: a kit on that tree could apply no release by itself", name, why)
	}
	if rot.Kind == "removal" {
		kept := 0
		for _, fp := range vouching {
			if set.allowsFingerprint(fp, nsGit, nsStatement) {
				kept++
			}
		}
		if kept < minSigners {
			return nil, refusePermanent("signers-strict", "%s removes key(s) from docker/RELEASE_SIGNERS and keeps %d of the keys that vouch for it: a removal keeps at least %d of them", name, kept, minSigners)
		}
	}
	return rot, nil
}

// effectiveUrgency: a release that changes the signers file is never urgent, whatever its statement says.
func effectiveUrgency(st *statement, rot *rotation) bool {
	return st != nil && st.Urgent && (rot == nil || rot.Kind == "")
}
