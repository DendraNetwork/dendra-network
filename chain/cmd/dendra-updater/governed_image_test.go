package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGovernedImageRequiresSignedPlanAndPin(t *testing.T) {
	const plan = "epoch-16-fixture"
	for _, bad := range []string{"valid", "recorded patch", "signers replaced", "unsigned", "wrong-name", "unregistered", "tree-epoch", "image-epoch", "bad-sums", "signers", "revoked"} {
		t.Run(bad, func(t *testing.T) {
			r := newPinRelease(t)
			repo := filepath.Join(r.dir, "kit")
			write := func(name, data string) {
				path := filepath.Join(repo, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("docker/RELEASE_SIGNERS", r.signers)
			registered := plan
			if bad == "unregistered" {
				registered += "-other"
			}
			write("chain/app/upgrades.go", "var upgradePlans = []string{"+strconv.Quote(registered)+"}")
			epoch := "16"
			if bad == "tree-epoch" {
				epoch = "17"
			}
			write("docker/CONSENSUS_EPOCH", epoch+"\n# epoch\n")
			mustRun(t, repo, "git", "init", "-q")
			mustRun(t, repo, "git", "add", ".")
			tree := mustRun(t, repo, "git", "write-tree")
			commit := mustRun(t, repo, "git", "commit-tree", tree, "-m", "fixture")
			name := pinTag
			if bad == "wrong-name" {
				name = "v1.2.2"
			}
			tag, err := fabricatedTag(r.key.Priv, name, commit, []byte("Release"))
			if err != nil {
				t.Fatal(err)
			}
			store := func(ref string, data []byte) {
				out, err := run(t, repo, data, "git", "hash-object", "-t", "tag", "-w", "--stdin")
				if err != nil {
					t.Fatal(err)
				}
				mustRun(t, repo, "git", "update-ref", "refs/tags/"+ref, strings.TrimSpace(string(out)))
			}
			if bad == "unsigned" {
				tag = tag[:strings.Index(string(tag), armorBegin)]
			}
			store(pinTag, tag)
			if bad == "revoked" {
				revoke, err := fabricatedTag(r.key.Priv, "revoke-1", commit, []byte("dendra-revocation: 1\nname: revoke-1\ntag: "+pinTag+"\n"))
				if err != nil {
					t.Fatal(err)
				}
				store("revoke-1", revoke)
			}
			mustRun(t, repo, "git", "remote", "add", "origin", repo)
			if bad == "bad-sums" {
				r.post = func(served map[string][]byte) { served[r.url(imagePinSumsSig)] = []byte("damaged signature") }
			}
			if bad == "image-epoch" {
				r.files["miner-go-image.txt"] = strings.Replace(r.files["miner-go-image.txt"], "epoch=16", "epoch=17", 1)
			}
			root := sha256Hex([]byte(r.signers))
			if bad == "signers" {
				root = strings.Repeat("0", 64)
			}
			exact := ""
			if bad == "recorded patch" {
				newer, err := fabricatedTag(r.key.Priv, "v1.2.4", commit, []byte("New patch"))
				if err != nil {
					t.Fatal(err)
				}
				store("v1.2.4", newer)
				exact = pinTag
			}
			if bad == "signers replaced" {
				real, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("REAL_GIT", real)
				other := newTestKey(t, r.dir, "another")
				write("other-signers", signersLine("test@example.org", "git,dendra-release", other)+"\n")
				wrapper := filepath.Join(r.dir, "git")
				script := `#!/bin/bash
if [[ $* == *:chain/app/upgrades.go ]]; then cp "$2/other-signers" "$2/docker/RELEASE_SIGNERS"; fi
exec "$REAL_GIT" "$@"
`
				if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", r.dir+":"+os.Getenv("PATH"))
				r.key = other
			}
			pin, err := governedImage(repo, root, plan, exact, pinBase, r.transport())
			if bad == "valid" || bad == "recorded patch" {
				if err != nil || pin == nil || pin.Reference != pinMinerGoRef {
					t.Fatalf("valid release: %v, %v", pin, err)
				}
			} else if err == nil || pin != nil {
				t.Fatalf("accepted %s release: %v", bad, pin)
			}
		})
	}
}
