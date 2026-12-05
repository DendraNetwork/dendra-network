package capacity

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMissingInventoryUsesMainnetInstructions(t *testing.T) {
	dir := t.TempDir()
	s := &Sender{Keydir: dir, Env: map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity"}, Deps: Deps{Now: time.Now}}
	res, delay := s.Round()
	want := "not sent (no-inventory): no hardware inventory at " + filepath.Join(dir, InventoryName) +
		"; re-run bash deploy/mainnet-miner/install.sh --network mainnet with your installation options and --yes to regenerate it. " +
		"The capacity report is informational and does not affect mainnet pay; next round in 5 min"
	if got := LineOf(res, delay); got != want {
		t.Fatalf("capacity log = %q, want %q", got, want)
	}
}

func TestRegistry404LoggedOnceUntilRecovery(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n","gpu_count":1}`)
	posted := 0
	d := deps(t, &posted)
	post := d.Post
	code := http.StatusNotFound
	d.Post = func(url string, body []byte, headers map[string]string) (int, string, string) {
		if code == http.StatusOK {
			return post(url, body, headers)
		}
		posted++
		return code, "", ""
	}
	var lines []string
	s := &Sender{Keydir: dir, Env: map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity"},
		Deps: d, Log: func(line string) { lines = append(lines, line) }}
	for range 2 {
		res, _ := s.Round()
		if res.Outcome() != Refused || res["http_code"] != http.StatusNotFound {
			t.Fatalf("round = %v, want the recorded 404", res)
		}
	}
	const want = "Capacity report paused: the network's capacity registry is unavailable (HTTP 404). The capacity report is informational and does not affect mainnet pay."
	if len(lines) != 1 || lines[0] != want || posted != 2 {
		t.Errorf("log = %q and %d attempts, want one %q and two attempts", lines, posted, want)
	}
	code = http.StatusOK
	s.Round()
	code = http.StatusNotFound
	s.Round()
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "sent: ") || lines[2] != want {
		t.Errorf("log after recovery and a new 404 = %q", lines)
	}
}

func TestMissingRegistryLoggedOnce(t *testing.T) {
	var lines []string
	s := &Sender{Keydir: t.TempDir(), Deps: Deps{Now: time.Now}, Log: func(line string) { lines = append(lines, line) }}
	for range 2 {
		res, _ := s.Round()
		if res.Outcome() != NoURL {
			t.Fatalf("report outcome = %s, want %s", res.Outcome(), NoURL)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "capacity") {
		t.Fatalf("missing registry log = %q, want one warning", lines)
	}
}
