package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdaterArguments(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		args   []string
		code   int
		output string
	}{
		{
			[]string{"statement", "v2.0.0", testCommit, "9", "17", "urgent"}, 0,
			"dendra-release-statement: 1\ntag: v2.0.0\ncommit: 0123456789abcdef0123456789abcdef01234567\n" +
				"kit_version: 9\nconsensus_epoch: 17\nurgency: urgent\n",
		},
		{
			[]string{"revocation", "revoke-2", "tag:v2.0.0"}, 0,
			"dendra-revocation: 1\nname: revoke-2\ntag: v2.0.0\n",
		},
		{
			[]string{"--kit", dir, "network", "verify"}, 2,
			"[updater] network refused: pass --kit after network verify, as the root of the installed kit that holds docker/RELEASE_SIGNERS\n",
		},
		{
			[]string{"--kit", dir, "image-pin"}, 2,
			"[updater] image-pin refused: pass --kit after image-pin, as the root of the installed kit that holds docker/RELEASE_SIGNERS\n",
		},
		{[]string{"image-plans"}, 2, "image-plans needs the upgrade handler source file\n"},
		{[]string{"image-plans", dir + "/missing"}, 3, "open " + dir + "/missing: no such file or directory\n"},
		{[]string{"mainnet-node-control"}, 2, "The mainnet control needs the clone, installed chain directory and action.\n"},
	} {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestInstalledKitCommands$", "--"}, tc.args...)...)
		cmd.Env = append(os.Environ(), "DENDRA_MINER_KIT=")
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || string(out) != tc.output {
			t.Errorf("%v: %v, %q", tc.args, err, out)
		}
	}
}

type releaseFixture struct {
	*runner
	origin string
	key    testKey
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	origin, repo := t.TempDir(), t.TempDir()
	for _, dir := range []string{origin, repo} {
		mustRun(t, dir, "git", "init", "-q")
	}
	mustRun(t, repo, "git", "remote", "add", "origin", origin)
	key := newTestKey(t, t.TempDir(), "release")
	raw := []byte(signersLine("test@local", "git,dendra-release-statement,dendra-revocation", key) + "\n")
	signers, err := parseSigners(raw)
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{
		k: &kit{Dir: t.TempDir(), Repo: repo}, mode: "plan", st: newState(), now: time.Now, doc: &statusDoc{},
		kitNow: 5, epochNow: 16, epochNowText: "16",
		signersRaw: raw, signers: signers, sigSHA: sha256Hex(raw), rr: &rerun{OwnNode: true},
	}
	return &releaseFixture{r, origin, key}
}

