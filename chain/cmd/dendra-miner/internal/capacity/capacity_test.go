package capacity

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

func TestRegistryURL(t *testing.T) {
	for _, tc := range []struct {
		url, node, want string
	}{
		{"https://capacity.example/capacity", "", "https://capacity.example/capacity"},
		{"", "tcp://rpc.example:26657", "https://rpc.example/capacity"},
		{"", "tcp://127.0.0.1:26657", ""},
		{"", "tcp://localhost:26657", ""},
		{"http://capacity.example/capacity", "", ""},
		{"https://" + testaddr.Host("192.168.1.0/24", 4) + "/capacity", "", ""},
		{"https://" + testaddr.Host("172.20.0.0/24", 2) + "/capacity", "", ""},
		{` "https://capacity.example/capacity" `, "", "https://capacity.example/capacity"},
		{"", "", ""},
	} {
		got, why := RegistryURL(map[string]string{"DENDRA_CAPACITY_URL": tc.url, "DENDRA_NODE": tc.node})
		if got != tc.want || (got == "") == (why == "") {
			t.Fatalf("%+v: %q %q", tc, got, why)
		}
	}
}

func writeInventory(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, InventoryName), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadInventoryRefusesAnUnreadableCount(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"node_id":"n","gpu_count":2}`:               true,
		`{"node_id":"n","gpu_count":-0}`:              true,
		`{"node_id":"n","gpu_count":2.0}`:             false,
		`{"node_id":"n","gpu_count":true}`:            false,
		`{"node_id":"n","gpu_count":-1}`:              false,
		`{"node_id":"n","gpu_count":"2"}`:             false,
		`{"node_id":"  ","gpu_count":1}`:              false,
		`{"gpu_count":1}`:                             false,
		`[1]`:                                         false,
		`{broken`:                                     false,
		`{"node_id":"a","gpu_count":1,"node_id":" "}`: false,
	} {
		inv, why := ReadInventory(filepath.Join(writeInventory(t, body), InventoryName))
		if (inv != nil) != ok || (inv == nil) == (why == "") {
			t.Fatalf("%s: %v %q", body, inv, why)
		}
	}
}

func TestBuildBodyRewritesAddedFieldsInOrder(t *testing.T) {
	dir := writeInventory(t, `{"node_id": "n", "kit_version": 1, "gpu_count": 1, "miner_ids": ["x"], "cpu": "Xeon `+"Ω"+`", "gpus": [ {"a": 1} ]}`)
	inv, _ := ReadInventory(filepath.Join(dir, InventoryName))
	ab := json.Number("4")
	kit := uint64(17)
	got := string(BuildBody(inv, "dm1x", "1", "active", "resident", &ab, &kit))
	want := `{"node_id":"n","gpu_count":1,"cpu":"Xeon ` + string(rune(92)) + `u03a9","gpus":[{"a":1}],"miner_ids":["dm1x"],"host_share":"secondary","judge_role":"active","judge_mode":"resident","judge_memory_abstentions":4,"kit_version":17}`
	if got != want {
		t.Fatalf("\n%s\n%s", got, want)
	}
	if got := string(BuildBody(inv, "dm1x", "0", "unknown", "unknown", nil, nil)); strings.Contains(got, "host_share") ||
		strings.Contains(got, "kit_version") || strings.Contains(got, "abstentions") {
		t.Fatal(got)
	}
}

func deps(t *testing.T, posted *int) Deps {
	return Deps{
		Registry: func(id, node string) Answer {
			return Answer{Out: `{"miner":{"miner_id":"` + id + `","operator":"dendra1me"}}`, Ran: true}
		},
		Selftest: func(flag string) Answer {
			return Answer{Out: "DENDRA_JUDGE_ROLE off\nDENDRA_JUDGE_MODE none\n", Ran: true}
		},
		Address: func(string) (string, error) { return "dendra1me", nil },
		Sign: func([]byte, string, string, string) (map[string]string, error) {
			return map[string]string{"X-Dendra-Sig": "s"}, nil
		},
		Post: func(string, []byte, map[string]string) (int, string, string) {
			*posted++
			return 200, "", `{"proven":true}`
		},
		Kit: func() *uint64 { return nil },
		Now: func() time.Time { return time.Unix(1000, 0) },
	}
}

func TestOneRoundNeverPostsUnsigned(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n","gpu_count":1}`)
	env := map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity"}
	posted := 0
	d := deps(t, &posted)
	if r := OneRound("dm1x", dir, env, d); r.Outcome() != Sent || posted != 1 || r["proven"] != true || r["judge_role"] != "off" {
		t.Fatal(r)
	}
	d.Sign = func([]byte, string, string, string) (map[string]string, error) { return nil, errors.New("no key") }
	if r := OneRound("dm1x", dir, env, d); r.Outcome() != Unsigned || posted != 1 {
		t.Fatal("an unsigned report was posted", r)
	}
	d.Sign = func([]byte, string, string, string) (map[string]string, error) { return map[string]string{}, nil }
	if r := OneRound("dm1x", dir, env, d); r.Outcome() != Unsigned || posted != 1 {
		t.Fatal("an empty signature was posted", r)
	}
}

