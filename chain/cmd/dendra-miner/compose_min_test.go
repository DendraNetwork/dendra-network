package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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
	withoutJoin := func(f string) (string, error) {
		if f == "deploy/join.sh" {
			return "", nil
		}
		return composeMinMarker + "\n", nil
	}
	if ok, who := installersRequireNewer(withoutJoin); ok || who != "deploy/join.sh" {
		t.Fatalf("the validator installer lacks the marker: %v %s", ok, who)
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

func TestMainnetComposeGoPIDBudgets(t *testing.T) {
	// The per-process allowances include runtime threads beyond the four Go schedulers.
	// Engine runners also have native threads, budgeted for a 384-CPU host.
	const goThreads = 16
	minimum := map[string]int{
		"engine-volumes":   goThreads + 16,
		"ollama":           goThreads + 4*(goThreads+2*384) + 944,
		"ollama-cpu":       goThreads + 4*(goThreads+2*384) + 944,
		"model-init":       goThreads + 16,
		"judge-model-init": goThreads + 16,
		"miner":            19*goThreads + 16,
		"inventory-init":   goThreads + 16,
		"hw-reader":        goThreads + 32 + 16,
		"search-door":      goThreads + 16,
		"searcher":         goThreads + 16,
		"upnp":             goThreads + 16,
		"node":             64 + 2*goThreads + 32,
		"node-observer":    goThreads + 16,
		"card-net":         8, // The namespace holder runs sh and sleep.
		"node-rpc-socket":  goThreads + 16,
		"node-share":       goThreads + 16,
		// Looking up local interfaces can block a thread for each client.
		"node-link": goThreads + nodeRPCForwardClients + 16,
	}
	dir := filepath.Join(composeRepoRoot(t), "deploy", "mainnet-miner")
	files, err := filepath.Glob(filepath.Join(dir, "docker-compose*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, path := range files {
		name := filepath.Base(path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var compose struct {
			Services map[string]struct {
				Environment map[string]*string
				PIDsLimit   *int `yaml:"pids_limit"`
			}
		}
		if err := yaml.Unmarshal(data, &compose); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for service, cfg := range compose.Services {
			if service == "node-net" || service == "search-tool" { // The namespace holder runs sh and sleep, and SearXNG is in Python.
				continue
			}
			t.Run(name+"/"+service, func(t *testing.T) {
				want, ok := minimum[service]
				if !ok {
					t.Fatal("classify the service and budget its Go processes")
				}
				definesService := name == "docker-compose.yml" || name == "docker-compose.node-share.yml" ||
					((name == "docker-compose.node.yml" || name == "docker-compose.node-link.yml") && service != "miner")
				if definesService {
					seen[service] = true
				}
				if got, set := cfg.Environment["GOMAXPROCS"]; (definesService && service != "card-net") || set {
					if got == nil {
						t.Error("missing GOMAXPROCS, want the fixed budget of 4")
					} else if *got != "4" {
						t.Errorf("GOMAXPROCS = %q, want the fixed budget of 4", *got)
					}
				}
				if cfg.PIDsLimit != nil && *cfg.PIDsLimit < want {
					t.Errorf("pids_limit = %d, want at least %d", *cfg.PIDsLimit, want)
				}
				if definesService && cfg.PIDsLimit == nil {
					t.Errorf("missing pids_limit, want at least %d", want)
				}
			})
		}
	}
	for service := range minimum {
		if !seen[service] {
			t.Errorf("no mainnet Compose definition for %s", service)
		}
	}
}
