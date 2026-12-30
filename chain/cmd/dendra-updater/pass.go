package main

// One pass: the order of deploy/mainnet-miner/kit_update.sh, refusal for refusal, with three changes
// that are the point of this tool. A release needs minSigners signatures (trust.go); the newest release tag
// that passes every bound is taken, and the higher ones refused are recorded and shown instead of
// freezing the kit (finding M1 of the kit security audit); a release of a higher epoch is staged and the
// search goes on for the newest release of the running epoch. A release that passes waits for its delay
// and its offset (schedule.go) before it moves the clone.

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Exit codes, three answers and never two, as kit_update.sh gives them.
const (
	codeOK         = 0 // nothing to do, or updated and the miner answered
	codeFailed     = 1 // the update failed (rolled back; the log says whether the rollback worked)
	codeRefused    = 2 // refused by a bound, nothing moved
	codeUnmeasured = 3 // not measured, nothing moved
)

// maxFetchPerPass bounds the tags fetched by one pass, so that tags pushed in bulk cannot keep a pass
// busy; a refusal is cached under what it depends on (kitState.Refused, search.go::depOf) and not
// fetched again while that holds. They are fetched in batches of fetchBatch, one git fetch each
// (search.go::runner.prefetch): a first flood of junk tags costs one pass of reading, not one pass per 32
// tags (suite s12, R3 of the third review).
const (
	maxFetchPerPass = 1024
	fetchBatch      = 128
)

type outcome struct {
	Code int
	Key  string
	Why  string
}

type refusedTag struct {
	Tag    string `json:"tag"`
	Key    string `json:"key"`
	Why    string `json:"why"`
	Cached bool   `json:"cached,omitempty"`
	Signed bool   `json:"signed,omitempty"` // a release of the project (its signature and threshold held), refused
}

type runner struct {
	k       *kit
	mode    string // apply | plan | service
	stdout  io.Writer
	logPath string
	now     func() time.Time
	st      *kitState
	seed    []byte
	waitFn  func(time.Duration)

	head, branch, tagNow string
	kitNow, epochNow     int64
	epochNowText         string
	signersPath          string
	signersRaw           []byte
	signers              *signerSet
	sigSHA, sigRec       string
	rr                   *rerun
	afterUpgrade         string
	afterHeight          string

	// The release being applied.
	cand, candCommit, candObj string
	kitCand, epochCand        int64
	vSrc, vkey                string
	tr                        *trust
	rot                       *rotation
	urgent                    bool

	// What the pass found, for the status.
	refused []refusedTag
	stg     stageInfo
	// prefetched: the private refs a batch fetch tried, and the object each holds ("" when the batch failed).
	prefetched map[string]string
	doc        *statusDoc
}

func (r *runner) say(s string) {
	if r.stdout != nil {
		fmt.Fprintln(r.stdout, s)
	}
	if r.logPath != "" {
		appendLog(r.logPath, r.now().UTC().Format(time.RFC3339)+" "+s)
	}
}

func (r *runner) refuse(key, why string) *outcome {
	r.say("[updater] refused: " + why)
	r.say("[updater] nothing moved.")
	return &outcome{codeRefused, key, why}
}

func (r *runner) unmeasured(key, why string) *outcome {
	r.say("[updater] not measured: " + why)
	r.say("[updater] nothing moved.")
	return &outcome{codeUnmeasured, key, why}
}

func (r *runner) failed(key, why string) *outcome {
	r.say("[updater] FAILED: " + why)
	return &outcome{codeFailed, key, why}
}

func (r *runner) done(key, why string) *outcome {
	r.say("[updater] " + why)
	return &outcome{codeOK, key, why}
}

func (r *runner) git(args ...string) result { return gitIn(r.k.Repo, args...) }

func fileSHA(path string) (string, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), b, nil
}

func envWait(name string, def, max int) time.Duration {
	return time.Duration(boundedInt(os.Getenv(name), def, max)) * time.Second
}

