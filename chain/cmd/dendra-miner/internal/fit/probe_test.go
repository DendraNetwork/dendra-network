package fit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// probeTier runs the shipped probe, deploy/hw_probe.sh, on a machine with one fake card of the given total
// and free memory (a fake nvidia-smi and a fake free on a PATH that holds nothing else), and returns the tier
// it decides.
func probeTier(t *testing.T, root, bash string, total, free uint64) int {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range []string{"awk", "sed", "grep", "tr", "cut", "cat", "sha256sum", "hostname", "nproc", "head", "env", "df"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not available: the probe is not run here", tool)
		}
		if err := os.Symlink(real, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("free", "#!/bin/sh\nprintf '              total        used        free\nMem: 64000 1 1 1 1 1\n'\n")
	write("nvidia-smi", "#!/bin/sh\nprintf '0, GPU-00000000-0000-0000-0000-000000000000, 00000000:01:00.0, %s, %s, Fake Card\n' \"$FAKE_VRAM\" \"$FAKE_FREE\"\n")
	cmd := exec.Command(bash, filepath.Join(root, "deploy", "hw_probe.sh"), "--no-docker", "--json", "x")
	cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir(), "LC_ALL=C", "FAKE_VRAM=" + strconv.FormatUint(total, 10), "FAKE_FREE=" + strconv.FormatUint(free, 10)}
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}
	var j struct {
		Tier int `json:"tier"`
	}
	if err := json.Unmarshal(out, &j); err != nil {
		t.Fatalf("probe answer is not JSON: %v", err)
	}
	return j.Tier
}

// TestProbeAndFitOnTheSameCard fixes the two answers for one card. The probe judges the class of the card, on
// its total; fit picks for the moment, on what is free. On a card nothing else uses they are one answer, on
// each range of the hardware page; on a card in use they part, fit lower, and the probe does not move.
func TestProbeAndFitOnTheSameCard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available: the probe is not run here")
	}
	f := readTiers(t)
	var table Table
	for _, row := range f.Tiers {
		if row.MinBudgetMB > 0 {
			table = append(table, Entry{ID: fmt.Sprintf("tier-%d", row.Tier), MinMemMB: row.MinBudgetMB})
		}
	}
	root := repoRoot(t)
	tierOf := func(c Card) int {
		ch, err := Pick([]Card{c}, table, "")
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(ch.Entry.ID, "tier-"))
		return n
	}
	for _, r := range ranges {
		c := card(r.totalMB, 0)
		if p, g := probeTier(t, root, bash, c.TotalMB, c.FreeMB), tierOf(c); p != r.tier || g != r.tier {
			t.Fatalf("%s empty: probe tier %d, fit tier %d, want %d", r.name, p, g, r.tier)
		}
	}
	// The same cards with half their memory taken: the class does not change, the pick for the moment does. Half,
	// so that every range falls under its own class: a 16 GB card a third used still holds the 12 GB class it is in.
	for _, r := range ranges {
		c := card(r.totalMB, r.totalMB/2)
		p, g := probeTier(t, root, bash, c.TotalMB, c.FreeMB), tierOf(c)
		if p != r.tier {
			t.Fatalf("%s in use: probe tier %d moved from the class %d", r.name, p, r.tier)
		}
		if g >= p {
			t.Fatalf("%s in use: fit tier %d, not below the probe's %d", r.name, g, p)
		}
	}
}
