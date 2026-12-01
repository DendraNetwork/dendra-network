package main

// The search for a release, hardened against a forge account that can push tags but holds no key
// (finding M1 of the kit security audit) and, at a threshold of two, against one stolen key:
//   - every tag is fetched by its object, into a namespace of this tool only (refs/dendra-updater/), and
//     the object fetched must be the one ls-remote published: a tag moved or squatted under a name is
//     judged as the object it is now, and never blocks a release signed under another object;
//   - no tag stops the search, or yields "nothing to do", before its signature and its threshold hold:
//     an unsigned tag on the commit the kit runs, or on an older tree, is refused and the next one read;
//   - no file of a tag's tree is read before its signature and its threshold hold: a tree git cannot read
//     is only ever read under the project's keys, and a tree entry that is not a regular file is refused
//     for good, never a failed read;
//   - a refusal is kept under what it depends on (depOf): the object alone, or with this clone's signers
//     file and the revocations followed, or with the tree the clone sits on as well. It is forgotten once
//     origin no longer publishes the object, or once what it depends on changed: the fetch budget of a pass
//     is never spent twice on the same refusal, and an update of the kit does not read the junk again;
//   - a failed read of git is never a refusal kept: the tag is read again at the next pass, and the pass
//     answers not measured;
//   - every revocation tag is read, in the order of its number, under the same threshold as a release;
//     a pass that could not read them all applies and stages nothing (it closes, it never opens). A
//     revocation name on an object that is not an annotated tag is a refusal kept, never a read that fails.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// What a kept refusal depends on.
const (
	depObject = "object" // the tag object alone
	depTrust  = "trust"  // the object, this clone's docker/RELEASE_SIGNERS and the revocations followed
	depTree   = "tree"   // the same, and the tree the clone sits on
)

// depOf names what a refusal of that key depends on. A key not named here depends on the most.
func depOf(key string) string {
	switch key {
	case "not-annotated", "header", "sig-format", "statement", "revocation", "gates", "version", "version-source":
		return depObject
	case "sig-verify", "cosign", "threshold", "revoked-tag", "signers-rotation", "signers-strict":
		return depTrust
	}
	return depTree
}

// errNotRegular is a tree entry that is not a regular file (a gitlink, a symbolic link, a tree): unreadable
// by nature, so a refusal of the tag, never a read to try again.
var errNotRegular = errors.New("not a regular file")

const (
	privateNS = "refs/dendra-updater/"
	// maxRevocationFetchPerPass bounds the revocation tags fetched by one pass, in batches as the
	// releases (fetchBatch); those left unread close the pass, and the next pass goes on reading.
	maxRevocationFetchPerPass = 1024
)

func candRef(name string) string { return privateNS + "cand/" + name }
func revRef(name string) string  { return privateNS + "rev/" + name }

// transient marks a refusal that is a failed read, never kept and not measured.
func transient(key, format string, a ...any) *refusal {
	return &refusal{Key: key, Why: fmt.Sprintf(format, a...)}
}

// prefetch fetches tags into refOf(name) in one git fetch, and notes which of their refs hold the object
// origin published (prefetched): fetchObject reads those without a fetch of its own. A batch git refuses as a
// whole (a name deleted since ls-remote) leaves its tags to fetchObject, one by one (suite s12).
func (r *runner) prefetch(tags []remoteTag, refOf func(string) string) {
	if r.prefetched == nil {
		r.prefetched = map[string]string{}
	}
	if len(tags) == 0 {
		return
	}
	args := []string{"fetch", "--no-tags", "origin"}
	want := map[string]string{}
	for _, t := range tags {
		args = append(args, "+refs/tags/"+t.Name+":"+refOf(t.Name))
		want[refOf(t.Name)] = t.Obj
		r.prefetched[refOf(t.Name)] = ""
	}
	if !r.git(args...).ok() {
		return
	}
	held := r.git("for-each-ref", "--format=%(objectname) %(refname)", privateNS)
	for _, l := range strings.Split(held.text(), "\n") {
		obj, ref, ok := strings.Cut(l, " ")
		if ok && want[ref] != "" && want[ref] == obj {
			r.prefetched[ref] = obj
		}
	}
}

