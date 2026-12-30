package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTreeFileNotRegular: a gitlink, a symbolic link or a tree under a path git cannot show is a refusal
// of the tag by nature (errNotRegular), never a failed read to try at every pass (second review, N2).
func TestTreeFileNotRegular(t *testing.T) {
	needTools(t, "git")
	dir := t.TempDir()
	mustRun(t, dir, "git", "init", "-q", "-b", "main")
	os.MkdirAll(filepath.Join(dir, "docker", "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "docker", "KIT_VERSION"), []byte("3\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "docker", "sub", "f"), []byte("x\n"), 0o644)
	if err := os.Symlink("KIT_VERSION", filepath.Join(dir, "docker", "LINK")); err != nil {
		t.Skipf("blind spot: no symbolic link here (%v)", err)
	}
	mustRun(t, dir, "git", "add", "-A")
	mustRun(t, dir, "git", "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,docker/GITLINK")
	mustRun(t, dir, "git", "commit", "-q", "-m", "tree")
	r := &runner{k: &kit{Repo: dir}}
	if b, ok, err := r.treeFile("HEAD", "docker/KIT_VERSION"); err != nil || !ok || string(b) != "3\n" {
		t.Fatalf("regular file: %q %v %v", b, ok, err)
	}
	if _, ok, err := r.treeFile("HEAD", "docker/ABSENT"); err != nil || ok {
		t.Fatalf("absent file: %v %v", ok, err)
	}
	for _, p := range []string{"docker/GITLINK", "docker/LINK", "docker/sub"} {
		if _, ok, err := r.treeFile("HEAD", p); !ok || !errors.Is(err, errNotRegular) {
			t.Fatalf("%s: present=%v err=%v, want present and errNotRegular", p, ok, err)
		}
	}
}

// TestRefusalKeys: a refusal of the object or of its signatures does not name the tree the clone runs, so
// an update of the kit keeps it (second review, N3 and N4); a refusal that depends on that tree names it.
func TestRefusalKeys(t *testing.T) {
	rev := newRevocationSet()
	a := &runner{head: "h1", sigSHA: "s1"}
	b := &runner{head: "h2", sigSHA: "s1"}
	c := &runner{head: "h1", sigSHA: "s2"}
	for _, key := range []string{"not-annotated", "header", "sig-format", "statement", "revocation", "gates", "version", "version-source"} {
		if depOf(key) != depObject {
			t.Fatalf("%s depends on %s, want the object alone", key, depOf(key))
		}
	}
	for _, key := range []string{"sig-verify", "cosign", "threshold", "revoked-tag", "signers-rotation", "signers-strict"} {
		if depOf(key) != depTrust {
			t.Fatalf("%s depends on %s, want the object, the signers file and the revocations", key, depOf(key))
		}
	}
	for _, key := range []string{"epoch", "remote", "a key not named"} {
		if depOf(key) != depTree {
			t.Fatalf("%s depends on %s, want the tree as well", key, depOf(key))
		}
	}
	for _, dep := range []string{depObject, depTrust} {
		if a.refusalKey("o", dep, rev) != b.refusalKey("o", dep, rev) {
			t.Fatalf("a refusal of %s changes with the clone's tree", dep)
		}
	}
	if a.refusalKey("o", depTree, rev) == b.refusalKey("o", depTree, rev) {
		t.Fatal("a refusal of the tree does not change with the clone's tree")
	}
	if a.refusalKey("o", depTrust, rev) == c.refusalKey("o", depTrust, rev) {
		t.Fatal("a refusal of the signatures does not change with the signers file")
	}
	if a.refusalKey("o", depObject, rev) != c.refusalKey("o", depObject, rev) {
		t.Fatal("a refusal of the object changes with the signers file")
	}
	revB := newRevocationSet()
	revB.Keys["SHA256:x"] = true
	if a.refusalKey("o", depTrust, rev) == a.refusalKey("o", depTrust, revB) {
		t.Fatal("a refusal of the signatures does not change with the revocations followed")
	}
}

// TestPruneByDependency: an entry whose key no longer names what it depends on is forgotten, so the
// record does not grow by one entry per tree the kit ran; an entry with no dependency named is forgotten.
func TestPruneByDependency(t *testing.T) {
	r := &runner{head: "h1", sigSHA: "s1", st: newState(), now: time.Now}
	rev := newRevocationSet()
	r.keep(r.st.Refused, remoteTag{Name: "v9.0.0", Obj: "o1"}, refusePermanent("sig-format", "x"), rev, false)
	r.keep(r.st.Refused, remoteTag{Name: "v9.0.1", Obj: "o2"}, refusePermanent("epoch", "x"), rev, true)
	r.st.Refused["o3 h1 old"] = cachedRefusal{Obj: "o3"}
	pub := map[string]bool{"o1": true, "o2": true, "o3": true}
	r.head = "h2"
	r.st.prune(pub, r.stillHolds)
	if _, ok := r.keptRefusal(r.st.Refused, remoteTag{Name: "v9.0.0", Obj: "o1"}, rev); !ok {
		t.Fatal("the refusal of the object was forgotten by an update")
	}
	if len(r.st.Refused) != 1 {
		t.Fatalf("record after the update: %v, want the refusal of o1 alone", r.st.Refused)
	}
	r.st.prune(map[string]bool{}, r.stillHolds)
	if len(r.st.Refused) != 0 {
		t.Fatal("a refusal of an object origin no longer publishes is kept")
	}
}
