package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var governedName = regexp.MustCompile(`^epoch-([1-9][0-9]*)(-[a-z0-9]+)+$`)

// governedImage binds the voted name to a handler in the signed tree and the
// miner-go digest to the signed release sums. Repeat both checks at the halt.
func governedImage(repo, recorded, plan, tag, base string, rt http.RoundTripper) (*imagePinResult, error) {
	m := governedName.FindStringSubmatch(plan)
	if m == nil {
		return nil, fmt.Errorf("invalid upgrade plan %q", plan)
	}
	epoch, err := strconv.ParseUint(m[1], 10, 63)
	if err != nil {
		return nil, err
	}
	keys, err := os.ReadFile(filepath.Join(repo, "docker", "RELEASE_SIGNERS"))
	if err != nil || sha256Hex(keys) != recorded {
		return nil, fmt.Errorf("release signers differ from the installed trust root")
	}
	set, err := parseSigners(keys)
	if err != nil {
		return nil, err
	}
	if res := gitIn(repo, "fetch", "--no-tags", "origin", "refs/tags/revoke-*:refs/tags/revoke-*"); !res.ok() {
		return nil, fmt.Errorf("refresh release revocations: %s", res.both())
	}
	revoked, _, failure := imagePinRevocations(repo, set)
	if failure != nil {
		return nil, fmt.Errorf("%s", failure.why)
	}
	list := gitIn(repo, "ls-remote", "--refs", "--tags", "origin", "v1.*")
	if !list.ok() {
		return nil, fmt.Errorf("list releases: %s", list.both())
	}
	tags, _ := parseRemoteTags(list.text())
	private := "refs/dendra-governed/" + strconv.Itoa(os.Getpid())
	defer gitIn(repo, "update-ref", "-d", private)
	for _, t := range tags {
		ref := "refs/tags/" + t.Name
		if tag != "" && t.Name != tag || revoked.Tags[t.Name] {
			continue
		}
		if res := gitIn(repo, "fetch", "--no-tags", "--no-write-fetch-head", "origin", "+"+ref+":"+private); !res.ok() {
			return nil, fmt.Errorf("fetch %s: %s", t.Name, res.both())
		}
		if got := gitIn(repo, "rev-parse", "--verify", private); !got.ok() || got.text() != t.Obj {
			return nil, fmt.Errorf("release %s moved during verification", t.Name)
		}
		raw := gitIn(repo, "cat-file", "tag", t.Obj)
		if !raw.ok() {
			continue
		}
		obj, err := parseTagObject(raw.Out)
		if err != nil || obj.one("tag") != t.Name || obj.one("type") != "commit" || !hex40RE.MatchString(obj.one("object")) {
			continue
		}
		signer, refused := tagSignature(obj, t.Name, set)
		if refused != nil || revoked.Keys[signer.Fingerprint] {
			continue
		}
		commit := obj.one("object")
		gate := gitIn(repo, "show", commit+":docker/CONSENSUS_EPOCH")
		line, _, _ := strings.Cut(gate.text(), "\n")
		if !gate.ok() || line != m[1] {
			continue
		}
		if f := gitIn(repo, "show", commit+":docker/RELEASE_SIGNERS"); !f.ok() || sha256Hex(f.Out) != recorded {
			return nil, fmt.Errorf("%s changes the installed release signers", t.Name)
		}
		source := gitIn(repo, "show", commit+":chain/app/upgrades.go")
		if !source.ok() {
			return nil, fmt.Errorf("read registered upgrade plans of %s", t.Name)
		}
		plans := readPlans(source.text())
		if plans.State == "unreadable" {
			return nil, fmt.Errorf("%s: %s", t.Name, plans.Why)
		}
		if !slices.Contains(strings.Fields(plans.Plans), plan) {
			continue
		}
		args := []string{"--tag", t.Name, "--file", "miner-go-image.txt", "--kit", repo, "--min-epoch", m[1]}
		if base != "" {
			args = append(args, "--base", base)
		}
		a, f := parseImagePinArgs(args)
		if f != nil {
			return nil, fmt.Errorf("%s", f.why)
		}
		pin, f := imagePinWithSigners(a, rt, set)
		if f != nil {
			return nil, fmt.Errorf("%s: %s", t.Name, f.why)
		}
		if pin.ConsensusEpoch != epoch {
			return nil, fmt.Errorf("%s image has epoch %d, plan needs %d", t.Name, pin.ConsensusEpoch, epoch)
		}
		if res := gitIn(repo, "update-ref", ref, t.Obj); !res.ok() {
			return nil, fmt.Errorf("record verified release %s: %s", t.Name, res.both())
		}
		return pin, nil
	}
	return nil, fmt.Errorf("no signed, unrevoked mainnet release registers %s at epoch %d", plan, epoch)
}