func (f *releaseFixture) publish(t *testing.T, tag string, epoch int, source string) remoteTag {
	t.Helper()
	for path, body := range map[string]string{
		"docker/KIT_VERSION":                         "7\n",
		"docker/CONSENSUS_EPOCH":                     fmt.Sprintln(epoch),
		"docker/RELEASE_SIGNERS":                     string(f.signersRaw),
		"VERSION":                                    fmt.Sprintf("kit_version=7\nconsensus_epoch=%d\nsource_commit=%s\n", epoch, source),
		"deploy/testnet-miner/node_upgrade_watch.sh": "",
		"deploy/join.sh":                             "--after-upgrade)\n",
	} {
		path = filepath.Join(f.origin, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string { return mustRun(t, f.origin, "git", args...) }
	git("add", "-A")
	git("commit", "-qm", tag, "--allow-empty")
	commit := git("rev-parse", "HEAD")
	msg := fmt.Sprintf("dendra-release-statement: 1\ntag: %s\ncommit: %s\nkit_version: 7\nconsensus_epoch: %d\nurgency: normal\n", tag, commit, epoch)
	git("-c", "gpg.format=ssh", "-c", "user.signingkey="+f.key.File, "tag", "-s", "-m", msg, tag)
	return remoteTag{Name: tag, Obj: git("rev-parse", tag)}
}

func TestSignedReleaseSearch(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v4.0.0", 19, testCommit)
	f.publish(t, "v2.0.0", 17, testCommit)
	f.publish(t, "v2.0.1", 17, testCommit)
	mustRun(t, f.origin, "git", "tag", "v8.0.0")
	f.publish(t, "v7.0.0", 17, "bad")
	for _, cached := range []bool{false, true} {
		f.refused = nil
		out := f.search()
		if out.Code != 0 || out.Key != "plan" || !strings.Contains(out.Why, "v2.0.1 ") {
			t.Fatalf("plan %+v, refused %+v", out, f.refused)
		}
		if len(f.refused) != 2 || f.refused[0].Key != "not-annotated" || f.refused[0].Signed ||
			f.refused[1].Key != "version-source" || !f.refused[1].Signed || f.refused[1].Cached != cached {
			t.Fatalf("refusals %+v", f.refused)
		}
		refs := mustRun(t, f.k.Repo, "git", "for-each-ref", "--format=%(refname)")
		if refs != "refs/tags/v2.0.0\nrefs/tags/v2.0.1\nrefs/tags/v4.0.0" {
			t.Fatalf("kept refs %s", refs)
		}
	}
}

func TestReleaseTrustBeforeTree(t *testing.T) {
	f := newReleaseFixture(t)
	tag := f.publish(t, "v1.0.0", 16, "bad")
	f.head = mustRun(t, f.origin, "git", "rev-parse", "HEAD")
	rev := newRevocationSet()
	rev.Tags[tag.Name] = true
	if ev := f.evaluate(tag, rev); ev.Code != 2 || ev.Ref.Key != "revoked-tag" || ev.Signed {
		t.Fatalf("revoked tag %+v", ev)
	}
	delete(rev.Tags, tag.Name)
	rev.Keys[f.key.FP] = true
	if ev := f.evaluate(tag, rev); ev.Code != 2 || ev.Ref.Key != "threshold" || ev.Signed {
		t.Fatalf("revoked key %+v", ev)
	}
	delete(rev.Keys, f.key.FP)
	if ev := f.evaluate(tag, rev); ev.Kind != evNothing || f.tagNow != "v1.0.0" {
		t.Fatalf("current commit %+v", ev)
	}
	f.head = ""
	if ev := f.evaluate(tag, rev); ev.Code != 2 || ev.Ref.Key != "version-source" || !ev.Signed {
		t.Fatalf("invalid source %+v", ev)
	}
	tag.Obj = testCommit
	if ev := f.evaluate(tag, rev); ev.Code != 3 || ev.Ref.Key != "fetch" || ev.Ref.Permanent {
		t.Fatalf("moved tag %+v", ev)
	}
	good := f.publish(t, "v1.0.1", 16, testCommit)
	ev := f.evaluate(good, rev)
	if ev.Kind != evUpdate || ev.Cand.Kit != 7 || ev.Cand.Epoch != 16 || ev.Cand.VKey != f.key.FP || ev.Cand.VSrc != testCommit {
		t.Fatalf("update %+v", ev)
	}
}

func TestStagedTreeChecks(t *testing.T) {
	f := newReleaseFixture(t)
	f.stageCheck()
	if f.stg.State != "absent" {
		t.Fatalf("empty stage %+v", f.stg)
	}
	f.publish(t, "v1.0.0", 17, testCommit)
	mustRun(t, f.origin, "git", "clone", "-q", f.origin, f.stageTree())
	commit := mustRun(t, f.origin, "git", "rev-parse", "HEAD")
	record := "tag=v1.0.0\ncommit=" + commit + "\nkit_version=7\nconsensus_epoch=17\nsigners_base=" + f.sigSHA + "\ndisk=bad\n"
	check := func(extra, state, why string) {
		t.Helper()
		if err := os.WriteFile(f.stageRec(), []byte(record+extra), 0600); err != nil {
			t.Fatal(err)
		}
		f.stageCheck()
		if f.stg.State != state || !strings.Contains(f.stg.Why, why) {
			t.Fatalf("stage %+v", f.stg)
		}
	}
	check("rotation=unknown\nnode_image_kind=bad\n", "removed", "rotation")
	check("node_image_kind=pin\nnode_image=wrong\n", "removed", "node image")
	check("miner_image_kind=build\nminer_image=wrong\n", "removed", "miner image")
	check("", "incomplete", "no node image")
	if f.stg.Key != f.key.FP || f.stg.Disk != "unmeasured" || f.stg.MinerKind != "none" || f.stg.BuiltFor != "kit_version=7 consensus_epoch=17" {
		t.Fatalf("record %+v", f.stg)
	}
	bin := t.TempDir()
	id := "sha256:" + strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n[ \"$5\" = '"+id+"' ] && echo '"+id+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	images := "node_image_kind=build\nnode_image=" + id + "\nminer_image_kind=build\nminer_image=sha256:" + strings.Repeat("b", 64) + "\n"
	check(images, "ok", "")
	if f.stg.MinerReady || !strings.Contains(f.stg.MinerWhy, "not on this host") {
		t.Fatal("missing miner was ready")
	}
	if err := os.WriteFile(filepath.Join(f.stageTree(), "VERSION"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	check(images, "removed", "tracked files")
	if !strings.Contains(f.stg.Why, "not removed: --plan") {
		t.Fatal(f.stg.Why)
	}
	f.mode = "apply"
	check(images, "removed", "tracked files")
	if _, err := os.Stat(f.k.stageDir()); !os.IsNotExist(err) {
		t.Fatal("invalid stage kept")
	}
}

func TestJudgePreparationCleanup(t *testing.T) {
	w := newControlFixture(t)
	w.write("fail-model", "1")
	before := w.read(".env")
	err := w.run("judge-on")
	if err == nil || !strings.Contains(err.Error(), "model verification failed") || w.read(".env") != before ||
		strings.Contains(w.read("calls"), "--force-recreate") {
		t.Fatalf("model failure: %v\n%s", err, w.read("calls"))
	}
	for _, name := range []string{"cpu", ".judge-switch.pending"} {
		if _, err := os.Stat(filepath.Join(w.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s left after cleanup", name)
		}
	}
}

func TestWatchVoteCancellation(t *testing.T) {
	w := newControlFixture(t)
	w.reject = true
	if err := w.run("watch"); err == nil || !strings.Contains(w.read("node-upgrade.json"), `"Phase":"voted"`) {
		t.Fatalf("lost vote: %v", err)
	}
	w.write("plan", `{"plan":null}`)
	if err := w.run("watch"); err != nil || w.verifies != 1 {
		t.Fatalf("cancellation: %v, %d resolutions", err, w.verifies)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "node-upgrade.json")); !os.IsNotExist(err) {
		t.Fatal("canceled vote retained")
	}
}

func TestCurrentReleaseRefusals(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 16, testCommit)
	f.head = mustRun(t, f.origin, "git", "rev-parse", "HEAD")
	mustRun(t, f.origin, "git", "tag", "v3.0.0")
	if out := f.search(); out.Code != 0 || out.Key != "nothing-newer" || len(f.refused) != 1 {
		t.Fatalf("unsigned tag above current: %+v", out)
	}
	f.publish(t, "v2.0.0", 16, "bad")
	f.refused = nil
	if out := f.search(); out.Code != 2 || out.Key != "version-source" || len(f.refused) != 2 || !f.refused[0].Cached {
		t.Fatalf("signed refusal above current: %+v, %+v", out, f.refused)
	}
}

func TestAliasDoesNotBlockRelease(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 17, testCommit)
	mustRun(t, f.origin, "git", "update-ref", "refs/tags/v9.0.0", "refs/tags/v1.0.0")
	mustRun(t, f.origin, "git", "update-ref", "refs/tags/v9.0.1", "refs/tags/v1.0.0")
	mustRun(t, f.origin, "git", "tag", "v8.0.0")
	f.publish(t, "v7.0.0", 15, testCommit)
	for _, cached := range []bool{false, true} {
		f.refused = nil
		out := f.search()
		if out.Code != 0 || out.Key != "plan" || !strings.Contains(out.Why, "v1.0.0 ") {
			t.Fatalf("genuine release lost: %+v, refusals %+v", out, f.refused)
		}
		if len(f.refused) != 4 {
			t.Fatalf("refusals: %+v", f.refused)
		}
		for i, key := range []string{"header", "header", "not-annotated", "epoch"} {
			got := f.refused[i]
			if got.Key != key || got.Cached != cached || got.Signed != (i == 3) {
				t.Errorf("refusal %d: %+v", i, got)
			}
		}
		refs := mustRun(t, f.k.Repo, "git", "for-each-ref", "--format=%(refname)")
		if refs != "refs/tags/v1.0.0" {
			t.Fatalf("published refs: %s", refs)
		}
	}
}

func TestAliasDoesNotHideRevocation(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 17, testCommit)
	msg := "dendra-revocation: 1\nname: revoke-2\ntag: v1.0.0\n"
	mustRun(t, f.origin, "git", "-c", "gpg.format=ssh", "-c", "user.signingkey="+f.key.File, "tag", "-s", "-m", msg, "revoke-2")
	mustRun(t, f.origin, "git", "update-ref", "refs/tags/revoke-1", "refs/tags/revoke-2")
	out := f.search()
	if out.Code != 2 || out.Key != "revoked-tag" || len(f.st.Revoked) != 1 || f.st.Revoked[0].From != "revoke-2" {
		t.Fatalf("revoked release: %+v, revocations: %+v", out, f.st.Revoked)
	}
	if refs := mustRun(t, f.k.Repo, "git", "for-each-ref", "--format=%(refname)"); refs != "" {
		t.Fatalf("kept revoked or private refs: %s", refs)
	}
}

func TestStagedAlias(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 17, testCommit)
	mustRun(t, f.origin, "git", "update-ref", "refs/tags/v9.0.0", "refs/tags/v1.0.0")
	if _, _, why := f.stagedTagVerified(f.origin, "v9.0.0"); why == "" {
		t.Error("verified a different signed tag")
	}
	if _, _, why := f.stagedTagVerified(f.origin, "v1.0.0"); why != "" {
		t.Fatal(why)
	}
}

func TestGateReadsWholeNumber(t *testing.T) {
	for _, raw := range []string{"-17", "1kit7", "17junk", "1 7", "9223372036854775808"} {
		if got := gate(raw); got != "" {
			t.Errorf("read %q as %q", raw, got)
		}
	}
	if got := gate("017\r\n# version 3\n"); got != "017" {
		t.Errorf("first line: %q", got)
	}
}

func TestReleaseOrderBeyondUint64(t *testing.T) {
	tags, _ := parseRemoteTags("a refs/tags/v99999999999999999999.0.0\nb refs/tags/v100000000000000000000.0.0")
	if len(tags) != 2 || tags[0].Obj != "b" || tags[1].Obj != "a" {
		t.Fatalf("release order: %v", tags)
	}
}

func TestLargeRevocationOrder(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 17, testCommit)
	const first = "revoke-99999999999999999999"
	const second = "revoke-100000000000000000000"
	for _, name := range []string{first, second} {
		msg := "dendra-revocation: 1\nname: " + name + "\ntag: v1.0.0\n"
		mustRun(t, f.origin, "git", "-c", "gpg.format=ssh", "-c", "user.signingkey="+f.key.File, "tag", "-s", "-m", msg, name)
	}
	out := f.search()
	if out.Key != "revoked-tag" || len(f.st.Revoked) != 2 || f.st.Revoked[0].From != first {
		t.Errorf("search: %+v, %+v", out, f.st.Revoked)
	}
	rev, from, fail := imagePinRevocations(f.origin, f.signers)
	if fail != nil || !rev.Tags["v1.0.0"] || from["v1.0.0"] != first {
		t.Errorf("image pin: %+v %v %v", rev, from, fail)
	}
}