// batchFrom is the next batch to prefetch: the tags of rest not tried yet that pass keeps, at most left.
func (r *runner) batchFrom(rest []remoteTag, refOf func(string) string, keep func(remoteTag) bool, left int) []remoteTag {
	var b []remoteTag
	for _, t := range rest {
		if len(b) >= fetchBatch || len(b) >= left {
			break
		}
		if _, tried := r.prefetched[refOf(t.Name)]; tried || !keep(t) {
			continue
		}
		b = append(b, t)
	}
	return b
}

// dropPrivateRefs deletes what the batches fetched and no evaluation read: nothing of a pass stays under
// refs/dendra-updater/.
func (r *runner) dropPrivateRefs() {
	held := r.git("for-each-ref", "--format=%(refname)", privateNS)
	var del strings.Builder
	for _, ref := range strings.Split(held.text(), "\n") {
		if ref != "" {
			del.WriteString("delete " + ref + "\n")
		}
	}
	if del.Len() > 0 {
		runCmd(r.k.Repo, []byte(del.String()), 10*time.Minute, "git", "update-ref", "--stdin")
	}
	r.prefetched = nil
}

// fetchObject fetches refs/tags/<name> of origin into ref, and checks that it holds obj. A ref a batch
// already fetched with obj is read as it is.
func (r *runner) fetchObject(name, ref, obj string) *refusal {
	if got, tried := r.prefetched[ref]; tried {
		delete(r.prefetched, ref)
		if got == obj {
			return nil
		}
	}
	fe := r.git("fetch", "--no-tags", "origin", "+refs/tags/"+name+":"+ref)
	if !fe.ok() {
		var kept []string
		for _, l := range strings.Split(fe.both(), "\n") {
			if !strings.HasPrefix(l, "From ") {
				kept = append(kept, l)
			}
		}
		return transient("fetch", "the tag %s could not be fetched; it is read again at the next pass. git said: %s", name, firstLines(strings.Join(kept, "\n"), 3))
	}
	got := r.git("rev-parse", "-q", "--verify", ref)
	if !got.ok() || got.text() != obj {
		r.git("update-ref", "-d", ref)
		return transient("fetch", "the tag %s moved on origin while this pass read it (published %s, fetched %s); it is read again at the next pass.", name, obj, orQ(got.text()))
	}
	return nil
}

// treeFile reads a file of a ref's tree: (content, present, read error). An entry that is not a regular
// file answers present and errNotRegular.
func (r *runner) treeFile(ref, path string) ([]byte, bool, error) {
	ls := r.git("ls-tree", ref, "--", path)
	if !ls.ok() {
		return nil, false, fmt.Errorf("git ls-tree %s -- %s failed (exit %d)", ref, path, ls.Code)
	}
	entry := strings.TrimSpace(string(ls.Out))
	if entry == "" {
		return nil, false, nil
	}
	if f := strings.Fields(entry); len(f) < 3 || (f[0] != "100644" && f[0] != "100755") || f[1] != "blob" {
		return nil, true, errNotRegular
	}
	sh := r.git("show", ref+":"+path)
	if !sh.ok() {
		return nil, true, fmt.Errorf("git show %s:%s failed (exit %d)", ref, path, sh.Code)
	}
	return sh.Out, true, nil
}

// revHash names the set of revocations a refusal was judged under.
func revHash(rev revocationSet) string {
	var all []string
	for t := range rev.Tags {
		all = append(all, "tag "+t)
	}
	for k := range rev.Keys {
		all = append(all, "key "+k)
	}
	sort.Strings(all)
	h := sha256.Sum256([]byte(strings.Join(all, "\n")))
	return hex.EncodeToString(h[:8])
}

