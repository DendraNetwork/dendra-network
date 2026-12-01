package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The installers check only that `docker compose version` answers (deploy/mainnet-miner/install.sh,
// deploy/install.sh, deploy/join.sh): any Compose v2 is taken. A key that an older Compose v2 does not know makes it
// refuse the whole project, so a miner on an older Docker (a rented pod, an older distribution) would not start at
// all. `required:` (in depends_on, or in env_file) needs Compose 2.20 or later. This guard is red while a shipped
// compose file carries one and the installers do not require that version. The switch that lifts it is the line
// composeMinMarker in each installer, to be added together with the installer's own version check and its bench.
const composeMinMarker = "COMPOSE_MIN_VERSION=2.20"

var composeRequiredKey = regexp.MustCompile(`^\s+required:\s`)

// composeInstallers are the scripts that start a compose project for an operator.
var composeInstallers = []string{"deploy/mainnet-miner/install.sh", "deploy/install.sh", "deploy/join.sh"}

// composeNeedsNewer returns the lines of a compose file that need Compose 2.20 or later (comments aside).
func composeNeedsNewer(text string) []string {
	var hits []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if composeRequiredKey.MatchString(line) {
			hits = append(hits, strings.TrimSpace(line))
		}
	}
	return hits
}

// installersRequireNewer says whether every installer names the version, with the first one that does not.
func installersRequireNewer(read func(string) (string, error)) (bool, string) {
	for _, f := range composeInstallers {
		text, err := read(f)
		if err != nil {
			return false, f + " (" + err.Error() + ")"
		}
		found := false
		for _, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) == composeMinMarker {
				found = true
				break
			}
		}
		if !found {
			return false, f
		}
	}
	return true, ""
}

func composeRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "deploy", "mainnet-miner", "docker-compose.yml")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("deploy/mainnet-miner/docker-compose.yml not found above the package directory")
		}
		dir = up
	}
}

// The rule on fabricated files: a required key is caught, a comment is not, and the marker in every installer lifts it.
func TestComposeMinRuleOnFabricatedFiles(t *testing.T) {
	compose := "services:\n  miner:\n    depends_on:\n      eng:\n        condition: service_started\n        required: false\n"
	if hits := composeNeedsNewer(compose); len(hits) != 1 || hits[0] != "required: false" {
		t.Fatalf("a required key: %v", hits)
	}
	if hits := composeNeedsNewer("services:\n  miner:\n    # required: false is not used here\n    image: x\n"); len(hits) != 0 {
		t.Fatalf("a comment is caught: %v", hits)
	}
	all := func(text string) func(string) (string, error) {
		return func(string) (string, error) { return text, nil }
	}
	if ok, _ := installersRequireNewer(all("docker compose version >/dev/null\n")); ok {
		t.Fatal("an installer without the marker counts as requiring the version")
	}
	if ok, who := installersRequireNewer(all("#!/bin/bash\n" + composeMinMarker + "\n")); !ok {
		t.Fatalf("the marker in every installer is not seen: %s", who)
	}
	one := func(f string) (string, error) {
		if f == composeInstallers[0] {
			return composeMinMarker + "\n", nil
		}
		return "", nil
	}
	if ok, who := installersRequireNewer(one); ok || who != composeInstallers[1] {
		t.Fatalf("the marker in one installer only: %v %s", ok, who)
	}
}

// No shipped compose file needs a Compose newer than the installers require.
func TestShippedComposeFilesNeedNoNewerCompose(t *testing.T) {
	root := composeRepoRoot(t)
	read := func(rel string) (string, error) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		return string(b), err
	}
	if ok, _ := installersRequireNewer(read); ok {
		t.Skip("every installer requires " + composeMinMarker + ": the required key is allowed")
	}
	seen := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.Contains(name, "compose") || !(strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			return nil
		}
		seen++
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, hit := range composeNeedsNewer(string(b)) {
			t.Errorf("%s: %q needs Compose 2.20 or later, and the installers only check that a Compose v2 answers (%s is missing from them)", filepath.ToSlash(rel), hit, composeMinMarker)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("no compose file was read")
	}
	t.Logf("%d compose files read", seen)
}