func TestReleaseHeaderIdentity(t *testing.T) {
	for _, values := range [][]string{{"v1.0.0 trailing"}, {"v1.0.0", "v2.0.0"}} {
		obj := tagObject{Header: map[string][]string{"type": {"commit"}, "tag": values}}
		if obj.namesItself("v1.0.0") {
			t.Errorf("accepted tag names %q", values)
		}
	}
}

func TestSignedReleaseCannotDowngrade(t *testing.T) {
	f := newReleaseFixture(t)
	f.tagNow = "v1.10.0"
	old := f.publish(t, "v1.9.9", 16, testCommit)
	f.search()
	if f.cand == old.Name || mustRun(t, f.k.Repo, "git", "for-each-ref", "--format=%(refname)") != "" {
		t.Fatalf("selected release %s below %s", old.Name, f.tagNow)
	}
}

func TestReleaseNameAlreadyInstalled(t *testing.T) {
	f := newReleaseFixture(t)
	f.tagNow = "v1.0.0"
	tag := f.publish(t, "v1.0.0", 16, testCommit)
	if ev := f.evaluate(tag, newRevocationSet()); ev.Kind != evRefused || !ev.Signed || ev.Ref.Key != "moved" {
		t.Errorf("reused the installed name at a different commit: %+v", ev)
	}
}