// refusalKey is the key of a refusal of obj that depends on dep.
func (r *runner) refusalKey(obj, dep string, rev revocationSet) string {
	switch dep {
	case depObject:
		return "object " + obj
	case depTrust:
		return "trust " + obj + " " + r.sigSHA + " " + revHash(rev)
	}
	return "tree " + obj + " " + r.head + " " + r.sigSHA + " " + revHash(rev)
}

// keptRefusal is the refusal of obj kept in m that still holds, whatever it depends on.
func (r *runner) keptRefusal(m map[string]cachedRefusal, obj string, rev revocationSet) (cachedRefusal, bool) {
	for _, dep := range []string{depObject, depTrust, depTree} {
		if c, ok := m[r.refusalKey(obj, dep, rev)]; ok {
			return c, true
		}
	}
	return cachedRefusal{}, false
}

// keep records a refusal of obj under what it depends on; signed: a refusal of a project release.
func (r *runner) keep(m map[string]cachedRefusal, t remoteTag, ref *refusal, rev revocationSet, signed bool) {
	dep := depOf(ref.Key)
	m[r.refusalKey(t.Obj, dep, rev)] = cachedRefusal{Obj: t.Obj, Tag: t.Name, Key: ref.Key, Why: ref.Why, Dep: dep, Signed: signed, When: r.now().UTC()}
}

// stillHolds tells prune whether a kept refusal is keyed by what it depends on now.
func (r *runner) stillHolds(key string, c cachedRefusal) bool {
	return c.Dep != "" && key == r.refusalKey(c.Obj, c.Dep, r.st.revocations())
}

