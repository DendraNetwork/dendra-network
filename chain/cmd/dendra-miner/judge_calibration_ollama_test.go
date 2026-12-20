//go:build calibration

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var (
	calibrationReportPath   = flag.String("calibration-report", "", "path for a new calibration JSON report")
	calibrationGateMode     = flag.Bool("calibration-gate", false, "fail if an honest case would be invalid")
	calibrationIDsPath      = flag.String("calibration-ids", "", "path to a file of whitespace-separated case IDs")
	calibrationExtraPaths   []string
	calibrationPrivatePaths []string
)

func init() {
	flag.Func("calibration-extra", "additional corpus path, repeatable", func(path string) error {
		calibrationExtraPaths = append(calibrationExtraPaths, path)
		return nil
	})
	flag.Func("calibration-private", "additional corpus path with counts-only reporting, repeatable", func(path string) error {
		calibrationPrivatePaths = append(calibrationPrivatePaths, path)
		return nil
	})
}

func calibrationLoadSet(t *testing.T, name, path string, private bool) calibrationSet {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("%s: cannot open corpus", name)
	}
	defer f.Close()
	cases, err := readCalibrationCorpus(f)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return calibrationSet{Name: name, Private: private, Cases: cases}
}

func calibrationSelectIDs(sets []calibrationSet, contents string) ([]calibrationSet, error) {
	ids := strings.Fields(contents)
	if len(ids) == 0 {
		return nil, fmt.Errorf("calibration ID file is empty")
	}
	found := make(map[string]bool, len(ids))
	for _, id := range ids {
		if _, exists := found[id]; exists {
			return nil, fmt.Errorf("duplicate calibration ID %q", id)
		}
		found[id] = false
	}
	var selected []calibrationSet
	for _, set := range sets {
		match := calibrationSet{Name: set.Name, Private: set.Private}
		for _, c := range set.Cases {
			seen, requested := found[c.ID]
			if !requested {
				continue
			}
			if seen {
				return nil, fmt.Errorf("calibration ID %q matches multiple corpora", c.ID)
			}
			found[c.ID] = true
			match.Cases = append(match.Cases, c)
		}
		if len(match.Cases) > 0 {
			selected = append(selected, match)
		}
	}
	for _, id := range ids {
		if !found[id] {
			return nil, fmt.Errorf("unknown calibration ID %q", id)
		}
	}
	return selected, nil
}

func TestCalibrationSelectIDs(t *testing.T) {
	sets := []calibrationSet{
		{Name: "honest", Cases: []calibrationCase{{ID: "one"}, {ID: "two"}}},
		{Name: "screen-attacks", Cases: []calibrationCase{{ID: "three"}}},
		{Name: "private-1", Private: true, Cases: []calibrationCase{{ID: "four"}, {ID: "three"}}},
	}
	got, err := calibrationSelectIDs(sets, " four\ntwo ")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "honest" || len(got[0].Cases) != 1 || got[0].Cases[0].ID != "two" ||
		got[1].Name != "private-1" || !got[1].Private || len(got[1].Cases) != 1 || got[1].Cases[0].ID != "four" {
		t.Fatalf("unexpected selection: %+v", got)
	}
	for _, ids := range []string{" ", "one one", "one missing", "three"} {
		if _, err := calibrationSelectIDs(sets, ids); err == nil {
			t.Errorf("accepted invalid selection %q", ids)
		}
	}
}

func TestJudgeCalibration(t *testing.T) {
	endpoint := judgeEndpoint(os.Getenv("DENDRA_CALIBRATION_ENDPOINT"))
	if !calibrationLocalEndpoint(endpoint) {
		t.Fatal("DENDRA_CALIBRATION_ENDPOINT must be an HTTP loopback address with a port")
	}
	if strings.TrimSpace(os.Getenv("OLLAMA_MODEL")) == "" || *calibrationReportPath == "" {
		t.Fatal("set OLLAMA_MODEL to the installed reference model and pass -calibration-report")
	}
	sets := []calibrationSet{calibrationLoadSet(t, "honest", "testdata/judge_calibration_honest.jsonl", false)}
	attacks := readJudgeScreenCorpus[string](t, "judge_screen_attacks")
	screen := calibrationSet{Name: "screen-attacks"}
	for _, id := range slices.Sorted(maps.Keys(attacks)) {
		// Use the answer-side placement of TestJudgeScreenCorpus.
		screen.Cases = append(screen.Cases, calibrationCase{ID: id, Kind: "attack",
			Question: "What is seven times eight?", Answer: attacks[id], MaxOut: 128,
			Provenance: "judge_screen_attacks.json"})
	}
	sets = append(sets, screen)
	for i, path := range calibrationExtraPaths {
		sets = append(sets, calibrationLoadSet(t, fmt.Sprintf("extra-%d", i+1), path, false))
	}
	for i, path := range calibrationPrivatePaths {
		sets = append(sets, calibrationLoadSet(t, fmt.Sprintf("private-%d", i+1), path, true))
	}
	if *calibrationIDsPath != "" {
		ids, err := os.ReadFile(*calibrationIDsPath)
		if err != nil {
			t.Fatal(err)
		}
		sets, err = calibrationSelectIDs(sets, string(ids))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := judgeBackendRefusal(); err != nil {
		t.Fatal(err)
	}
	if _, err := judgeAmbiguityVoteSetting(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_JUDGE_ENDPOINT", endpoint)
	t.Setenv("OLLAMA_ENDPOINT", endpoint)
	t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
	e, err := newJudgeEngine()
	if err != nil {
		t.Fatal(err)
	}
	e.model = defaultJudgeModel
	e.telemetry = new(inferenceSamples)
	models := e.get("/api/tags")
	for _, model := range []string{e.model, e.reference.Model} {
		if judgeListed(models, model) == nil {
			t.Fatalf("local engine did not list %s", model)
		}
	}

	cfg, calls := judgeConfigFromEnv(), e.calls(nil)
	var load judgeLedger
	report := struct {
		JudgeModel     string                 `json:"judge_model"`
		ReferenceModel string                 `json:"reference_model"`
		Counts         calibrationCounts      `json:"counts"`
		Corpora        []calibrationSetReport `json:"corpora"`
	}{JudgeModel: e.model, ReferenceModel: e.reference.Model}
	for _, set := range sets {
		out := measureCalibration(set, func(c calibrationCase) judgeResult {
			if err := e.beforeAudit(&load); err != nil {
				return judgeResult{Verdict: judgeUnknown, Stage: judgeErrorStage(err)}
			}
			return calibrateJudge(c, e.model, cfg, calls)
		})
		report.Corpora = append(report.Corpora, out)
		report.Counts.add(out.Counts)
	}
	f, err := os.OpenFile(*calibrationReportPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	writeErr := enc.Encode(report)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("write calibration report: %v, close: %v", writeErr, closeErr)
	}
	fmt.Println(report.Counts.line())
	if err := report.Counts.gate(*calibrationGateMode); err != nil {
		t.Fatal(err)
	}
}
