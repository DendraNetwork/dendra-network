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

// TestRegistryAtTheLadderValuesAgreesWithTheProbe: a registry whose min_mem_mb are the probe's `LADDER` minimums
// (read from deploy/hw_probe.sh, the Q6 and Q8 rows of the 32 and 48 GB cards, 27296 and 40944 MB, among them)
// gives, through the catalog and the pick, the tier the shipped probe gives, on the cards at each edge: the
// smallest card whose budget reaches the row, and one MB less and one MB more. The probe is run, not read.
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
	var recs []record
	for _, r := range rows {
		if r.minMB > 0 {
			recs = append(recs, text(fmt.Sprintf("tier-%d", r.tier), r.minMB))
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
		edge := (r.minMB*100 + BudgetPercent - 1) / BudgetPercent
		for edge*BudgetPercent/100 < r.minMB {
			edge++
		}
		for edge > 1 && (edge-1)*BudgetPercent/100 >= r.minMB {
			edge--
		}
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
