package main

// The trust root of an update is the docker/RELEASE_SIGNERS the kit already runs, never the file of the
// release it reads. Each case below publishes one release tag on a real origin, whose own tree carries the
// signers file of its choice, and judges it from a real clone of the installed kit through
// runner.evaluate, the function a pass calls for every published tag. A kit that would read the
// candidate's file to verify the candidate (the key, or the cosignatures) accepts cases 2 to 4.

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const installedNamespaces = "git,dendra-release-statement,dendra-revocation"

// installedSignersRig is an origin holding the installed commit, and a clone of the kit sitting on it.
type installedSignersRig struct {
	origin, clone string
}

func writeTree(t *testing.T, dir, kitVersion, signers string) {
	t.Helper()
	files := map[string]string{
		"docker/KIT_VERSION":     kitVersion + "\n",
		"docker/CONSENSUS_EPOCH": "16\n",
		"docker/RELEASE_SIGNERS": signers,
		"VERSION":                "kit_version=" + kitVersion + "\nconsensus_epoch=16\nsource_commit=0123456789abcdef0123456789abcdef01234567\n",
	}
	for p, c := range files {
		f := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newInstalledSignersRig(t *testing.T, installed string) installedSignersRig {
	t.Helper()
	needTools(t, "git")
	// gitIn (the code under test) runs git with the process environment: make it hermetic.
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(v, "t")
	}
	for _, v := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(v, "t@t")
	}
	base := t.TempDir()
	rig := installedSignersRig{origin: filepath.Join(base, "origin"), clone: filepath.Join(base, "clone")}
	mustRun(t, base, "git", "init", "-q", "-b", "main", rig.origin)
	writeTree(t, rig.origin, "4", installed)
	mustRun(t, rig.origin, "git", "add", "-A")
	mustRun(t, rig.origin, "git", "commit", "-q", "-m", "installed")
	mustRun(t, base, "git", "clone", "-q", rig.origin, rig.clone)
	return rig
}

// publish commits a release tree carrying candSigners on its own branch of origin and publishes a tag
// object signed by signer, cosigned by cosigners. It answers the published tag.
func (rig installedSignersRig) publish(t *testing.T, name, candSigners string, signer ed25519.PrivateKey, cosigners ...ed25519.PrivateKey) remoteTag {
	t.Helper()
	mustRun(t, rig.origin, "git", "checkout", "-q", "-b", "release-"+name, "main")
	writeTree(t, rig.origin, "5", candSigners)
	mustRun(t, rig.origin, "git", "add", "-A")
	mustRun(t, rig.origin, "git", "commit", "-q", "-m", "release "+name)
	commit := mustRun(t, rig.origin, "git", "rev-parse", "HEAD")
	msg, err := fabricatedMessage(name, commit, 5, 16, false, cosigners...)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fabricatedTag(signer, name, commit, msg)
	if err != nil {
		t.Fatal(err)
	}
	out, err := run(t, rig.origin, raw, "git", "hash-object", "-t", "tag", "-w", "--stdin")
	if err != nil {
		t.Fatalf("git hash-object: %v\n%s", err, out)
	}
	obj := string(out[:len(out)-1])
	mustRun(t, rig.origin, "git", "update-ref", "refs/tags/"+name, obj)
	mustRun(t, rig.origin, "git", "checkout", "-q", "main")
	return remoteTag{Name: name, Obj: obj}
}

// reader reads the clone as a pass does (pass.go::readClone, then the strict reader of the installed file).
func (rig installedSignersRig) reader(t *testing.T) *runner {
	t.Helper()
	k := &kit{Dir: filepath.Join(rig.clone, "deploy", "mainnet-miner"), Repo: rig.clone}
	r := &runner{k: k, st: newState(), rr: &rerun{OwnNode: true}}
	if o := r.readClone(); o != nil {
		t.Fatalf("readClone: %+v", o)
	}
	set, err := parseSigners(r.signersRaw)
	if err != nil {
		t.Fatalf("installed signers: %v", err)
	}
	r.signers = set
	return r
}

// judge evaluates the tag as a pass does, from the clone read by reader.
func (rig installedSignersRig) judge(t *testing.T, tag remoteTag) evaluation {
	t.Helper()
	return rig.reader(t).evaluate(tag, newRevocationSet())
}