// pass runs one pass under the kit's lock.
func (r *runner) pass() *outcome {
	r.say(fmt.Sprintf("== [updater] %s mode %s, clone %s ==", r.now().UTC().Format(time.RFC3339), r.mode, r.k.Repo))
	if _, err := os.Stat(r.k.env()); err != nil {
		return r.refuse("no-kit", fmt.Sprintf("no kit here (%s): nothing to update.", r.k.env()))
	}
	lk := &kitLock{Dir: r.k.lockDir(), Pid: os.Getpid()}
	waited, err := lk.acquire(envWait("DENDRA_KIT_UPDATE_LOCK_WAIT_S", 900, 86400), r.say)
	if err == errLockHeld {
		return r.refuse("lock", fmt.Sprintf("another run holds %s (kit_update.sh, node_upgrade_watch.sh or this tool, in progress), and this run waited %d s for it (DENDRA_KIT_UPDATE_LOCK_WAIT_S).", lk.Dir, int(waited.Seconds())))
	}
	if err != nil {
		return r.refuse("lock", err.Error())
	}
	defer lk.release()
	if waited >= time.Second {
		r.say(fmt.Sprintf("[updater] another run held %s: this run waited %d s for it, then took it.", lk.Dir, int(waited.Seconds())))
	}
	if lk.WasStale {
		r.say("[updater] a stale lock (its run is gone, or it is older than six hours) was taken over.")
	}
	return r.underLock()
}

func (r *runner) underLock() *outcome {
	switch auto := r.k.val("DENDRA_AUTO_UPDATE"); auto {
	case "0":
		r.doc.Switch = "off"
		return r.done("off", fmt.Sprintf("automatic update is off (DENDRA_AUTO_UPDATE=0 in %s): nothing is done. To turn it on: dendra-updater on, or bash %s/deploy/join.sh --auto-update with the options you used.", r.k.env(), r.k.Repo))
	case "", "1":
	default:
		return r.refuse("auto", fmt.Sprintf("DENDRA_AUTO_UPDATE=%s in %s is neither 0 nor 1.", auto, r.k.env()))
	}
	rr, ref := readRerun(r.k)
	if ref != nil {
		return r.refuse(ref.Key, ref.Why)
	}
	if r.k.project() == "" {
		return r.refuse("network", "the kit must record one DENDRA_NETWORK in its .env.")
	}
	r.rr = rr
	if rr.Note != "" {
		r.say(rr.Note)
	}
	if !have("git") {
		return r.unmeasured("tool", "git is not installed: without it no tag can be read and the clone cannot move.")
	}
	if o := r.readClone(); o != nil {
		return o
	}
	if m, ok := readMarker(r.k.pending()); ok {
		return r.resume(m)
	}
	if r.sigRec != "" && r.sigRec != r.sigSHA {
		return r.refuse("signers-record", fmt.Sprintf("docker/RELEASE_SIGNERS of this clone (sha256 %s) is not the file this kit recorded (%s): the trust root changed under the kit. deploy/join.sh --accept-new-signers records a new one on purpose; nothing is verified with a file the kit did not record.", r.sigSHA, r.sigRec))
	}
	if r.sigRec == "" {
		r.say(fmt.Sprintf("[updater] note: this kit recorded no signers file yet (DENDRA_RELEASE_SIGNERS_SHA256 absent); the clone's docker/RELEASE_SIGNERS (%s) is used, and deploy/join.sh records it at its next run.", r.sigSHA))
	}
	set, err := parseSigners(r.signersRaw)
	if err != nil {
		return r.refuse("signers-strict", fmt.Sprintf("this clone's docker/RELEASE_SIGNERS is not a file this tool verifies with: %v", err))
	}
	r.signers = set
	if set.distinctSigners() < minSigners {
		r.say(fmt.Sprintf("[updater] note: this clone's docker/RELEASE_SIGNERS names %d key(s); this tool applies a release only under %d signature(s) of distinct keys, so it applies nothing until the file names %d.", set.distinctSigners(), minSigners, minSigners))
	}
	r.stageCheck()
	if !r.rr.OwnNode && (r.stg.State == "ok" || r.stg.State == "incomplete") {
		r.stageDrop("this kit runs no node of its own (--remote-rpc in its recorded join), so no node of it runs the staged image; a release that changes the network rules is applied here once the chain answers its plan applied")
	}
	switch r.stg.State {
	case "removed":
		r.stageSay()
	case "ok", "incomplete":
		miss := ""
		if r.stg.State != "ok" {
			miss = ", its node image missing"
		}
		r.say(fmt.Sprintf("[updater] staged: %s%s, applied by node_upgrade_watch.sh at the halt of one of its plans (%s).", r.stg.Tag, miss, orNone(r.stg.Plans.Plans)))
	}
	at := r.tagNow
	if at == "" {
		at = "not at a release tag"
	}
	br := ""
	if r.branch != "" {
		br = " (branch " + r.branch + ")"
	}
	r.say(fmt.Sprintf("[updater] this clone: %s%s %s", at, br, r.head))
	return r.search()
}