// search walks the release tags from the newest down (M1).
func (r *runner) search() *outcome {
	lsr := r.git("ls-remote", "--tags", "origin")
	if !lsr.ok() {
		return r.unmeasured("ls-remote", fmt.Sprintf("origin did not answer git ls-remote (exit %d): whether a newer release exists is unknown.", lsr.Code))
	}
	releases, revokes := parseRemoteTags(string(lsr.Out))
	published := map[string]bool{}
	for _, t := range append(append([]remoteTag{}, releases...), revokes...) {
		published[t.Obj] = true
	}
	defer func() { r.st.prune(published, r.stillHolds) }()
	defer r.dropPrivateRefs()
	if closed := r.readRevocations(revokes); closed != "" {
		return r.unmeasured("revocations", closed+": nothing is applied or staged until every revocation is read.")
	}
	if len(releases) == 0 {
		return r.done("no-release", "origin publishes no release tag of the form vMAJOR.MINOR.PATCH: nothing to update to.")
	}
	rev := r.st.revocations()
	var chosen, staged *candidate
	var stopSay string
	fetched := 0
	// read stays true while every tag of origin below the first one read is judged in this pass; the fetch budget
	// turns it false.
	read := true
	uncached := func(t remoteTag) bool { _, ok := r.keptRefusal(r.st.Refused, t.Obj, rev); return !ok }
	for idx, t := range releases {
		if c, ok := r.keptRefusal(r.st.Refused, t.Obj, rev); ok {
			r.refused = append(r.refused, refusedTag{Tag: t.Name, Key: c.Key, Why: c.Why, Cached: true, Signed: c.Signed})
			continue
		}
		if fetched >= maxFetchPerPass {
			r.say(fmt.Sprintf("[updater] %d tags were fetched by this pass, the bound: the tags from %s down wait for the next pass.", fetched, t.Name))
			r.refused = append(r.refused, refusedTag{Tag: t.Name, Key: "unmeasured:budget", Why: "the fetch budget of this pass was spent on higher tags; read at the next pass"})
			read = false
			break
		}
		if _, tried := r.prefetched[candRef(t.Name)]; !tried {
			r.prefetch(r.batchFrom(releases[idx:], candRef, uncached, maxFetchPerPass-fetched), candRef)
		}
		fetched++
		ev := r.evaluate(t, rev)
		switch ev.Kind {
		case evNothing:
			stopSay = ev.Say
		case evRefused:
			r.refused = append(r.refused, refusedTag{Tag: t.Name, Key: ev.Ref.Key, Why: ev.Ref.Why, Signed: ev.Signed})
			r.say(fmt.Sprintf("[updater] %s refused: %s", t.Name, ev.Ref.Why))
			if ev.Ref.Permanent {
				r.keep(r.st.Refused, t, ev.Ref, rev, ev.Signed)
			}
			if ev.Code == codeUnmeasured {
				r.refused[len(r.refused)-1].Key = "unmeasured:" + ev.Ref.Key
			}
			continue
		case evStage:
			// The release of the lowest higher epoch, and of that epoch the newest tag, the first one read since
			// the tags come down from the highest (G34 c). The halt that comes first is the plan of that epoch:
			// node_upgrade_watch.sh switches only to a staged tree that registers the halting plan, and the
			// binary of an epoch further on applies no state of this one (chain/app/epoch_guard.go). A kit
			// two epochs behind therefore moves one epoch at a time, and stages the next once it runs this one.
			if c := ev.Cand; staged == nil || c.Epoch < staged.Epoch {
				staged = &c
			}
			continue
		case evUpdate:
			c := ev.Cand
			chosen = &c
		}
		break
	}
	if len(r.refused) > 0 && (chosen != nil || staged != nil) {
		r.say(fmt.Sprintf("[updater] note: %d higher tag(s) refused (the newest: %s, %s); the newest tag that passes every bound is followed.", len(r.refused), r.refused[0].Tag, r.refused[0].Why))
	}
	// A pass the budget stopped has not read the tags under the last one it fetched, where a release of an epoch
	// between this clone's and the staged one may sit. Only the epoch right above this clone's is then known to be
	// the lowest; another is not staged until a pass reads down to this clone's epoch.
	if staged != nil && !read && staged.Epoch > r.epochNow+1 {
		why := fmt.Sprintf("%s is a release of epoch %d, and this pass stopped before reading the tags under it, where a release of an epoch between %d and %d, whose plan halts the chain first, may sit: nothing is staged until a pass reads them.", staged.Tag, staged.Epoch, r.epochNow, staged.Epoch)
		r.say("[updater] " + why)
		return r.unmeasured("stage-unread", why)
	}
	var stageOut *outcome
	if staged != nil {
		stageOut = r.stageRelease(staged)
	}
	if chosen != nil {
		return r.applyCandidate(chosen)
	}
	if stageOut != nil {
		return stageOut
	}
	if len(r.refused) > 0 {
		var unmeasured, signedRef *refusedTag
		for i := range r.refused {
			if unmeasured == nil && strings.HasPrefix(r.refused[i].Key, "unmeasured:") {
				unmeasured = &r.refused[i]
			}
			if signedRef == nil && r.refused[i].Signed {
				signedRef = &r.refused[i]
			}
		}
		// A clone on a verified release is up to date when every tag refused above it is one that anyone
		// who pushes tags can make (no signature of an unrevoked key of the file), or a release the
		// project revoked: the refusals are noted, the answer is 0. A release of the project refused above
		// it (signed by an unrevoked key of the file) stays a refusal, 2; a tag above it that could not be
		// read leaves "newer?" unknown, 3.
		if stopSay != "" && unmeasured == nil && signedRef == nil {
			r.say(fmt.Sprintf("[updater] note: %d higher tag(s) refused, none reached the threshold of the keys (the newest: %s, %s).", len(r.refused), r.refused[0].Tag, r.refused[0].Why))
			return r.done("nothing-newer", stopSay)
		}
		top := r.refused[0]
		code := codeRefused
		if unmeasured != nil {
			top, code = *unmeasured, codeUnmeasured
		} else if signedRef != nil {
			top = *signedRef
		}
		r.say("[updater] the newest release tag is refused, and no lower tag passes: nothing moved.")
		return &outcome{code, strings.TrimPrefix(top.Key, "unmeasured:"), top.Why}
	}
	if stopSay == "" {
		stopSay = "no release tag passes: nothing to do."
	}
	return r.done("nothing-newer", stopSay)
}

