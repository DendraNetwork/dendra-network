package app

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The guard that ties an upgrade plan's name to the consensus epoch and keeps release numbers out of it (G30). A
// plan voted on chain is named after the epoch it
// brings, epoch-<N>-<words>, never after a release number: a release can be withdrawn and its name burned, while a
// plan name is written into every node's state for good (cosmossdk.io/x/upgrade keeps the done height under it).
//
// The rules, read on this tree:
//   - every name the binary knows (upgradePlans, and UpgradeEpoch15, kept for the tools of dendra-testnet) has the
//     form epoch-<N>-<lowercase words> and none looks like a release number;
//   - N is at most the epoch on line 1 of docker/CONSENSUS_EPOCH, the epoch this tree builds;
//   - when upgradePlans is not empty, its highest N is that epoch: the tree that registers the plan of epoch N is
//     the tree that builds epoch N (the plan and the number move together: a release that brings a new epoch
//     raises the minor number by one);
//   - names are unique;
//   - every plan-shaped literal in the miner's Go sources (the miner compiles the name it asks the chain about,
//     cmd/dendra-miner/internal/presence/epoch.go::Epoch15Plan and cmd/dendra-miner/chain.go) is a name this
//     binary knows.

var (
	planNameRE    = regexp.MustCompile(`^epoch-([1-9][0-9]*)(-[a-z0-9]+)+$`)
	releaseLikeRE = regexp.MustCompile(`v?[0-9]+[.][0-9]+([.][0-9]+)?`)
	planLiteralRE = regexp.MustCompile(`"(epoch-[0-9]+(-[a-z0-9]+)*)"`)
)

// planNameFaults returns every rule the names break, given the epoch the tree builds. registered is upgradePlans,
// retired the names kept for an earlier network's tools.
func planNameFaults(registered, retired []string, epoch int) []string {
	var faults []string
	seen := map[string]bool{}
	highest := 0
	allRead := true // every registered name parsed: only then is the highest one a fact to compare
	check := func(name string, isRegistered bool) {
		if seen[name] {
			faults = append(faults, fmt.Sprintf("%q is named twice", name))
			return
		}
		seen[name] = true
		if releaseLikeRE.MatchString(name) {
			faults = append(faults, fmt.Sprintf("%q carries a release number: a plan is named after its epoch", name))
			allRead = allRead && !isRegistered
			return
		}
		m := planNameRE.FindStringSubmatch(name)
		if m == nil {
			faults = append(faults, fmt.Sprintf("%q is not of the form epoch-<N>-<lowercase words>", name))
			allRead = allRead && !isRegistered
			return
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			faults = append(faults, fmt.Sprintf("%q: unreadable epoch %q", name, m[1]))
			allRead = allRead && !isRegistered
			return
		}
		if n > epoch {
			faults = append(faults, fmt.Sprintf("%q names epoch %d, above the epoch %d this tree builds (docker/CONSENSUS_EPOCH)", name, n, epoch))
		}
		if isRegistered && n > highest {
			highest = n
		}
	}
	for _, name := range registered {
		check(name, true)
	}
	for _, name := range retired {
		check(name, false)
	}
	// Above the epoch is already a fault of the name itself; below it, the tree builds an epoch no plan brings.
	if len(registered) > 0 && allRead && highest < epoch {
		faults = append(faults, fmt.Sprintf("the highest registered plan brings epoch %d, and this tree builds epoch %d (docker/CONSENSUS_EPOCH): the plan of an epoch is registered by the tree that builds it", highest, epoch))
	}
	return faults
}

// literalFaults returns the plan-shaped literals of src that are not known names.
func literalFaults(file string, src []byte, known map[string]bool) []string {
	var faults []string
	for _, m := range planLiteralRE.FindAllSubmatch(src, -1) {
		if name := string(m[1]); !known[name] {
			faults = append(faults, fmt.Sprintf("%s names the plan %q, which this binary does not know (chain/app/upgrades.go)", file, name))
		}
	}
	return faults
}

// treeEpoch reads line 1 of docker/CONSENSUS_EPOCH: digits only, or an error (an unread epoch is not an epoch).
func treeEpoch(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docker", "CONSENSUS_EPOCH"))
	if err != nil {
		t.Fatalf("docker/CONSENSUS_EPOCH is not readable: %v", err)
	}
	line, _, _ := strings.Cut(strings.ReplaceAll(string(b), "\r", ""), "\n")
	line = strings.TrimSpace(line)
	if !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(line) {
		t.Fatalf("line 1 of docker/CONSENSUS_EPOCH is %q, not an epoch number", line)
	}
	n, err := strconv.Atoi(line)
	if err != nil {
		t.Fatalf("line 1 of docker/CONSENSUS_EPOCH: %v", err)
	}
	return n
}

