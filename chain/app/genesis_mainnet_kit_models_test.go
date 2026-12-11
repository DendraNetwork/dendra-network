package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The miner kit's model ladder against the models of the mainnet genesis (G167). deploy/hw_probe.sh decides, from the
// memory of a card, the tier of the machine and the model it serves; the chain accepts only the work models of its
// genesis registry, decided by id (decidedModelPrices: the id names the card class, ClassMemMb its memory) and by file
// (decidedModelWeights: repository, revision, file, SHA-256). A kit that proposes another model to a card of a class
// proposes a model the chain refuses.
//
// The probe is run, not read: the shipped file under bash, on a machine with one fake card (a fake nvidia-smi and a fake
// free on a PATH that holds nothing else), and its JSON answer is read. Its two tables are read from its text only to
// know which tier names which id: LADDER (tier|minimum card memory in MB|the engine tag) and GENESIS_MODELS (tier|id|
// repository|revision|file|sha256). Every property gets one of three answers, never two: equal, different, or not
// measured (the probe did not run, its answer did not parse, a table is missing). The case is red on a different and on
// a not measured alike, and says which.
//
// Per decided id, in the order of the card classes:
//   class      a card of exactly ClassMemMb is a miner whose tier is the tier GENESIS_MODELS gives this id, and the model
//              it serves is the engine tag of the decided file (decidedWeights.EngineTag);
//   floor      a card of the class below (the next smaller ClassMemMb; under the smallest class, a card of 6 GB, the class
//              cards come in under 8 GB) is not served this id; under the smallest class it is served no model at all;
//   repo, revision, file, sha256   the row of GENESIS_MODELS for this id against decidedModelWeights.
// And once: the ids of GENESIS_MODELS are exactly the decided ids, one row each (a tier in excess or missing is a gap);
// every LADDER row that names a tag names one, and has its GENESIS_MODELS row; a LADDER row without a tag serves no
// model and sits under the smallest class.
//
// What it does not measure: that the engine tag pulls that file today. EngineTag names an Ollama library model whose
// model layer was read on registry.ollama.ai, a network reading made the day a tag is written (recorded with
// G167), not here; on the mainnet the miner serves a blob only when its SHA-256 is the registry's.

// smallestClassBelowMb is the card under the smallest decided class: 6 GB cards are the class sold under 8 GB.
const smallestClassBelowMb = 6 * 1_024

// A card of a class reports a little less than the class's memory (8188 MB for 8192, 32607 for 32768: up to about
// 0.5% under it), and must still reach the class; a card 3% under a class is a card of a smaller class (an 11 GB card
// under the 12 GB class), and must take the class below. The probe's rule is that a card reaches a class at 98% of
// its memory (deploy/hw_probe.sh::LADDER); these two cards hold it on each side.
const (
	kitReportedPermille = 994
	kitBelowPercent     = 97
)

type kitVerdict struct{ what, answer, detail string }

type kitLadderRow struct {
	tier  int
	minMB uint64
	tags  []string
}

type kitGenesisRow struct {
	tier                     int
	id, repo, rev, path, sha string
}

// kitProbePath is the shipped probe, or DENDRA_KIT_PROBE (a mutated copy, for the sabotage of this case).
func kitProbePath(t *testing.T) string {
	if p := os.Getenv("DENDRA_KIT_PROBE"); p != "" {
		return p
	}
	deploy := filepath.Join("..", "..", "deploy")
	if _, err := os.Stat(deploy); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not in this tree: no kit to hold to the genesis", deploy)
	}
	// Absolute: the probe runs in a folder of its own (kitRunProbeRaw), where a relative path names nothing.
	p, err := filepath.Abs(filepath.Join(deploy, "hw_probe.sh"))
	if err != nil {
		t.Fatalf("the probe's path: %v", err)
	}
	return p
}

// kitBlock is the body of `NAME="` ... `"` in the probe's text, or an error when it is not there exactly once.
func kitBlock(text, name string) ([]string, error) {
	re := regexp.MustCompile(`(?ms)^` + name + `="\n(.*?)^"$`)
	m := re.FindAllStringSubmatch(text, -1)
	if len(m) != 1 {
		return nil, fmt.Errorf("%s=\"...\" is written %d times in the probe, not once", name, len(m))
	}
	var rows []string
	for _, ln := range strings.Split(m[0][1], "\n") {
		if strings.TrimSpace(ln) != "" {
			rows = append(rows, ln)
		}
	}
	return rows, nil
}

