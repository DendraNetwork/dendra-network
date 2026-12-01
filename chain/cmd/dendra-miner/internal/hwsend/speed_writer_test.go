package hwsend

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// G109: the Go miner writes the engine's speed as the Python writer it was ported from writes it, so that its
// hardware report carries words_per_s instead of null. testdata/speed_vectors.json records, case by case, the bytes
// that writer leaves after the same notes from the same starting file; the Go writer is held to them byte for byte.

// speedVector is one recorded case: the speed file before the notes ("" absent), the notes as [model, the engine's
// answer as JSON (its response and eval_duration)], and the bytes the file holds after them ("" absent).
type speedVector struct {
	Name  string      `json:"name"`
	Start string      `json:"start"`
	Notes [][2]string `json:"notes"`
	Want  string      `json:"want"`
}

// speedNow is the second the vectors were recorded at, and speedVectorCount the number of their cases: a file that
// lost a case proves less than it says, so it fails.
const (
	speedNow         = 1_800_000_123
	speedVectorCount = 9
)

// goSpeedFile runs the Go writer and answers the file's bytes ("" when absent).
func goSpeedFile(t *testing.T, start string, notes [][2]string) string {
	t.Helper()
	ResetSpeeds()
	defer ResetSpeeds()
	path := filepath.Join(t.TempDir(), "speed.json")
	if start != "" {
		if err := os.WriteFile(path, []byte(start), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range notes {
		NoteSpeed(path, n[0], []byte(n[1]), time.Unix(speedNow, 400_000_000))
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSpeedWriterVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "speed_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Now   float64       `json:"now"`
		Cases []speedVector `json:"cases"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Now != speedNow+0.4 || len(doc.Cases) != speedVectorCount {
		t.Fatalf("vectors: now %v and %d cases, want %v and %d", doc.Now, len(doc.Cases), speedNow+0.4, speedVectorCount)
	}
	seen := map[string]bool{}
	for _, c := range doc.Cases {
		if c.Name == "" || seen[c.Name] || len(c.Notes) == 0 {
			t.Fatalf("vectors: a case without a name of its own or without a note: %q", c.Name)
		}
		seen[c.Name] = true
		if got := goSpeedFile(t, c.Start, c.Notes); got != c.Want {
			t.Errorf("%s:\n go   %q\n want %q", c.Name, got, c.Want)
		}
	}
}

// What the writer writes, the reader reads back: a speed noted now is sent.
func TestNotedSpeedIsRead(t *testing.T) {
	ResetSpeeds()
	defer ResetSpeeds()
	path := filepath.Join(t.TempDir(), "speed.json")
	now := time.Unix(speedNow, 0)
	NoteSpeed(path, "m1", []byte(`{"response": "one two three four", "eval_duration": 2000000000}`), now)
	got := ReadSpeeds(path, now.Add(time.Minute))
	if got.Why != "" || got.Values["m1"] != 2 {
		t.Fatalf("read back: %+v", got)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("speed file mode: %v %v", st, err)
	}
}