// evaluate judges one published tag. The order matters: the object is fetched and read, its signature
// and its threshold are verified, and only then is its tree read, and may decide anything (the same tree,
// an older kit, another epoch). A read that fails is not measured and kept nowhere; a refusal of the
// object is kept (search).
func (r *runner) evaluate(t remoteTag, rev revocationSet) evaluation {
	name, ref := t.Name, candRef(t.Name)
	signed := false // set once an unrevoked key of the file signed it: a refusal from then on is of a project release
	refused := func(ref *refusal) evaluation {
		return evaluation{Kind: evRefused, Ref: ref, Code: codeRefused, Signed: signed}
	}
	unread := func(why string) evaluation {
		return evaluation{Kind: evRefused, Ref: transient("read", "%s: %s; it is read again at the next pass", name, why), Code: codeUnmeasured}
	}
	if fr := r.fetchObject(name, ref, t.Obj); fr != nil {
		return evaluation{Kind: evRefused, Ref: fr, Code: codeUnmeasured}
	}
	defer r.git("update-ref", "-d", ref)
	kind := r.git("cat-file", "-t", ref)
	if !kind.ok() {
		return unread("its object type could not be read")
	}
	if kind.text() != "tag" {
		return refused(refusePermanent("not-annotated", "%s is not an annotated tag: it carries no signature to verify.", name))
	}
	rawRes := r.git("cat-file", "tag", ref)
	if !rawRes.ok() {
		return unread("its tag object could not be read")
	}
	obj, err := parseTagObject(rawRes.Out)
	if err != nil || !obj.namesItself(name) {
		return refused(refusePermanent("header", "the tag object published as %s does not name itself as a release tag of a commit: the signed object of another release under a newer name is not followed.", name))
	}
	cr := r.git("rev-parse", "-q", "--verify", ref+"^{commit}")
	commit := cr.text()
	if !cr.ok() || commit == "" {
		return unread("its commit could not be read")
	}
	// The signature and the threshold, on the tag object and its statement alone: no file of the tree is
	// read before they hold.
	signer, sref := tagSignature(obj, name, r.signers)
	if sref != nil {
		return refused(sref)
	}
	// A tag that an unrevoked key of the file signed is the project's, and no one else can make it: a refusal
	// from here on (a cosignature under the wrong namespace, one key short of the threshold, a gate) answers
	// code 2, never "up to date" (third review, R2). A release the project revoked stays its own gesture.
	signed = !rev.Keys[signer.Fingerprint] && !rev.Tags[name]
	tr, tref := statementTrust(obj, name, commit, r.signers, signer, rev)
	if tref != nil {
		return refused(tref)
	}
	// From here on the threshold holds: its tree may be read, and may decide.
	kvb, kvOK, err1 := r.treeFile(ref, "docker/KIT_VERSION")
	ceb, ceOK, err2 := r.treeFile(ref, "docker/CONSENSUS_EPOCH")
	natural := errors.Is(err1, errNotRegular) || errors.Is(err2, errNotRegular)
	if !natural && (err1 != nil || err2 != nil) {
		return unread("its gates could not be read")
	}
	kvs, ces := gate(string(kvb)), gate(string(ceb))
	kit, e1 := strconv.ParseInt(kvs, 10, 64)
	epoch, e2 := strconv.ParseInt(ces, 10, 64)
	if natural || !kvOK || !ceOK || kvs == "" || ces == "" || e1 != nil || e2 != nil {
		return refused(refusePermanent("gates", "the gates of %s (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) cannot be read from its tree.", name))
	}
	if gref := statementGates(tr.Statement, name, commit, kit, epoch); gref != nil {
		return refused(gref)
	}
	if commit == r.head {
		r.tagNow = name
		return evaluation{Kind: evNothing, Say: fmt.Sprintf("this clone already carries the tree of %s, verified: nothing to do.", name)}
	}
	class := gateClass(r.kitNow, r.epochNow, r.epochNowText, kit, epoch, ces)
	if class == "lower-epoch" {
		return refused(refusePermanent("epoch", "%s changes the network rules this clone runs: that is a new node binary and a governed upgrade, never an automatic act. Read the announcement of %s and the runbook before moving.", name, name))
	}
	if class == "not-newer" {
		return evaluation{Kind: evNothing, Say: fmt.Sprintf("the newest verified release %s carries no newer kit than this clone: nothing newer to move to.", name)}
	}
	stage := class == "stage"
	verb, vOK, verr := r.treeFile(ref, "VERSION")
	if verr != nil && !errors.Is(verr, errNotRegular) {
		return unread("its VERSION could not be read")
	}
	ver := strings.ReplaceAll(string(verb), "\r", "")
	if verr != nil || !vOK || ver == "" {
		return refused(refusePermanent("version", "%s carries no VERSION file: not a tree the generator published.", name))
	}
	vfield := func(k string, digits bool) string {
		for _, l := range strings.Split(ver, "\n") {
			if strings.HasPrefix(l, k+"=") {
				v := l[len(k)+1:]
				if digits {
					return gate(v)
				}
				return v
			}
		}
		return ""
	}
	vKit, vEpoch, vSrc := vfield("kit_version", true), vfield("consensus_epoch", true), vfield("source_commit", false)
	if vKit != kvs || vEpoch != ces {
		return refused(refusePermanent("version", "the VERSION of %s (kit_version=%s consensus_epoch=%s) disagrees with its gates (kit_version=%s consensus_epoch=%s): not a tree the generator certified.", name, orQ(vKit), orQ(vEpoch), kvs, ces))
	}
	if !hex40RE.MatchString(vSrc) {
		return refused(refusePermanent("version-source", "the VERSION of %s names no committed source (source_commit=%s; the generator writes the 40 hexadecimal digits of the last commit that touched the published content): refused even under a good signature.", name, orAbsent(vSrc)))
	}
	candSigners, sOK, serr := r.treeFile(ref, "docker/RELEASE_SIGNERS")
	if errors.Is(serr, errNotRegular) {
		return refused(refusePermanent("signers-rotation", "the docker/RELEASE_SIGNERS of %s is not a regular file: the join from its tree could verify no release.", name))
	}
	if serr != nil {
		return unread("its docker/RELEASE_SIGNERS could not be read")
	}
	if !sOK {
		return refused(refusePermanent("signers-rotation", "%s carries no docker/RELEASE_SIGNERS: the join from its tree could verify no release and would refuse it (deploy/join.sh::verify_release_signers).", name))
	}
	rot, rref := rotationOf(name, r.signersRaw, candSigners, signer.Fingerprint, tr.Keys)
	if rref != nil {
		return refused(rref)
	}
	c := candidate{Tag: name, Commit: commit, Obj: t.Obj, Kit: kit, Epoch: epoch, VSrc: vSrc, VKey: signer.Fingerprint, Trust: tr, Rot: rot}
	if stage && !r.rr.OwnNode {
		after, height, xref, code := r.remoteUpgrade(name, ref)
		if xref != nil {
			return evaluation{Kind: evRefused, Ref: xref, Code: code, Signed: true}
		}
		c.AfterUp, c.AfterHt = after, height
	}
	// The verified object is kept as the clone's tag of that name, the one a checkout, the stage and
	// node_upgrade_watch.sh read: a tag of that name the clone held before (a squat, an older object) is
	// replaced by the object verified here.
	if u := r.git("update-ref", "refs/tags/"+name, t.Obj); !u.ok() {
		return unread("the verified object could not be kept as refs/tags/" + name)
	}
	if stage && r.rr.OwnNode {
		return evaluation{Kind: evStage, Cand: c}
	}
	return evaluation{Kind: evUpdate, Cand: c}
}

