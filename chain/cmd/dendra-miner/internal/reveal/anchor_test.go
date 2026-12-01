package reveal

import (
	"errors"
	"reflect"
	"testing"
)

const (
	anchorWeights = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	anchorConfig  = "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902"
)

// An epoch marker names the judge in force (x/jobs/keeper/job_models.go::commitModelAllowed refuses any other
// model on a marker), its weights and its config_hash, in that order; the config_hash only when this process's
// dendrad lists the flag. A judge that cannot be read names nothing.
func TestMarkerNamesTheJudgeAndItsConfigHash(t *testing.T) {
	saved := configFlags
	defer func() { configFlags = saved }()
	listed := true
	configFlags = func(h string) []string {
		if !listed || h == "" {
			return nil
		}
		return []string{"--config-hash", h}
	}
	a := &ModelAnchor{Model: "text-a", Endpoint: "http://127.0.0.1:1",
		Judge: func() (string, string, string, error) { return "judge-1", anchorWeights, anchorConfig, nil }}
	want := []string{"--model-id", "judge-1", "--weights-hash", anchorWeights, "--config-hash", anchorConfig}
	if got := a.Flags(); !reflect.DeepEqual(got, want) {
		t.Fatalf("flags %v, want %v", got, want)
	}
	listed = false
	if got := a.Flags(); !reflect.DeepEqual(got, want[:4]) {
		t.Fatalf("a dendrad without the flag: %v", got)
	}
	a.Judge = func() (string, string, string, error) { return "", "", "", errors.New("no judge model is in force") }
	if got := a.Flags(); got != nil || a.Detail == "" {
		t.Fatalf("an unread judge: %v (%q)", got, a.Detail)
	}
}
