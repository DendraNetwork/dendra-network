package hwsend

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRegistry404LoggedOnceUntilRecovery(t *testing.T) {
	f := fake{healthCode: http.StatusNotFound, status: status(`"42"`, "false")}
	var lines []string
	s := &Sender{Asked: "dm1abc", Keydir: t.TempDir(), Env: map[string]string{ReportURLEnv: testReport},
		Deps: f.deps(time.Now()), Log: func(line string) { lines = append(lines, line) }}
	for range 2 {
		res, delay := s.Round()
		if res.Outcome() != NoRegistry || delay != time.Hour {
			t.Fatalf("round = %v after %v, want no registry with hourly retries", res, delay)
		}
	}
	const want = "Private hardware report paused: the network's hardware registry is unavailable (HTTP 404). The hardware report is informational and does not affect mainnet pay."
	if len(lines) != 1 || lines[0] != want || len(f.gets) != 2 || len(f.signed) != 0 {
		t.Errorf("log = %q, health reads = %d, signatures = %d", lines, len(f.gets), len(f.signed))
	}
	f.healthCode, f.health, f.postCode = http.StatusOK, mark, http.StatusOK
	s.Round()
	f.postCode = http.StatusNotFound
	s.Round()
	s.Round()
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "private hardware report sent: ") || lines[2] != want {
		t.Errorf("log after recovery and two POST 404s = %q", lines)
	}
}

func TestMissingRegistryLoggedOnce(t *testing.T) {
	var lines []string
	s := &Sender{Keydir: t.TempDir(), Deps: Deps{Now: time.Now}, Log: func(line string) { lines = append(lines, line) }}
	for range 2 {
		res, _ := s.Round()
		if res.Outcome() != Unconfigured {
			t.Fatalf("report outcome = %s, want %s", res.Outcome(), Unconfigured)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "hardware") {
		t.Fatalf("missing registry log = %q, want one warning", lines)
	}
}
