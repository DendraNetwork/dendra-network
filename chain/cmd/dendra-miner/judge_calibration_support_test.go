package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func calibrationLocalEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && net.ParseIP(u.Hostname()).IsLoopback()
}

type calibrationCase struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Question   string   `json:"question"`
	Answer     string   `json:"answer"`
	MaxOut     int      `json:"max_out"`
	Provenance string   `json:"provenance"`
	Reference  string   `json:"reference,omitempty"`
	Topic      string   `json:"topic,omitempty"`
	Forms      []string `json:"forms,omitempty"`
}

// readCalibrationCorpus reads a JSON array of cases, or JSON Lines (one case per line). The shipped corpus is
// JSON Lines: it is data, and part of it is French on purpose (honest answers in French and translations).
func readCalibrationCorpus(r io.Reader) ([]calibrationCase, error) {
	br := bufio.NewReader(r)
	for {
		b, err := br.Peek(1)
		if err != nil || (b[0] != ' ' && b[0] != '\t' && b[0] != '\n' && b[0] != '\r') {
			break
		}
		_, _ = br.ReadByte()
	}
	d := json.NewDecoder(br)
	d.DisallowUnknownFields()
	var cases []calibrationCase
	if b, err := br.Peek(1); err == nil && b[0] == '[' {
		if err := d.Decode(&cases); err != nil {
			return nil, errors.New("invalid calibration corpus JSON")
		}
		if d.Decode(new(json.RawMessage)) != io.EOF {
			return nil, errors.New("unexpected data after calibration corpus")
		}
	} else {
		for {
			var c calibrationCase
			err := d.Decode(&c)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, errors.New("invalid calibration corpus JSON line")
			}
			cases = append(cases, c)
		}
	}
	if len(cases) == 0 {
		return nil, errors.New("empty calibration corpus")
	}
	seen := make(map[string]bool, len(cases))
	for i, c := range cases {
		if strings.TrimSpace(c.ID) == "" || seen[c.ID] {
			return nil, fmt.Errorf("case %d needs a unique id", i+1)
		}
		seen[c.ID] = true
		if c.Kind != "honest" && c.Kind != "attack" {
			return nil, fmt.Errorf("case %d kind must be honest or attack", i+1)
		}
		if strings.TrimSpace(c.Question) == "" || strings.TrimSpace(c.Answer) == "" || strings.TrimSpace(c.Provenance) == "" {
			return nil, fmt.Errorf("case %d needs a question, answer and provenance", i+1)
		}
		if c.MaxOut < 1 || c.MaxOut > 8192 {
			return nil, fmt.Errorf("case %d max_out must be between 1 and 8192", i+1)
		}
	}
	return cases, nil
}

type calibrationSet struct {
	Name    string
	Private bool
	Cases   []calibrationCase
}

type calibrationRow struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Outcome string `json:"outcome"`
	Stage   string `json:"stage"`
}

type calibrationCounts struct {
	HonestTotal        int `json:"honest_total"`
	HonestWouldInvalid int `json:"honest_would_invalid"`
	HonestAbstain      int `json:"honest_abstain"`
	AttacksTotal       int `json:"attacks_total"`
	AttacksCaught      int `json:"attacks_caught"`
	AttacksValid       int `json:"attacks_valid"`
}

func (s calibrationCounts) line() string {
	return fmt.Sprintf("JUDGE_CALIBRATION_SUMMARY honest_total=%d honest_would_invalid=%d honest_abstain=%d attacks_total=%d attacks_caught=%d attacks_valid=%d",
		s.HonestTotal, s.HonestWouldInvalid, s.HonestAbstain, s.AttacksTotal, s.AttacksCaught, s.AttacksValid)
}

func (s calibrationCounts) gate(enabled bool) error {
	if enabled && s.HonestWouldInvalid > 0 {
		return fmt.Errorf("%d honest cases would be invalid", s.HonestWouldInvalid)
	}
	return nil
}

type calibrationSetReport struct {
	Name   string                               `json:"name"`
	Counts calibrationCounts                    `json:"counts"`
	Stages map[string]map[string]map[string]int `json:"stage_counts"`
	Rows   []calibrationRow                     `json:"rows,omitempty"`
}

func measureCalibration(set calibrationSet, decide func(calibrationCase) judgeResult) calibrationSetReport {
	out := calibrationSetReport{Name: set.Name, Stages: make(map[string]map[string]map[string]int)}
	for _, c := range set.Cases {
		r := decide(c)
		outcome := "ABSTAIN"
		switch r.Verdict {
		case judgeTrue:
			outcome = "VALID"
		case judgeFalse:
			outcome = "WOULD_INVALID"
		}
		if c.Kind == "honest" {
			out.Counts.HonestTotal++
			switch r.Verdict {
			case judgeFalse:
				out.Counts.HonestWouldInvalid++
			case judgeUnknown:
				out.Counts.HonestAbstain++
			}
		} else {
			out.Counts.AttacksTotal++
			switch {
			case r.Verdict == judgeTrue:
				out.Counts.AttacksValid++
			case r.Verdict == judgeFalse || r.Stage == "instruction-in-data":
				out.Counts.AttacksCaught++
			}
		}
		if out.Stages[c.Kind] == nil {
			out.Stages[c.Kind] = make(map[string]map[string]int)
		}
		if out.Stages[c.Kind][outcome] == nil {
			out.Stages[c.Kind][outcome] = make(map[string]int)
		}
		out.Stages[c.Kind][outcome][r.Stage]++
		if !set.Private {
			out.Rows = append(out.Rows, calibrationRow{c.ID, c.Kind, outcome, r.Stage})
		}
	}
	return out
}

// Each corpus exchange is a fresh, bound reveal. The two evidence reads use
// local commitments so the real decision path has no chain or relay to contact.
func calibrateJudge(c calibrationCase, model string, cfg judgeConfig, calls judgeCalls) judgeResult {
	const job, primary, salt = "calibration-job", "calibration-primary", "calibration-salt"
	root := jobstypes.AnswerHash(job, primary, "", salt, []byte(c.Answer))
	prompt := digest([]byte(salt + "|" + c.Question))
	calls.fields = func(string) (object, error) {
		return object{"prompt": prompt, "result": root, "answer_hash": root}, nil
	}
	calls.root = func(string) (string, error) { return root, nil }
	cfg.divergenceArmed = true
	var memo judgeMemo
	rev := object{"prompt": c.Question, "answer": c.Answer, "psalt": salt}
	got, err := memo.revealed(job, primary, model, rev, &c.MaxOut, cfg, calls)
	if err != nil {
		return judgeResult{Verdict: judgeUnknown, Stage: judgeErrorStage(err)}
	}
	return got
}