// readRevocations reads every revocation tag origin publishes, in the order of its number, each under
// the threshold of a release (revocationTrust). It answers why the pass closes, or "".
func (r *runner) readRevocations(tags []remoteTag) string {
	sort.Slice(tags, func(i, j int) bool {
		a, _ := strconv.ParseUint(strings.TrimPrefix(tags[i].Name, "revoke-"), 10, 64)
		b, _ := strconv.ParseUint(strings.TrimPrefix(tags[j].Name, "revoke-"), 10, 64)
		if a != b {
			return a < b
		}
		return tags[i].Name < tags[j].Name
	})
	fetched := 0
	for i, t := range tags {
		if r.st.hasRevocation(t.Obj) {
			continue
		}
		rev := r.st.revocations()
		if _, ok := r.keptRefusal(r.st.RevRefused, t.Obj, rev); ok {
			continue
		}
		if fetched >= maxRevocationFetchPerPass {
			return fmt.Sprintf("%d revocation tag(s) are not read yet (this pass read %d, its bound)", len(tags)-i, fetched)
		}
		if _, tried := r.prefetched[revRef(t.Name)]; !tried {
			unread := func(u remoteTag) bool {
				_, ok := r.keptRefusal(r.st.RevRefused, u.Obj, rev)
				return !ok && !r.st.hasRevocation(u.Obj)
			}
			r.prefetch(r.batchFrom(tags[i:], revRef, unread, maxRevocationFetchPerPass-fetched), revRef)
		}
		fetched++
		ref := revRef(t.Name)
		if fr := r.fetchObject(t.Name, ref, t.Obj); fr != nil {
			return "the revocation " + t.Name + " could not be read (" + fr.Why + ")"
		}
		// The type first: a revocation name on a lightweight tag or on a blob is a refusal kept, and only
		// a failure of git leaves the revocation unread.
		kind := r.git("cat-file", "-t", ref)
		var raw result
		if kind.ok() && kind.text() == "tag" {
			raw = r.git("cat-file", "tag", ref)
		}
		r.git("update-ref", "-d", ref)
		if !kind.ok() {
			return "the revocation " + t.Name + " could not be read (its object type)"
		}
		var rv *revocation
		var rref *refusal
		if kind.text() != "tag" {
			rref = refusePermanent("not-annotated", "the tag %s is not an annotated tag (its object is a %s): it carries no signature, and revokes nothing", t.Name, kind.text())
		} else if !raw.ok() {
			return "the revocation " + t.Name + " could not be read (its tag object)"
		} else if obj, err := parseTagObject(raw.Out); err != nil || !hasHeader(obj, "tag", t.Name) {
			rref = refusePermanent("header", "the tag %s is not a revocation this tool reads (its header does not name it)", t.Name)
		} else {
			rv, _, rref = revocationTrust(obj, t.Name, r.signers, rev)
		}
		if rref != nil {
			r.keep(r.st.RevRefused, t, rref, rev, false)
			r.say(fmt.Sprintf("[updater] the revocation %s is not followed: %s", t.Name, rref.Why))
			continue
		}
		r.st.Revoked = append(r.st.Revoked, revokedEntry{From: t.Name, Obj: t.Obj, Tags: rv.Tags, Keys: rv.Keys})
		r.say(fmt.Sprintf("[updater] revocation %s followed and kept: tags %s, keys %s.", t.Name, orNone(strings.Join(rv.Tags, " ")), orNone(strings.Join(rv.Keys, " "))))
	}
	return ""
}
