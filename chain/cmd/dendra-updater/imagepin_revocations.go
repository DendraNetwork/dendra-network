package main

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// imagePinRevocations reads the signed revocations of the clone kit for image-pin (G33, R115): every ref
// refs/tags/revoke-<n> it holds, in the order of its number, each followed under the threshold of a release
// against the revocations followed before it (trust.go::revocationTrust), as search.go::runner.readRevocations
// follows origin's. It answers the set followed and, for each tag and key it revokes, the revocation that named
// it first. A revocation that is not an annotated tag naming itself, or that does not verify, is not followed.
// kit must be the root of a clone: git -C run in a directory inside a clone reads that clone.
func imagePinRevocations(kit string, set *signerSet) (revocationSet, map[string]string, *pinFail) {
	rev := newRevocationSet()
	from := map[string]string{}
	abs, err := filepath.Abs(kit)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return rev, from, pinUnmeasured("the clone %s cannot be read, so its signed revocations are not known: %v", kit, err)
	}
	top := gitIn(abs, "rev-parse", "--show-toplevel")
	if !top.ok() {
		return rev, from, pinUnmeasured("%s is not the root of a git clone (%s), so its signed revocations are not known: pass the root of the installed kit's clone as --kit", kit, firstLines(top.both(), 1))
	}
	if topPath, err := filepath.EvalSymlinks(top.text()); err != nil || topPath != abs {
		return rev, from, pinUnmeasured("%s is not the root of a git clone (the clone it sits in is %s), so its signed revocations are not known: pass the root of the installed kit's clone as --kit", kit, top.text())
	}
	list := gitIn(abs, "for-each-ref", "--format=%(objecttype) %(refname:strip=2)", "refs/tags/revoke-*")
	if !list.ok() {
		return rev, from, pinUnmeasured("the revocation tags of %s cannot be listed: %s", kit, firstLines(list.both(), 1))
	}
	type revTag struct {
		n         uint64
		name, typ string
	}
	var tags []revTag
	for _, l := range strings.Split(list.text(), "\n") {
		typ, name, ok := strings.Cut(l, " ")
		if !ok || !revocationTagRE.MatchString(name) {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimPrefix(name, "revoke-"), 10, 64)
		if err != nil {
			continue
		}
		tags = append(tags, revTag{n, name, typ})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].n < tags[j].n })
	for _, t := range tags {
		// A revocation name on a lightweight tag carries no signature and revokes nothing.
		if t.typ != "tag" {
			continue
		}
		raw := gitIn(abs, "cat-file", "tag", "refs/tags/"+t.name)
		if !raw.ok() {
			return rev, from, pinUnmeasured("the revocation %s of %s cannot be read: %s", t.name, kit, firstLines(raw.both(), 1))
		}
		obj, err := parseTagObject(raw.Out)
		if err != nil || !hasHeader(obj, "tag", t.name) {
			continue
		}
		rv, _, ref := revocationTrust(obj, t.name, set, rev)
		if ref != nil {
			continue
		}
		for _, x := range rv.Tags {
			if !rev.Tags[x] {
				rev.Tags[x], from[x] = true, t.name
			}
		}
		for _, x := range rv.Keys {
			if !rev.Keys[x] {
				rev.Keys[x], from[x] = true, t.name
			}
		}
	}
	return rev, from, nil
}
