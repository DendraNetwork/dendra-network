package status

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

func TestRelayPollWarnsOnlyAfterAnOutageWithProvenPresence(t *testing.T) {
	b := NewBoard()
	path := filepath.Join(t.TempDir(), "status.json")
	start := time.Unix(10000, 0)
	errRelay := errors.New("relay returned HTTP 503")
	poll := func(after time.Duration, err error, wantWarning bool) {
		t.Helper()
		now := start.Add(after)
		b.NoteRelayPoll(0, err, now)
		d, err := b.Document(nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if err = Write(path, d); err != nil {
			t.Fatal(err)
		}
		d, err = Read(path)
		if err != nil {
			t.Fatal(err)
		}
		var jobs struct {
			RelayPoll struct {
				Error, Warning string
				Requests       *int
			} `json:"relay_poll"`
		}
		if err := json.Unmarshal(d.Blocks["jobs"], &jobs); err != nil {
			t.Fatal(err)
		}
		r := jobs.RelayPoll
		if (r.Warning != "") != wantWarning || wantWarning && (!bytes.Contains([]byte(r.Warning), []byte("HTTP 503")) ||
			!bytes.Contains([]byte(r.Warning), []byte("assigned jobs")) || !bytes.Contains([]byte(r.Warning), []byte("try again"))) {
			t.Fatalf("relay status at %s: %+v", after, r)
		}
		if r.Error == "" && (r.Requests == nil || *r.Requests != 0) {
			t.Fatalf("a successful empty queue needs a request count: %+v", r)
		}
	}
	for _, seconds := range []int{0, 60, 120} {
		poll(time.Duration(seconds)*time.Second, errRelay, false)
	}
	// A broadcast without recorded inclusion is insufficient evidence.
	_ = b.Set("presence", map[string]any{"result": "inclusion unverified", "at": start.Add(120 * time.Second).Unix()})
	poll(121*time.Second, errRelay, false)
	_ = b.Set("presence", map[string]any{"result": "proven", "at": start.Add(122 * time.Second).Unix(), "height": uint64(42)})
	b.NotePresenceWindow(42, 100)
	b.NotePresenceProof(0, 42)
	poll(122*time.Second, errRelay, true)
	_ = b.Set("presence", map[string]any{"result": "skipped", "at": start.Add(123 * time.Second).Unix()})
	poll(123*time.Second, errRelay, true)
	poll(124*time.Second, nil, false)
	poll(125*time.Second, errRelay, false)
	poll(244*time.Second, errRelay, false) // no intervening reading
}

func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestSetFieldKeepsTheBlock(t *testing.T) {
	b := NewBoard()
	if err := b.Set("judge", map[string]any{"setting": "on"}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetField("judge", "judge_memory", map[string]any{"at": 5}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetField("jobs", "commits_anchored", 3); err != nil {
		t.Fatal(err)
	}
	if b.SetField("faucet", "x", 1) == nil {
		t.Fatal("unknown block accepted")
	}
	if b.SetField("jobs", UnreadKey, "x") == nil {
		t.Fatal("the mark of a block not read accepted as a field")
	}
	d, _ := b.Document(nil, time.Now())
	if got := compact(t, d.Blocks["judge"]); got != `{"judge_memory":{"at":5},"setting":"on"}` {
		t.Fatal(got)
	}
	if got := compact(t, d.Blocks["jobs"]); got != `{"commits_anchored":3,"unread":"not published yet"}` {
		t.Fatal("a field set into an unread block erased its reason:", got)
	}
}

// Two writers on one block: the owner's Set keeps the daemon's fields, and a value that is not an object
// leaves the block unread with its reason, the fields beside it.
func TestSetKeepsTheFields(t *testing.T) {
	b := NewBoard()
	if err := b.SetField("jobs", "journal_error", map[string]any{"path": "/data/keys/j.json"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Set("jobs", map[string]any{"served": 2}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetField("judge", "judge_memory", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.Set("judge", []int{1}); err != nil {
		t.Fatal(err)
	}
	d, _ := b.Document(nil, time.Now())
	if got := compact(t, d.Blocks["jobs"]); got != `{"journal_error":{"path":"/data/keys/j.json"},"served":2}` {
		t.Fatal("the owner's Set erased the daemon's field:", got)
	}
	var judge map[string]any
	if json.Unmarshal(d.Blocks["judge"], &judge) != nil || judge[UnreadKey] == nil || judge["judge_memory"] == nil {
		t.Fatal("a block that is not an object read as one:", string(d.Blocks["judge"]))
	}
}

func TestEveryBlockStartsUnreadWithItsReason(t *testing.T) {
	d, _ := NewBoard().Document(nil, time.Now())
	if d.Schema != 1 || len(d.Blocks) != len(Blocks) {
		t.Fatal(d.Schema, len(d.Blocks))
	}
	for _, name := range []string{"capacity", "confinement", "hardware", "reveal"} {
		var u Unread
		if json.Unmarshal(d.Blocks[name], &u) != nil || u.Unread == "" || u.Unread == "not published yet" {
			t.Fatalf("block %s: %s", name, d.Blocks[name])
		}
	}
	for name, raw := range d.Blocks {
		var u map[string]any
		err := json.Unmarshal(raw, &u)
		if why, _ := u[UnreadKey].(string); err != nil || len(u) != 1 || why == "" {
			t.Fatalf("block %s carries a value before its owner writes it: %s", name, raw)
		}
	}
}

func TestDocumentRoundTripAndHealth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	b := NewBoard()
	if err := b.Set("kit", map[string]any{"version": 17}); err != nil {
		t.Fatal(err)
	}
	if b.Set("faucet", 1) == nil {
		t.Fatal("unknown block accepted")
	}
	now := time.Now()
	d, _ := b.Document([]supervise.State{{Name: "daemon", Core: true, Running: true}, {Name: "health"}}, now)
	if err := Write(path, d); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	var kit bytes.Buffer
	if len(got.Blocks) != len(Blocks) || json.Compact(&kit, got.Blocks["kit"]) != nil || kit.String() != `{"version":17}` {
		t.Fatal(kit.String())
	}
	var unread Unread
	if json.Unmarshal(got.Blocks["presence"], &unread) != nil || unread.Unread == "" {
		t.Fatal("an unpublished block carries a value:", string(got.Blocks["presence"]))
	}
	if err := Healthy(got, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if Healthy(got, now.Add(MaxAge+time.Second)) == nil {
		t.Fatal("stale document read as healthy")
	}
	got.Tasks[0].Running = false
	if Healthy(got, now) == nil {
		t.Fatal("stopped core read as healthy")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if err := os.WriteFile(path, []byte(`{"schema":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path); err == nil {
		t.Fatal("unknown schema read")
	}
}
