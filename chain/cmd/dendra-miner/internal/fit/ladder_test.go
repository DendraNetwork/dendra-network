package fit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// ladderRow is one row of deploy/hw_probe.sh::`LADDER`: the tier, the budget it needs in MB, its candidates.
type ladderRow struct {
	tier   int
	minMB  uint64
	models string
}

// readLadder reads the `LADDER` of the shipped probe, so that no copy of its figures lives in a test.
func readLadder(t *testing.T, root string) []ladderRow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "deploy", "hw_probe.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []ladderRow
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case !in && line == `LADDER="`:
			in = true
		case in && line == `"`:
			return rows
		case in && strings.TrimSpace(line) != "":
			f := strings.SplitN(line, "|", 3)
			if len(f) != 3 {
				t.Fatalf("a row of the ladder is not tier|min|models: %q", line)
			}
			tier, err1 := strconv.Atoi(f[0])
			minMB, err2 := strconv.ParseUint(f[1], 10, 64)
			if err1 != nil || err2 != nil {
				t.Fatalf("a row of the ladder has no figures: %q", line)
			}
			rows = append(rows, ladderRow{tier, minMB, f[2]})
		}
	}
	t.Fatal("the ladder is not in deploy/hw_probe.sh")
	return nil
}

// modelBudgetRow is one row of deploy/hw_probe.sh::`MODEL_BUDGET`: the tier, the weights of its model in MB and the
// budget the model asks of the card in MB.
type modelBudgetRow struct {
	tier                int
	weightsMB, budgetMB uint64
}

// readModelBudget reads the `MODEL_BUDGET` of the shipped probe.
func readModelBudget(t *testing.T, root string) []modelBudgetRow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "deploy", "hw_probe.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []modelBudgetRow
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case !in && line == `MODEL_BUDGET="`:
			in = true
		case in && line == `"`:
			return rows
		case in && strings.TrimSpace(line) != "":
			f := strings.Split(line, "|")
			if len(f) != 3 {
				t.Fatalf("a row of the model budget is not tier|weights|budget: %q", line)
			}
			tier, err1 := strconv.Atoi(f[0])
			w, err2 := strconv.ParseUint(f[1], 10, 64)
			bud, err3 := strconv.ParseUint(f[2], 10, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				t.Fatalf("a row of the model budget has no figures: %q", line)
			}
			rows = append(rows, modelBudgetRow{tier, w, bud})
		}
	}
	t.Fatal("the model budget is not in deploy/hw_probe.sh")
	return nil
}

// classFor is the min_mem_mb a record declares for a card class whose probe threshold is th: the smallest one whose
// class (ClassMB) is th, so the registry's declaration and the probe's class edge are the same card.
func classFor(t *testing.T, th uint64) uint64 {
	t.Helper()
	for m := th; m <= th*2; m++ {
		if (Entry{MinMemMB: m}).ClassMB() == th {
			return m
		}
	}
	t.Fatalf("no min_mem_mb has the class %d MB", th)
	return 0
}

// probeTable is the catalog the probe's own tables describe: one entry per tier that serves a model, its card class
// the ladder's minimum (classFor) and its weights those of MODEL_BUDGET, so its budget is the probe's.
func probeTable(t *testing.T, root string) Table {
	t.Helper()
	budgets := map[int]uint64{}
	for _, r := range readModelBudget(t, root) {
		budgets[r.tier] = r.weightsMB
	}
	var table Table
	for _, r := range readLadder(t, root) {
		if r.minMB > 0 {
			table = append(table, Entry{ID: fmt.Sprintf("tier-%d", r.tier), MinMemMB: classFor(t, r.minMB), WeightsMB: budgets[r.tier]})
		}
	}
	return table
}