func orNone(s string) string {
	if s == "" {
		return "none read"
	}
	return s
}

func (r *runner) readClone() *outcome {
	if !r.git("rev-parse", "--git-dir").ok() {
		return r.refuse("not-clone", fmt.Sprintf("%s is not a git clone: the kit cannot be moved to a tag.", r.k.Repo))
	}
	if dirty := r.git("status", "--porcelain", "--untracked-files=no").text(); dirty != "" {
		return r.refuse("dirty", "the clone carries local changes to tracked files; an update would carry or lose them: "+firstLines(dirty, 5))
	}
	r.head = r.git("rev-parse", "-q", "--verify", "HEAD").text()
	if r.head == "" {
		return r.refuse("no-head", "the clone has no readable HEAD.")
	}
	r.branch = r.git("symbolic-ref", "-q", "--short", "HEAD").text()
	// The release the clone sits on is the one this tool verified and applied (its record), never a name
	// read by git describe among the clone's tags, which a forge account can push; evaluate also names it
	// when the tag it verifies is the clone's own tree.
	if c := r.st.Current; c != nil && c.Commit == r.head {
		r.tagNow = c.Tag
	}
	kv, _ := os.ReadFile(filepath.Join(r.k.Repo, "docker", "KIT_VERSION"))
	ce, _ := os.ReadFile(filepath.Join(r.k.Repo, "docker", "CONSENSUS_EPOCH"))
	kvs, ces := gate(string(kv)), gate(string(ce))
	var e1, e2 error
	r.kitNow, e1 = strconv.ParseInt(kvs, 10, 64)
	r.epochNow, e2 = strconv.ParseInt(ces, 10, 64)
	if kvs == "" || ces == "" || e1 != nil || e2 != nil {
		return r.refuse("gates", "the gates of this clone (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) cannot be read.")
	}
	r.epochNowText = ces
	r.signersPath = filepath.Join(r.k.Repo, "docker", "RELEASE_SIGNERS")
	sha, raw, err := fileSHA(r.signersPath)
	if err != nil {
		return r.refuse("signers-absent", "docker/RELEASE_SIGNERS is absent from this clone: a release tag cannot be verified, and a signature is required before anything moves.")
	}
	r.sigSHA, r.signersRaw = sha, raw
	r.sigRec = r.k.val("DENDRA_RELEASE_SIGNERS_SHA256")
	r.rot = &rotation{NewSHA: sha}
	return nil
}