func TestEmbeddedReturnInGate(t *testing.T) {
	f := newReleaseFixture(t)
	if err := os.MkdirAll(f.k.stageDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.stageRec(), []byte("kit_version=1\r7\r\nconsensus_epoch=16\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if f.readStageRecord() == "" || f.stg.Kit != "" || f.stg.Epoch != "16" {
		t.Error("joined digits across a carriage return or lost a line ending")
	}
	tag := f.publish(t, "v1.0.0", 16, testCommit[:10]+"\r"+testCommit[10:])
	if ev := f.evaluate(tag, newRevocationSet()); ev.Kind != evRefused || ev.Ref.Key != "version-source" {
		t.Error("joined two pieces of the source commit")
	}
}
func TestUnsignedAliasesShareRefusal(t *testing.T) {
	f := newReleaseFixture(t)
	f.publish(t, "v1.0.0", 16, testCommit)
	mustRun(t, f.origin, "git", "tag", "v2.0.0")
	mustRun(t, f.origin, "git", "tag", "v3.0.0")
	for pass := range 2 {
		f.refused = nil
		out := f.search()
		if out.Key != "pending" || f.cand != "v1.0.0" || len(f.refused) != 2 {
			t.Fatalf("release selection: %+v, %+v", out, f.refused)
		}
		for i, got := range f.refused {
			if got.Key != "not-annotated" || got.Signed || got.Cached != (pass > 0 || i > 0) {
				t.Errorf("pass %d: %+v", pass, got)
			}
		}
	}
}
func TestStageCandidateObject(t *testing.T) {
	f := newReleaseFixture(t)
	tag := f.publish(t, "v1.0.0", 17, testCommit)
	ev := f.evaluate(tag, newRevocationSet())
	if ev.Kind != evStage {
		t.Fatalf("no candidate: %+v", ev)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	msg := strings.Replace(string(ev.Cand.Trust.Statement.Bytes), "urgency: normal", "urgency: urgent", 1)
	mustRun(t, f.k.Repo, "git", "-c", "gpg.format=ssh", "-c", "user.signingkey="+f.key.File, "tag", "-f", "-s", "-m", msg, tag.Name, ev.Cand.Commit)
	if f.stageCandidate(&ev.Cand) || f.stg.State != "failed" {
		t.Errorf("staged a different signed object for the same commit: %s", f.stg.State)
	}
	if _, err := os.Stat(f.stageRec()); !os.IsNotExist(err) {
		t.Error("kept a record for the wrong tag object")
	}
}

func TestStagePinRelease(t *testing.T) {
	f := newReleaseFixture(t)
	bin := t.TempDir()
	fake := "#!/bin/sh\ncase \"$1\" in\nimage|version) echo linux/amd64;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	f.publish(t, "v2.0.0", 17, testCommit)
	for _, role := range []string{"node", "miner"} {
		key := strings.ToUpper(role) + "_IMAGE"
		pin := "ghcr.io/dendranetwork/dendra-" + role + "@sha256:" + strings.Repeat("a", 64)
		for _, name := range []string{"v1.0.0", "v2.0.0"} {
			body := "# built-for: kit_version=7 consensus_epoch=17 release=" + name + "\nDENDRA_" + key + "=" + pin + "\n"
			dir := filepath.Join(f.origin, "docker")
			if err := os.WriteFile(filepath.Join(dir, key), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			mustRun(t, f.origin, "git", "add", "docker")
			mustRun(t, f.origin, "git", "commit", "-qm", role+" "+name)
			commit := mustRun(t, f.origin, "git", "rev-parse", "HEAD")
			image, kind, _ := f.stagePrepare(f.origin, "v2.0.0", commit, role)
			if name == "v1.0.0" && (image != "" || kind != "none") {
				t.Errorf("used the previous release's %s image", role)
			}
			if name == "v2.0.0" && (image != pin || kind != "pin") {
				t.Errorf("lost the matching %s image", role)
			}
		}
	}
}

func TestStageRecordPins(t *testing.T) {
	f := newReleaseFixture(t)
	node := "ghcr.io/dendranetwork/dendra-node@sha256:" + strings.Repeat("a", 64)
	miner := "ghcr.io/dendranetwork/dendra-miner@sha256:" + strings.Repeat("b", 64)
	dir := filepath.Join(f.origin, "docker")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for key, pin := range map[string]string{"NODE_IMAGE": node, "MINER_IMAGE": miner} {
		body := "# built-for: kit_version=7 consensus_epoch=17 release=v1.0.0\nDENDRA_" + key + "=" + pin + "\n"
		if err := os.WriteFile(filepath.Join(dir, key), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tag := f.publish(t, "v1.0.0", 17, testCommit)
	mustRun(t, f.origin, "git", "clone", "-q", f.origin, f.stageTree())
	commit := mustRun(t, f.origin, "git", "rev-parse", "HEAD")
	f.stg = stageInfo{Tag: tag.Name, Commit: commit, Kit: "7", Epoch: "17",
		ImageKind: "pin", Image: node, MinerKind: "pin", MinerImage: miner}
	if why := f.verifyStagedTree(f.stageTree()); why != "" {
		t.Fatal(why)
	}
	for _, image := range []*string{&f.stg.Image, &f.stg.MinerImage} {
		saved := *image
		*image = saved[:len(saved)-1] + "f"
		if why := f.verifyStagedTree(f.stageTree()); why == "" {
			t.Errorf("accepted a substituted pin %s", *image)
		}
		*image = saved
	}
}