// TestDecidedClassesAreTheProbesWithinOneMB: the registry declares the five decided models by card class (8192,
// 12288, 24576, 32768 and 49152 MB, chain/app/genesis_mainnet_models.go::decidedModelPrices); the class a card
// reaches (ClassMB, 98 percent) is the probe's threshold, to the MB for four of them and within 1 MB for the 48 GB
// one, where the probe rounds twice.
func TestDecidedClassesAreTheProbesWithinOneMB(t *testing.T) {
	rows := readLadder(t, repoRoot(t))
	decided := []uint64{49152, 32768, 24576, 12288, 8192}
	var thresholds []uint64
	for _, r := range rows {
		if r.minMB > 0 {
			thresholds = append(thresholds, r.minMB)
		}
	}
	if len(thresholds) != len(decided) {
		t.Fatalf("the ladder has %d classes, the genesis %d", len(thresholds), len(decided))
	}
	for i, class := range decided {
		got, want := (Entry{MinMemMB: class}).ClassMB(), thresholds[i]
		if got != want && got+1 != want {
			t.Errorf("class %d MB: ClassMB %d, the probe says %d", class, got, want)
		}
	}
}

// TestRegistryAtTheLadderValuesAgreesWithTheProbe: a registry whose records declare the probe's classes (read from
// the ladder of deploy/hw_probe.sh, the Q6 and Q8 rows of the 32 and 48 GB cards among them) and carry the weights of its
// MODEL_BUDGET gives, through the catalog and the pick, the tier the shipped probe gives, on the cards at each edge:
// the smallest card that reaches the class, and one MB less and one MB more. The probe is run, not read.
func TestRegistryAtTheLadderValuesAgreesWithTheProbe(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available: the probe is not run here")
	}
	root := repoRoot(t)
	rows := readLadder(t, root)
	// The rows the bench stands on: Q6 and Q8 of the 27B model are tiers 6 and 7, by name and by figure.
	byTier := map[int]ladderRow{}
	for _, r := range rows {
		byTier[r.tier] = r
	}
	if q6, q8 := byTier[6], byTier[7]; !strings.Contains(q6.models, "q6_K") || !strings.Contains(q8.models, "q8_0") || q6.minMB == 0 || q8.minMB <= q6.minMB {
		t.Fatalf("the ladder no longer has the Q6 row at tier 6 and the Q8 row at tier 7: %+v %+v", q6, q8)
	}
	weights := map[int]uint64{}
	for _, b := range readModelBudget(t, root) {
		weights[b.tier] = b.weightsMB
	}
	var recs []record
	for _, r := range rows {
		if r.minMB > 0 {
			if weights[r.tier] == 0 {
				t.Fatalf("tier %d serves a model and the probe has no weights for it", r.tier)
			}
			recs = append(recs, textW(fmt.Sprintf("tier-%d", r.tier), classFor(t, r.minMB), weights[r.tier]<<20))
		}
	}
	entries, err := (&RegistryCatalog{Chain: registryAt(t, 100, recs...)}).Entries()
	if err != nil || len(entries) != len(recs) {
		t.Fatalf("%v: %d entries of %d records", err, len(entries), len(recs))
	}
	tierOf := func(c Card) int {
		ch, err := Pick([]Card{c}, entries, "")
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(ch.Entry.ID, "tier-"))
		return n
	}
	for i, r := range rows {
		// A row every budget reaches (tier 0, no model) has no edge to hold.
		if r.minMB == 0 {
			continue
		}
		// The smallest card that reaches the class is the ladder's own figure: the records declare it.
		edge := r.minMB
		// The tier under this one is the next row: tier numbers are not contiguous (the ladder holds the five
		// classes of the genesis registry, and keeps each tier's number).
		below := 0
		if i+1 < len(rows) {
			below = rows[i+1].tier
		}
		for _, c := range []struct {
			total uint64
			want  int
		}{{edge - 1, below}, {edge, r.tier}, {edge + 1, r.tier}} {
			cd := card(c.total, 0)
			if p, g := probeTier(t, root, bash, cd.TotalMB, cd.FreeMB), tierOf(cd); p != c.want || g != c.want {
				t.Fatalf("tier %d (%d MB), card of %d MB: probe tier %d, fit tier %d, want %d", r.tier, r.minMB, c.total, p, g, c.want)
			}
		}
	}
}