func TestUpdateVerifiesWithInstalledSigners(t *testing.T) {
	keys := t.TempDir()
	k1, k2 := newTestKey(t, keys, "k1"), newTestKey(t, keys, "k2")
	a1, a2 := newTestKey(t, keys, "a1"), newTestKey(t, keys, "a2")
	line := func(p string, k testKey) string { return signersLine(p, installedNamespaces, k) + "\n" }
	installed := line("k1@dendra", k1) + line("k2@dendra", k2)
	attackers := line("a1@x", a1) + line("a2@x", a2)

	cases := []struct {
		name      string
		cand      string
		signer    ed25519.PrivateKey
		cosigners []ed25519.PrivateKey
		wantKind  int
		wantKey   string
	}{
		// Control: the installed keys sign a release that keeps the file.
		{"honest_release_applies", installed, k1.Priv, []ed25519.PrivateKey{k2.Priv}, evUpdate, ""},
		// The release replaces the file with its own keys and signs with them.
		{"replaced_file_signed_by_its_keys", attackers, a1.Priv, []ed25519.PrivateKey{a2.Priv}, evRefused, "sig-verify"},
		// The release adds its keys to the installed ones and signs with the added keys only: a kit that
		// verified with the candidate's file would see an addition, a rotation it follows by itself.
		{"added_keys_sign_the_release", installed + attackers, a1.Priv, []ed25519.PrivateKey{a2.Priv}, evRefused, "sig-verify"},
		// An installed key signs, an added key cosigns: the cosignature is judged with the installed file.
		{"added_key_cosigns", installed + line("a1@x", a1), k1.Priv, []ed25519.PrivateKey{a1.Priv}, evRefused, "cosign"},
		// The installed keys sign a release that swaps the whole file: never followed by itself.
		{"installed_keys_sign_a_swapped_file", attackers, k1.Priv, []ed25519.PrivateKey{k2.Priv}, evRefused, "signers-rotation"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newInstalledSignersRig(t, installed)
			name := "v0.3." + string(rune('1'+i))
			ev := rig.judge(t, rig.publish(t, name, c.cand, c.signer, c.cosigners...))
			gotKey := ""
			if ev.Ref != nil {
				gotKey = ev.Ref.Key
			}
			if ev.Kind != c.wantKind || gotKey != c.wantKey {
				why := ""
				if ev.Ref != nil {
					why = ev.Ref.Why
				}
				t.Fatalf("kind %d key %q, want kind %d key %q (%s)", ev.Kind, gotKey, c.wantKind, c.wantKey, why)
			}
			if c.wantKind == evUpdate && ev.Cand.Rot != nil && ev.Cand.Rot.Kind != "" {
				t.Fatalf("control release reads as a rotation %q", ev.Cand.Rot.Kind)
			}
		})
	}
}

// A staged release of a higher epoch is verified again on every pass (stage.go::stageCheck), with the signers file the
// kit runs. Its stage is a real clone of the tag under upgrade-stage/tree with the record stage.env a pass writes; the
// staged tree's own file names the added key. A stage judged with the staged tree's file, or whose cosignatures were
// judged with it, keeps the second case; the stage must be removed from the disk.
func TestStageCheckVerifiesWithInstalledSigners(t *testing.T) {
	keys := t.TempDir()
	k1, k2, a1 := newTestKey(t, keys, "k1"), newTestKey(t, keys, "k2"), newTestKey(t, keys, "a1")
	line := func(p string, k testKey) string { return signersLine(p, installedNamespaces, k) + "\n" }
	installed := line("k1@dendra", k1) + line("k2@dendra", k2)

	cases := []struct {
		name     string
		cand     string
		cosigner ed25519.PrivateKey
		removed  bool
	}{
		// Control: two installed keys, the staged tree keeps the file. The stage is kept.
		{"honest_stage_is_kept", installed, k2.Priv, false},
		// An installed key signs, a key only the staged tree's file names cosigns.
		{"added_key_cosigns_the_stage", installed + line("a1@x", a1), a1.Priv, true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newInstalledSignersRig(t, installed)
			name := "v0.4." + string(rune('1'+i))
			rig.publish(t, name, c.cand, k1.Priv, c.cosigner)
			r := rig.reader(t)
			// The installed clone runs epoch 15: the staged epoch 16 is still to apply.
			r.epochNow = 15
			commit := mustRun(t, rig.origin, "git", "rev-parse", "refs/tags/"+name+"^{commit}")
			tree := r.stageTree()
			mustRun(t, rig.clone, "git", "clone", "-q", rig.origin, tree)
			mustRun(t, tree, "git", "fetch", "-q", "origin", "refs/tags/"+name+":refs/tags/"+name)
			mustRun(t, tree, "git", "checkout", "-q", "--detach", commit)
			rec := "tag=" + name + "\ncommit=" + commit + "\nkit_version=5\nconsensus_epoch=16\nnode_image_kind=none\nsigners_base=" + r.sigSHA + "\n"
			if err := os.WriteFile(r.stageRec(), []byte(rec), 0o644); err != nil {
				t.Fatal(err)
			}
			r.stageCheck()
			_, statErr := os.Lstat(r.k.stageDir())
			if c.removed {
				if r.stg.State != "removed" || !strings.Contains(r.stg.Why, "does not hold under the rules of this tool") || !os.IsNotExist(statErr) {
					t.Fatalf("state %q (%s), stage on disk: %v; want removed for the cosignature of a key the kit does not run", r.stg.State, r.stg.Why, statErr == nil)
				}
				return
			}
			if r.stg.State == "removed" || statErr != nil {
				t.Fatalf("the honest stage was removed: state %q (%s), stat %v", r.stg.State, r.stg.Why, statErr)
			}
		})
	}
}

func TestInstalledUpgradePaths(t *testing.T) {
	tree := t.TempDir()
	kit := filepath.Join(tree, "deploy", "testnet-miner")
	if err := os.MkdirAll(kit, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(tree, "deploy", "join.sh"), "--after-upgrade)\n")
	if why := stageTreeFinishes(tree); !strings.Contains(why, "deploy/testnet-miner/node_upgrade_watch.sh") {
		t.Fatalf("missing watcher: %q", why)
	}
	write(filepath.Join(kit, "node_upgrade_watch.sh"), "")
	if why := stageTreeFinishes(tree); why != "" {
		t.Fatal(why)
	}
}