func TestOneRoundPostsOnlyForItsOwnOperator(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n","gpu_count":1}`)
	env := map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity"}
	posted := 0
	d := deps(t, &posted)
	for _, tc := range []struct {
		a       Answer
		outcome string
	}{
		{Answer{Out: `{"miner":{"miner_id":"dm1x","operator":"dendra1other"}}`, Ran: true}, Other},
		{Answer{Out: `{"miner":{}}`, Ran: true}, Unread},
		{Answer{Err: "Error: rpc error: code = NotFound desc = x", Code: 1, Ran: true}, Absent},
		{Answer{Err: "Error: rpc error: code = NotFound desc = x", Code: 2, Ran: true}, Unread},
		{Answer{Out: "not JSON", Ran: true}, Unread},
		{Answer{Out: `{"miner":"x"}`, Ran: true}, Unread},
		{Answer{Ran: false, Failure: "timeout"}, Unread},
	} {
		d.Registry = func(string, string) Answer { return tc.a }
		if r := OneRound("dm1x", dir, env, d); r.Outcome() != tc.outcome || posted != 0 {
			t.Fatal(tc, r)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 300 * time.Second, 1: 300 * time.Second, 2: 600 * time.Second, 3: 1200 * time.Second, 4: 2400 * time.Second, 5: 3600 * time.Second, 40: 3600 * time.Second} {
		if got := RetryDelay(n); got != want {
			t.Fatal(n, got)
		}
	}
}

func TestJudgeReadings(t *testing.T) {
	if r, why := JudgeRole(Answer{Out: "DENDRA_JUDGE_ROLE mute\r\nDENDRA_JUDGE_ROLE_WHY a\x07b\n", Ran: true}); r != "mute" || why != "ab\r" && why != "ab" {
		t.Fatal(r, why)
	}
	if r, _ := JudgeRole(Answer{Out: "DENDRA_JUDGE_ROLE active\nDENDRA_JUDGE_ROLE off\n", Ran: true}); r != "unknown" {
		t.Fatal("two answers read as one", r)
	}
	if r, why := JudgeRole(Answer{Code: 1, Ran: true}); r != "unknown" || why != "the self-test failed" {
		t.Fatal(r, why)
	}
	if m, ab := JudgeMemory(Answer{Out: "DENDRA_JUDGE_MODE on-demand\nDENDRA_JUDGE_MEMORY_ABSTENTIONS 007\n", Ran: true}); m != "on-demand" || ab == nil || *ab != "7" {
		t.Fatal(m, ab)
	}
	if _, ab := JudgeMemory(Answer{Out: "DENDRA_JUDGE_MEMORY_ABSTENTIONS -1\n", Ran: true}); ab != nil {
		t.Fatal("a count that is not a whole number was kept")
	}
}

func TestPostNeverFollowsARedirect(t *testing.T) {
	hit := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			hit = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	post := Post(server.Client().Transport.(*http.Transport).TLSClientConfig)
	if code, _, _ := post(server.URL+"/capacity", []byte("{}"), nil); code != 302 || hit {
		t.Fatal("redirect followed", code, hit)
	}
}

// TestSenderCadence uses a simulated clock. The retry pause doubles up to an
// hour, a sent report resets it to the hour, and the status keeps the last sent report and its proof.
func TestSenderCadence(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n","gpu_count":1}`)
	posted := 0
	d := deps(t, &posted)
	now := time.Unix(10000, 0)
	d.Now = func() time.Time { return now }
	answers := []int{503, 503, 0, 200, 503}
	d.Post = func(string, []byte, map[string]string) (int, string, string) {
		code := answers[posted]
		posted++
		if code == 200 {
			return 200, "", `{"proven":true}`
		}
		return code, "down", ""
	}
	status := filepath.Join(t.TempDir(), "status.json")
	s := &Sender{Asked: "dm1x", Keydir: dir, Status: status, Env: map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity"}, Deps: d}
	if s.First() != 60*time.Second {
		t.Fatal(s.First())
	}
	want := []struct {
		outcome string
		delay   time.Duration
	}{{Refused, 300 * time.Second}, {Refused, 600 * time.Second}, {Unreachable, 1200 * time.Second}, {Sent, time.Hour}, {Refused, 300 * time.Second}}
	for i, w := range want {
		r, delay := s.Round()
		if r.Outcome() != w.outcome || delay != w.delay {
			t.Fatal(i, r, delay)
		}
		b, err := os.ReadFile(status)
		var doc map[string]any
		if err != nil || json.Unmarshal(b, &doc) != nil {
			t.Fatal(err)
		}
		if i >= 3 && (doc["proven"] != true || doc["sent_at"] != float64(12100)) {
			t.Fatal("the last sent report was not kept", doc)
		}
		if doc["next_at"] != float64(now.Unix())+delay.Seconds() {
			t.Fatal("next_at", doc)
		}
		now = now.Add(delay)
	}
}