func kitReadLadder(text string) ([]kitLadderRow, error) {
	lines, err := kitBlock(text, "LADDER")
	if err != nil {
		return nil, err
	}
	var rows []kitLadderRow
	for _, ln := range lines {
		f := strings.Split(ln, "|")
		if len(f) != 3 {
			return nil, fmt.Errorf("a LADDER row is not tier|min|tags: %q", ln)
		}
		tier, err1 := strconv.Atoi(f[0])
		minMB, err2 := strconv.ParseUint(f[1], 10, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("a LADDER row has no figures: %q", ln)
		}
		var tags []string
		if f[2] != "" {
			tags = strings.Split(f[2], ",")
		}
		rows = append(rows, kitLadderRow{tier, minMB, tags})
	}
	return rows, nil
}

func kitReadGenesis(text string) ([]kitGenesisRow, error) {
	lines, err := kitBlock(text, "GENESIS_MODELS")
	if err != nil {
		return nil, err
	}
	var rows []kitGenesisRow
	for _, ln := range lines {
		f := strings.Split(ln, "|")
		if len(f) != 6 {
			return nil, fmt.Errorf("a GENESIS_MODELS row is not tier|id|repository|revision|file|sha256: %q", ln)
		}
		tier, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("a GENESIS_MODELS row has no tier: %q", ln)
		}
		rows = append(rows, kitGenesisRow{tier, f[1], f[2], f[3], f[4], f[5]})
	}
	return rows, nil
}

type kitProbeAnswer struct {
	Tier  int     `json:"tier"`
	Model string  `json:"model"`
	Role  *string `json:"role"`
}

// kitRunProbe runs the probe on one fake card of totalMB (all of it free) and 16 000 MB of RAM, under the judge's floor,
// so that the role is the card's alone.
func kitRunProbe(t *testing.T, bash, probe, bin string, totalMB uint64) (kitProbeAnswer, error) {
	out, err := kitRunProbeRaw(t, bash, probe, bin, totalMB, "--no-docker", "--json", "x")
	if err != nil {
		return kitProbeAnswer{}, err
	}
	var a kitProbeAnswer
	if err := json.Unmarshal(out, &a); err != nil {
		return kitProbeAnswer{}, fmt.Errorf("the probe's answer on a card of %d MB is not JSON: %v", totalMB, err)
	}
	return a, nil
}

// kitRunProbeRaw runs the probe with args on the fake card of totalMB, in a folder of its own, and returns what it wrote.
func kitRunProbeRaw(t *testing.T, bash, probe, bin string, totalMB uint64, args ...string) ([]byte, error) {
	cmd := exec.Command(bash, append([]string{probe}, args...)...)
	cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir(), "LC_ALL=C", "FAKE_VRAM=" + strconv.FormatUint(totalMB, 10)}
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("the probe did not run on a card of %d MB: %v", totalMB, err)
	}
	return out, nil
}

// kitListedModel is the model field (the sixth of eight) of the one line --list-gpus writes for the fake card: the
// field deploy/join.sh::plan_gpu_slots reads to give each card its model, "-" when none fits.
func kitListedModel(t *testing.T, bash, probe, bin string, totalMB uint64) (string, error) {
	out, err := kitRunProbeRaw(t, bash, probe, bin, totalMB, "--list-gpus")
	if err != nil {
		return "", err
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) != "" {
			lines = append(lines, sc.Text())
		}
	}
	if len(lines) != 1 {
		return "", fmt.Errorf("--list-gpus wrote %d lines for one card of %d MB", len(lines), totalMB)
	}
	f := strings.Split(lines[0], "|")
	if len(f) != 8 {
		return "", fmt.Errorf("the --list-gpus line for a card of %d MB has %d fields, not 8: %q", totalMB, len(f), lines[0])
	}
	return f[5], nil
}