// resume is the interrupted update of kit_update.sh: the marker names the candidate, its commit, the
// tree the clone left and the signers record.
func (r *runner) resume(m marker) *outcome {
	if m["upgrade_plan"] != "" {
		joins := strings.Map(func(c rune) rune {
			if c >= '0' && c <= '9' {
				return c
			}
			return -1
		}, m["join_attempts"])
		if joins == "" {
			joins = "0"
		}
		return r.done("upgrade-in-progress", fmt.Sprintf("a governed upgrade to %s (plan %s, height %s) is in progress: node_upgrade_watch.sh finishes it, and nothing is rolled back past the halt. Nothing moved; its log is %s/node-upgrade-watch.log (joins run after the upgrade: %s).", orQ(m["candidate"]), m["upgrade_plan"], m["upgrade_height"], r.k.Dir, joins))
	}
	r.say(fmt.Sprintf("[updater] an update to %s was interrupted after its checkout (marker %s): the clone was moved and the join may not have run.", orQ(m["candidate"]), r.k.pending()))
	if m["candidate"] == "" || m["candidate_commit"] == "" || m["from"] == "" {
		return r.refuse("marker", fmt.Sprintf("the marker is unreadable (candidate, candidate_commit or from missing): finish by hand, then remove it. From %s: git checkout --detach refs/tags/<the candidate>, then %s; or git checkout kit-before-update, then the same re-run.", r.k.Repo, r.rr.Line))
	}
	if r.mode == "plan" {
		return r.done("plan", fmt.Sprintf("--plan: the next run without --plan replays the recorded join from %s when the clone sits on it, or brings the clone back to %s. Nothing moved.", m["candidate"], m["from"]))
	}
	if a := m["after_upgrade"]; a != "" && !planNameRE.MatchString(a) {
		return r.refuse("marker", "the marker names an upgrade plan outside the alphabet of a plan name (after_upgrade): finish by hand, then remove it.")
	}
	r.cand, r.candCommit, r.head, r.branch, r.sigRec = m["candidate"], m["candidate_commit"], m["from"], m["branch"], m["signers_record"]
	r.rot = &rotation{Kind: m["rotation"], NewSHA: m["signers_new"]}
	if r.rot.NewSHA == "" {
		r.rot.NewSHA = r.sigSHA
	}
	r.afterUpgrade = m["after_upgrade"]
	if r.git("rev-parse", "-q", "--verify", "HEAD").text() == r.candCommit {
		r.say(fmt.Sprintf("[updater] the clone sits on %s: replaying the recorded join from it, as the interrupted run would have.", r.cand))
		return r.replayAndJudge()
	}
	return r.rollback("the clone sits on neither " + r.cand + " nor the tree it left")
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// remoteTag is one release tag origin publishes.
type remoteTag struct {
	Name, Obj string
}

// Tag numbers have no leading zeros or upper bound. Compare digits without narrowing them.
func compareDecimal(a, b string) int {
	if order := cmp.Compare(len(a), len(b)); order != 0 {
		return order
	}
	return strings.Compare(a, b)
}

func compareRelease(a, b string) int {
	a, b = a[1:], b[1:]
	for range 3 {
		x, restA, _ := strings.Cut(a, ".")
		y, restB, _ := strings.Cut(b, ".")
		if order := compareDecimal(x, y); order != 0 {
			return order
		}
		a, b = restA, restB
	}
	return 0
}

func earlierRevocation(a, b string) bool {
	return compareDecimal(strings.TrimPrefix(a, "revoke-"), strings.TrimPrefix(b, "revoke-")) < 0
}

func parseRemoteTags(lsr string) (releases, revokes []remoteTag) {
	for _, l := range strings.Split(lsr, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.HasPrefix(f[1], "refs/tags/") {
			continue
		}
		name := strings.TrimPrefix(f[1], "refs/tags/")
		if releaseTagRE.MatchString(name) {
			releases = append(releases, remoteTag{Name: name, Obj: f[0]})
		} else if revocationTagRE.MatchString(name) {
			revokes = append(revokes, remoteTag{Name: name, Obj: f[0]})
		}
	}
	sort.Slice(releases, func(i, j int) bool {
		return compareRelease(releases[i].Name, releases[j].Name) > 0
	})
	return releases, revokes
}

// verdict kinds of one candidate.
const (
	evNothing = iota // nothing newer from here down: the search ends
	evRefused        // refused: the next lower tag is tried
	evUpdate         // passes: applied (after its delay)
	evStage          // a higher epoch that passes: staged, the search goes on
)

type evaluation struct {
	Kind int
	Ref  *refusal
	Code int // the code of a refusal: 2, or 3 for a refusal that is not measured
	// Signed: the refusal came once the tag's signature and threshold held, so it refuses a release of
	// the project, not a tag anyone who pushes could make.
	Signed bool
	Say    string
	Cand   candidate
}

type candidate struct {
	Tag, Commit, Obj string
	Kit, Epoch       int64
	VSrc, VKey       string
	Trust            *trust
	Rot              *rotation
	AfterUp, AfterHt string
}

var hex40RE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// gateClass is the epoch and kit gate of kit_update.sh: another epoch than the clone's (compared as the
// gate's text, as the script does) is a lower one, refused, or a higher one, staged and never applied
// as an update; the same epoch with no higher kit is nothing newer.
func gateClass(kitNow, epochNow int64, epochNowText string, kit, epoch int64, epochText string) string {
	if epochText != epochNowText {
		if epoch <= epochNow {
			return "lower-epoch"
		}
		return "stage"
	}
	if kit <= kitNow {
		return "not-newer"
	}
	return "update"
}

func orAbsent(s string) string {
	if s == "" {
		return "absent"
	}
	return s
}

// remoteUpgrade is kit_update.sh::remote_upgrade: a kit with no node of its own applies a release of a
// higher epoch once the chain it reads answers one of that release's plans applied.
func (r *runner) remoteUpgrade(name, ref string) (string, string, *refusal, int) {
	rpc := r.k.val("DENDRA_NODE")
	d, err := os.MkdirTemp(r.k.own(), "plans-")
	if err != nil {
		return "", "", refuse("remote", "a temporary directory could not be made."), codeUnmeasured
	}
	defer os.RemoveAll(d)
	// An entry that is not a regular file is read as no file: no plan of that tree is read, a refusal.
	if b, ok, err := r.treeFile(ref, "chain/app/upgrades.go"); err != nil && !errors.Is(err, errNotRegular) {
		return "", "", transient("read", "%s: its chain/app/upgrades.go could not be read; it is read again at the next pass", name), codeUnmeasured
	} else if ok && err == nil {
		os.MkdirAll(filepath.Join(d, "chain", "app"), 0o755)
		os.WriteFile(filepath.Join(d, "chain", "app", "upgrades.go"), b, 0o644)
	}
	pr := plansOfTree(d)
	if pr.State != "read" {
		return "", "", refuse("remote", "%s changes the network rules this clone runs. This kit runs no node of its own, so it moves once the chain answers a plan of %s applied, and no plan of that tree could be read (%s). Read the announcement of %s.", name, name, pr.Why, name), codeRefused
	}
	if rpc == "" {
		return "", "", refuse("remote", "%s changes the network rules, this kit runs no node of its own, and its .env names no chain RPC (DENDRA_NODE) to ask whether the network applied its plan (%s). Read the announcement of %s.", name, pr.Plans, name), codeRefused
	}
	var unread []string
	for _, p := range strings.Fields(pr.Plans) {
		switch h := appliedHeight(rpc, p); h {
		case "?":
			unread = append(unread, p)
		case "0":
		default:
			return p, h, nil, 0
		}
	}
	if len(unread) > 0 {
		return "", "", refuse("remote", "%s changes the network rules, and whether the chain at %s applied its plan (%s) was not read (no answer).", name, rpc, strings.Join(unread, " ")), codeUnmeasured
	}
	return "", "", refuse("remote", "%s changes the network rules, and the chain at %s has applied none of its plans (%s) yet. This kit runs no node of its own, so nothing is staged: it moves at the first pass after the network's upgrade.", name, rpc, pr.Plans), codeRefused
}

// readiness of a candidate on this machine, the first sight recorded.
func (r *runner) readinessOf(c *candidate) (readiness, bool) {
	urgent := effectiveUrgency(c.Trust.Statement, c.Rot)
	s, ok := r.st.Seen[c.Obj]
	height := chainHeight(r.k.val("DENDRA_NODE"), r.k.val("DENDRA_NETWORK"))
	if !ok {
		s = &seenRelease{Tag: c.Tag, FirstSeen: r.now().UTC(), FirstHeight: -1}
		r.st.Seen[c.Obj] = s
	}
	s.observe(height)
	return ready(*s, urgent, spread(r.seed, c.Obj, window(urgent)), r.now(), height), urgent
}

// applyCandidate waits for the delay, prints the plan, and moves.
func (r *runner) applyCandidate(c *candidate) *outcome {
	rd, urgent := r.readinessOf(c)
	r.cand, r.candCommit, r.candObj = c.Tag, c.Commit, c.Obj
	r.kitCand, r.epochCand, r.vSrc, r.vkey, r.tr, r.rot, r.urgent = c.Kit, c.Epoch, c.VSrc, c.VKey, c.Trust, c.Rot, urgent
	r.afterUpgrade, r.afterHeight = c.AfterUp, c.AfterHt
	r.doc.Candidate = &candidateDoc{Tag: c.Tag, Urgent: urgent, Signatures: c.Trust.Keys, ApplyAt: rd.At.UTC(), BlocksLeft: rd.BlocksLeft}
	if !rd.Ready {
		left := ""
		if rd.BlocksLeft > 0 {
			left = fmt.Sprintf(", and %d more blocks of the chain", rd.BlocksLeft)
		}
		kind := "normal"
		if urgent {
			kind = "urgent"
		}
		return r.done("pending", fmt.Sprintf("%s passes every bound (%d signatures: %s; %s release): it applies on this machine from %s UTC%s. Nothing moved yet.", c.Tag, len(c.Trust.Keys), strings.Join(c.Trust.Keys, " "), kind, rd.At.UTC().Format("2006-01-02 15:04"), left))
	}
	r.printPlan()
	if r.mode == "plan" {
		return r.done("plan", "--plan: nothing moved.")
	}
	return r.move()
}

func (r *runner) printPlan() {
	from := r.tagNow
	if from == "" {
		from = r.head
	}
	if r.branch != "" {
		from += " (branch " + r.branch + ")"
	}
	r.say("[updater] plan:")
	r.say("  from   " + from)
	r.say(fmt.Sprintf("  to     %s (%s), source %.12s", r.cand, r.candCommit, r.vSrc))
	r.say(fmt.Sprintf("  tag    %d signatures of distinct keys verified with %s (%s)", len(r.tr.Keys), r.signersPath, strings.Join(r.tr.Keys, " ")))
	if r.urgent {
		r.say("  urgent the signed statement marks this release urgent: no delay, a short spread")
	}
	switch r.rot.Kind {
	case "":
		r.say(fmt.Sprintf("  signers the candidate ships the same docker/RELEASE_SIGNERS (%s)", r.sigSHA))
	case "addition":
		r.say(fmt.Sprintf("  signers rotation followed: %s adds the key(s) %s and removes none; the kit's record moves to %s before the join, back on a rollback", r.cand, r.rot.Said, r.rot.NewSHA))
	case "removal":
		r.say(fmt.Sprintf("  signers rotation followed: %s removes the key(s) %s and adds none, the signing keys stay; the kit's record moves to %s before the join, back on a rollback", r.cand, r.rot.Said, r.rot.NewSHA))
	}
	r.say(fmt.Sprintf("  1. git branch -f kit-before-update %s   (the tree the clone leaves stays there until the next update)", r.head))
	r.say(fmt.Sprintf("  2. git checkout --detach refs/tags/%s         (never a branch; the marker %s is written first, removed when done or undone)", r.cand, r.k.pending()))
	if r.afterUpgrade != "" {
		r.say(fmt.Sprintf("  note   after the governed upgrade %s, applied at height %s on the chain this kit reads (%s); this kit runs no node of its own, so the release is applied as an update", r.afterUpgrade, r.afterHeight, r.k.val("DENDRA_NODE")))
	}
	r.say("  3. " + r.rerunLine())
	r.say(fmt.Sprintf("  4. wait for the miner's heartbeat (bounded %d s); on a failed join or no heartbeat: back to kit-before-update, then step 3 again", int(r.hbWait().Seconds())))
}

func (r *runner) rerunLine() string {
	if r.afterUpgrade != "" {
		return r.rr.Line + " --after-upgrade " + r.afterUpgrade
	}
	return r.rr.Line
}

func (r *runner) hbWait() time.Duration {
	return envWait("DENDRA_KIT_UPDATE_HEARTBEAT_WAIT_S", 600, 3600)
}