func TestUpgradePlanNamesFollowTheTreeEpoch(t *testing.T) {
	epoch := treeEpoch(t)
	if faults := planNameFaults(upgradePlans, []string{UpgradeEpoch15}, epoch); len(faults) > 0 {
		t.Fatalf("upgrade plan names break %d rule(s):\n  %s", len(faults), strings.Join(faults, "\n  "))
	}
}

func TestMinerCompilesOnlyKnownPlanNames(t *testing.T) {
	known := map[string]bool{UpgradeEpoch15: true}
	for _, n := range upgradePlans {
		known[n] = true
	}
	root := filepath.Join("..", "cmd", "dendra-miner")
	var faults []string
	files := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		faults = append(faults, literalFaults(filepath.ToSlash(path), src, known)...)
		return nil
	})
	if err != nil {
		t.Fatalf("reading the miner's sources under %s: %v", root, err)
	}
	if files == 0 {
		t.Fatalf("no Go source read under %s: the guard measured nothing", root)
	}
	if len(faults) > 0 {
		sort.Strings(faults)
		t.Fatalf("%d plan name(s) compiled in the miner are unknown:\n  %s", len(faults), strings.Join(faults, "\n  "))
	}
}

// The rules on fabricated trees: each case breaks one rule, and the clean case passes.
func TestUpgradePlanNameFaultsOnFabricatedTrees(t *testing.T) {
	retired := []string{"epoch-15-jurors-are-judges"}
	cases := []struct {
		name       string
		registered []string
		epoch      int
		want       string // a fragment of the one expected fault, "" for none
	}{
		{"no plan, epoch 15", nil, 15, ""},
		{"no plan, epoch 16", nil, 16, ""},
		{"plan of the tree's epoch", []string{"epoch-16-judges-are-paid"}, 16, ""},
		{"two plans, highest is the tree's", []string{"epoch-16-a", "epoch-17-b"}, 17, ""},
		{"release number as a name", []string{"v1.1.0"}, 16, "carries a release number"},
		{"release number inside an epoch name", []string{"epoch-16-v1.1.0"}, 16, "carries a release number"},
		{"bare epoch, no words", []string{"epoch-16"}, 16, "not of the form"},
		{"uppercase words", []string{"epoch-16-Judges"}, 16, "not of the form"},
		{"plan above the tree's epoch", []string{"epoch-17-early"}, 16, "above the epoch 16"},
		{"plan below the tree's epoch", []string{"epoch-16-late"}, 17, "the highest registered plan brings epoch 16"},
		{"same name twice", []string{"epoch-16-a", "epoch-16-a"}, 16, "named twice"},
		{"retired name re-registered", []string{"epoch-15-jurors-are-judges"}, 15, "named twice"},
		{"retired name above an older tree", nil, 14, "above the epoch 14"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			faults := planNameFaults(c.registered, retired, c.epoch)
			if c.want == "" {
				if len(faults) > 0 {
					t.Fatalf("expected no fault, got %q", faults)
				}
				return
			}
			if len(faults) != 1 || !strings.Contains(faults[0], c.want) {
				t.Fatalf("expected one fault containing %q, got %q", c.want, faults)
			}
		})
	}
}

func TestMinerPlanLiteralFaultsOnFabricatedSources(t *testing.T) {
	known := map[string]bool{"epoch-15-jurors-are-judges": true}
	clean := []byte("const p = \"epoch-15-jurors-are-judges\"\nvar s = \"epoch\"\n")
	if f := literalFaults("clean.go", clean, known); len(f) > 0 {
		t.Fatalf("clean source: unexpected faults %q", f)
	}
	drift := []byte("d, err := read(\"query\", \"upgrade\", \"applied\", \"--\", \"epoch-15-jurors-are-judge\")\n")
	if f := literalFaults("drift.go", drift, known); len(f) != 1 || !strings.Contains(f[0], "epoch-15-jurors-are-judge\"") {
		t.Fatalf("a drifted literal must be refused, got %q", f)
	}
	next := []byte("const p = \"epoch-16-judges-are-paid\"\n")
	if f := literalFaults("next.go", next, known); len(f) != 1 {
		t.Fatalf("a plan the binary does not register must be refused, got %q", f)
	}
}