// kitFakeBin is a PATH with the tools the probe calls and a fake nvidia-smi and free.
func kitFakeBin(t *testing.T) (string, error) {
	bin := t.TempDir()
	for _, tool := range []string{"awk", "sed", "grep", "tr", "cut", "cat", "sha256sum", "hostname", "nproc", "head", "env", "df"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			return "", fmt.Errorf("%s is not available", tool)
		}
		if err := os.Symlink(real, filepath.Join(bin, tool)); err != nil {
			return "", err
		}
	}
	files := map[string]string{
		"free":       "#!/bin/sh\nprintf '              total        used        free\\nMem: 16000 1 1 1 1 1\\n'\n",
		"nvidia-smi": "#!/bin/sh\nprintf '0, GPU-00000000-0000-0000-0000-000000000000, 00000000:01:00.0, %s, %s, Fake Card\\n' \"$FAKE_VRAM\" \"$FAKE_VRAM\"\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			return "", err
		}
	}
	return bin, nil
}

func TestKitProbeServesTheGenesisModels(t *testing.T) {
	probe := kitProbePath(t)
	var verdicts []kitVerdict
	add := func(what, answer, format string, args ...any) {
		verdicts = append(verdicts, kitVerdict{what, answer, fmt.Sprintf(format, args...)})
	}
	equal := func(what string, got, want any) {
		if got == want {
			add(what, "equal", "%v", got)
		} else {
			add(what, "different", "the kit says %v, the genesis %v", got, want)
		}
	}
	defer func() {
		var bad []string
		for _, v := range verdicts {
			t.Logf("%-12s %-34s %s", v.answer, v.what, v.detail)
			if v.answer != "equal" {
				bad = append(bad, fmt.Sprintf("%s: %s (%s)", v.what, v.answer, v.detail))
			}
		}
		n := map[string]int{}
		for _, v := range verdicts {
			n[v.answer]++
		}
		t.Logf("KIT_MODELS_SUMMARY equal=%d different=%d not_measured=%d", n["equal"], n["different"], n["not measured"])
		if len(bad) > 0 {
			t.Errorf("the kit's ladder (%s) is not the genesis registry, %d gaps:\n  %s", probe, len(bad), strings.Join(bad, "\n  "))
		}
	}()

	// The ids, in the order of their card classes; the two decided tables hold the same ids.
	ids := make([]string, 0, len(decidedModelPrices))
	for id := range decidedModelPrices {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return decidedModelPrices[ids[i]].ClassMemMb < decidedModelPrices[ids[j]].ClassMemMb
	})
	for _, id := range ids {
		if _, ok := decidedModelWeights[id]; !ok {
			add(id+" weights", "not measured", "decidedModelWeights holds no file for this id")
		}
	}
	for id := range decidedModelWeights {
		if _, ok := decidedModelPrices[id]; !ok {
			add(id+" weights", "different", "decidedModelWeights holds an id decidedModelPrices does not")
		}
	}

	raw, err := os.ReadFile(probe)
	if err != nil {
		add("the probe", "not measured", "%v", err)
		return
	}
	ladder, errL := kitReadLadder(string(raw))
	genesis, errG := kitReadGenesis(string(raw))
	if errL != nil {
		add("LADDER", "not measured", "%v", errL)
		return
	}
	if errG != nil {
		// The classes are still measured: the cards are run, and each says what it is served.
		add("GENESIS_MODELS", "not measured", "%v", errG)
	}
	ladderOf := map[int]kitLadderRow{}
	for _, r := range ladder {
		ladderOf[r.tier] = r
	}
	rowOf := map[string]kitGenesisRow{}
	idOfTier := map[int]string{}
	for _, g := range genesis {
		if _, dup := rowOf[g.id]; dup {
			add("GENESIS_MODELS "+g.id, "different", "the id is written on two rows: a tier in excess")
			continue
		}
		rowOf[g.id] = g
		if prev, dup := idOfTier[g.tier]; dup {
			add(fmt.Sprintf("GENESIS_MODELS tier %d", g.tier), "different", "two ids on one tier (%s, %s)", prev, g.id)
		}
		idOfTier[g.tier] = g.id
		if _, decided := decidedModelPrices[g.id]; !decided {
			add("GENESIS_MODELS "+g.id, "different", "tier %d serves an id the genesis does not decide: a tier in excess", g.tier)
		}
		if l, ok := ladderOf[g.tier]; !ok || len(l.tags) != 1 {
			add(fmt.Sprintf("LADDER tier %d", g.tier), "different", "GENESIS_MODELS gives it %s, and LADDER has not exactly one tag on it", g.id)
		}
	}
	smallest := decidedModelPrices[ids[0]].ClassMemMb
	for _, l := range ladder {
		_, named := idOfTier[l.tier]
		switch {
		case len(l.tags) > 0 && !named:
			add(fmt.Sprintf("LADDER tier %d", l.tier), "different", "it serves %s, which GENESIS_MODELS does not tie to a decided id: a tier in excess", strings.Join(l.tags, ","))
		case len(l.tags) == 0 && l.minMB*100 >= smallest*98:
			add(fmt.Sprintf("LADDER tier %d", l.tier), "different", "it serves no model, on cards of the smallest class (%d MB) and above", smallest)
		}
	}

	bash, err := exec.LookPath("bash")
	if err != nil {
		add("the probe", "not measured", "bash is not available: the probe is not run")
		return
	}
	bin, err := kitFakeBin(t)
	if err != nil {
		add("the probe", "not measured", "%v", err)
		return
	}
	for i, id := range ids {
		class := decidedModelPrices[id].ClassMemMb
		row, has := rowOf[id]
		w, decided := decidedModelWeights[id]
		// A card of the class, at its full memory and at what such a card reports, is served the id.
		for _, card := range []uint64{class, class * kitReportedPermille / 1000} {
			what := fmt.Sprintf("%s class (card of %d MB)", id, card)
			a, err := kitRunProbe(t, bash, probe, bin, card)
			if err != nil {
				add(what, "not measured", "%v", err)
				continue
			}
			role := ""
			if a.Role != nil {
				role = *a.Role
			}
			got := fmt.Sprintf("tier %d, %s, %s", a.Tier, role, a.Model)
			switch {
			case !has:
				add(what, "different", "a card of the class gets %s, and GENESIS_MODELS ties no tier to this id", got)
			case !decided:
				add(what, "not measured", "a card of the class gets %s, and decidedModelWeights names no engine tag", got)
			default:
				equal(what, got, fmt.Sprintf("tier %d, miner, %s", row.tier, w.EngineTag))
			}
		}
		// The per-card line join.sh reads names the same model.
		if decided {
			what := fmt.Sprintf("%s --list-gpus (card of %d MB)", id, class)
			if m, err := kitListedModel(t, bash, probe, bin, class); err != nil {
				add(what, "not measured", "%v", err)
			} else {
				equal(what, m, w.EngineTag)
			}
		}
		// A card under the class takes the class below; under the smallest, no model, and no miner.
		floors := []uint64{class * kitBelowPercent / 100}
		if i == 0 {
			floors = append(floors, smallestClassBelowMb)
		}
		for _, below := range floors {
			what := fmt.Sprintf("%s floor (card of %d MB)", id, below)
			a, err := kitRunProbe(t, bash, probe, bin, below)
			if err != nil {
				add(what, "not measured", "%v", err)
				continue
			}
			got := idOfTier[a.Tier]
			if a.Model == "" {
				got = "no model"
			}
			role := "(no role)"
			if a.Role != nil {
				role = *a.Role
			}
			switch {
			case i == 0 && a.Model != "":
				add(what, "different", "a card under the smallest class is served %s (tier %d, %s)", a.Model, a.Tier, got)
			case i == 0 && (role == "refused" || role == "judge"):
				// RAM 16 000 MB: refused under the judge's floor, judge if that floor is ever set below it.
				add(what, "equal", "no model of the network for a card under the smallest class (role %s)", role)
			case i == 0:
				add(what, "different", "a card under the smallest class has no model, and the role %s, not refused or judge", role)
			case got == ids[i-1]:
				add(what, "equal", "tier %d, %s", a.Tier, got)
			case got == id:
				add(what, "different", "a card under the class is served this id (tier %d, %s)", a.Tier, a.Model)
			default:
				add(what, "different", "a card under the class gets %s (tier %d), not the class below, %s", got, a.Tier, ids[i-1])
			}
		}
		if i == 0 {
			what := fmt.Sprintf("%s --list-gpus floor (card of %d MB)", id, uint64(smallestClassBelowMb))
			if m, err := kitListedModel(t, bash, probe, bin, smallestClassBelowMb); err != nil {
				add(what, "not measured", "%v", err)
			} else {
				equal(what, m, "-")
			}
		}
		if !has || !decided {
			continue
		}
		equal(id+" repository", row.repo, w.HfRepo)
		equal(id+" revision", row.rev, w.HfRevision)
		equal(id+" file", row.path, w.Path)
		equal(id+" sha256", row.sha, w.Sha256)
	}
}
