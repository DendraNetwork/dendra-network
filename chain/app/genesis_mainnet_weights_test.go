package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The measure of step 4 (G7) on fabricated files: the pins are the test's own, so every case runs on a few MiB
// instead of the tens of GB of the decided files. MeasureMainnetWeights is measureWeights over decidedModelWeights.

// weightsFixture is n bytes that differ from chunk to chunk, and its pin.
func weightsFixture(t *testing.T, n int) ([]byte, map[string]decidedWeights) {
	t.Helper()
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i*7 + i/1000003)
	}
	sum := sha256.Sum256(data)
	return data, map[string]decidedWeights{"test-model": {HfRepo: "org/name", HfRevision: strings.Repeat("a", 40),
		Path: "w.gguf", Sha256: hex.EncodeToString(sum[:]), EngineTag: "t"}}
}

func weightsHash(prefix byte, parts ...[]byte) []byte {
	h := sha256.New()
	h.Write([]byte{prefix})
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// TestMeasureWeightsGivesTheTreeOfTheFile: two and a half MiB give three leaves; the root is computed here by hand
// from the construction of merkle.go (leaf 0x00 || chunk, node 0x01 || left || right, the odd last node promoted),
// a second answer next to WeightsMerkleRoot's inside the measure.
func TestMeasureWeightsGivesTheTreeOfTheFile(t *testing.T) {
	const mib = 1 << 20
	data, pins := weightsFixture(t, 2*mib+mib/2)
	m, err := measureWeights(pins, "test-model", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	l0 := weightsHash(0x00, data[:mib])
	l1 := weightsHash(0x00, data[mib:2*mib])
	l2 := weightsHash(0x00, data[2*mib:])
	root := hex.EncodeToString(weightsHash(0x01, weightsHash(0x01, l0, l1), l2))
	if m.MerkleRoot != root {
		t.Fatalf("merkle_root %s, the tree by hand gives %s", m.MerkleRoot, root)
	}
	if m.SizeBytes != "2621440" || m.Sha256 != pins["test-model"].Sha256 || m.ID != "test-model" {
		t.Fatalf("measure %+v", m)
	}
}

// oneByteReader hands the stream over one byte at a time, as a slow pipe may.
type oneByteReader struct{ r io.Reader }

func (o oneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

func TestMeasureWeightsIsTheSameOverAPipeOfSmallReads(t *testing.T) {
	data, pins := weightsFixture(t, (1<<20)+5)
	a, err := measureWeights(pins, "test-model", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	b, err := measureWeights(pins, "test-model", oneByteReader{bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("whole reads %+v, one-byte reads %+v", a, b)
	}
}

func TestMeasureWeightsRefusesAnotherFile(t *testing.T) {
	data, pins := weightsFixture(t, 3<<20)
	for name, other := range map[string][]byte{
		"one byte changed":         append(append([]byte{}, data[:1000]...), append([]byte{data[1000] ^ 1}, data[1001:]...)...),
		"cut short, a broken pipe": data[:len(data)-1],
		"cut at a chunk":           data[:2<<20],
		"one byte more":            append(append([]byte{}, data...), 0),
	} {
		_, err := measureWeights(pins, "test-model", bytes.NewReader(other))
		if err == nil || !strings.Contains(err.Error(), "not the pinned "+pins["test-model"].Sha256) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMeasureWeightsRefusesAnIdNotDecided(t *testing.T) {
	data, pins := weightsFixture(t, 10)
	read := 0
	_, err := measureWeights(pins, "text-8gb", readCounter{bytes.NewReader(data), &read})
	if err == nil || !strings.Contains(err.Error(), `"text-8gb" is not a decided model id`) {
		t.Fatalf("got %v", err)
	}
	if read != 0 {
		t.Fatalf("%d bytes read before the id was refused", read)
	}
}

type readCounter struct {
	r io.Reader
	n *int
}

func (c readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	return n, err
}

func TestMeasureWeightsRefusesAnEmptyStream(t *testing.T) {
	_, pins := weightsFixture(t, 10)
	_, err := measureWeights(pins, "test-model", bytes.NewReader(nil))
	if err == nil || !strings.Contains(err.Error(), "the file is empty") {
		t.Fatalf("got %v", err)
	}
}

type failingReader struct{ after int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, errors.New("connection reset")
	}
	n := len(p)
	if n > f.after {
		n = f.after
	}
	f.after -= n
	return n, nil
}

func TestMeasureWeightsRefusesAReadError(t *testing.T) {
	_, pins := weightsFixture(t, 10)
	_, err := measureWeights(pins, "test-model", &failingReader{after: 3 << 20})
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("got %v", err)
	}
}

// The decided pins themselves: each id of decidedModelWeights has the SHA-256 form the measure compares to.
func TestDecidedWeightsPinsHaveTheirForm(t *testing.T) {
	if len(decidedModelWeights) == 0 {
		t.Fatal("no decided weights")
	}
	for id, w := range decidedModelWeights {
		if !weightsHex64.MatchString(w.Sha256) || w.HfRepo == "" || w.Path == "" || len(w.HfRevision) != 40 {
			t.Errorf("%s: pin %+v", id, w)
		}
	}
}

func weightsPair(t *testing.T) (map[string]decidedWeights, WeightsMeasure, WeightsMeasure) {
	t.Helper()
	a, pins := weightsFixture(t, 3000)
	b := append([]byte("other "), a...)
	sb := sha256.Sum256(b)
	pins["test-other"] = decidedWeights{HfRepo: "org/other", HfRevision: strings.Repeat("b", 40), Path: "o.gguf", Sha256: hex.EncodeToString(sb[:])}
	ma, err := measureWeights(pins, "test-model", bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	mb, err := measureWeights(pins, "test-other", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return pins, ma, mb
}

func TestAppendWeightsMeasureWritesOneLinePerIdInOrder(t *testing.T) {
	pins, ma, mb := weightsPair(t)
	path := filepath.Join(t.TempDir(), "measures.jsonl")
	for _, m := range []WeightsMeasure{ma, mb} {
		if err := appendWeightsMeasure(pins, path, m); err != nil {
			t.Fatal(err)
		}
	}
	bz, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"test-model","sha256":"` + ma.Sha256 + `","size_bytes":"3000","merkle_root":"` + ma.MerkleRoot + "\"}\n" +
		`{"id":"test-other","sha256":"` + mb.Sha256 + `","size_bytes":"3006","merkle_root":"` + mb.MerkleRoot + "\"}\n"
	if string(bz) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", bz, want)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v, not 0644", st.Mode())
	}
	got, err := readWeightsMeasures(pins, path, true)
	if err != nil || len(got) != 2 || got[0] != ma || got[1] != mb {
		t.Fatalf("read back %+v, %v", got, err)
	}
}

// The mode is set on the file, not left to the umask or to the mode a file made before had: an empty file of mode
// 0600 (it holds no measure yet) is 0644 after the first line.
func TestAppendWeightsMeasureSetsTheModeOfAFileMadeBefore(t *testing.T) {
	pins, ma, _ := weightsPair(t)
	path := filepath.Join(t.TempDir(), "measures.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendWeightsMeasure(pins, path, ma); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v, not 0644", st.Mode())
	}
}

func TestAppendWeightsMeasureRefusesAnIdMeasuredTwice(t *testing.T) {
	pins, ma, _ := weightsPair(t)
	path := filepath.Join(t.TempDir(), "measures.jsonl")
	if err := appendWeightsMeasure(pins, path, ma); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := checkWeightsAppendable(pins, path, "test-model"); err == nil || !strings.Contains(err.Error(), "already measures test-model") {
		t.Fatalf("check: %v", err)
	}
	if err := appendWeightsMeasure(pins, path, ma); err == nil || !strings.Contains(err.Error(), "already measures test-model") {
		t.Fatalf("append: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("the refused append changed the file")
	}
}

func TestAppendWeightsMeasureRefusesAMeasureThatIsNotThePin(t *testing.T) {
	pins, ma, _ := weightsPair(t)
	path := filepath.Join(t.TempDir(), "measures.jsonl")
	bad := ma
	bad.Sha256 = strings.Repeat("0", 64)
	if err := appendWeightsMeasure(pins, path, bad); err == nil || !strings.Contains(err.Error(), "is not the pinned") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused measure wrote the file: %v", err)
	}
}

func TestReadWeightsMeasuresRefusals(t *testing.T) {
	pins, ma, mb := weightsPair(t)
	line := func(m WeightsMeasure) string {
		return `{"id":"` + m.ID + `","sha256":"` + m.Sha256 + `","size_bytes":"` + m.SizeBytes + `","merkle_root":"` + m.MerkleRoot + `"}`
	}
	good := line(ma) + "\n"
	cases := map[string]struct{ body, reason string }{
		"no final newline":    {line(ma), "does not end with a newline"},
		"not json":            {"{\n", "line 1"},
		"unknown field":       {`{"id":"test-model","sha256":"` + ma.Sha256 + `","size_bytes":"3000","merkle_root":"` + ma.MerkleRoot + `","x":1}` + "\n", "unknown field"},
		"two objects":         {line(ma) + line(mb) + "\n", "more than one object"},
		"id twice":            {good + good, "measured twice"},
		"id not decided":      {strings.Replace(good, "test-model", "text-8gb", 1), "is not a decided model id"},
		"sha256 not the pin":  {strings.Replace(good, ma.Sha256, mb.Sha256, 1), "is not the pinned"},
		"size zero":           {strings.Replace(good, `"3000"`, `"0"`, 1), "not a positive decimal"},
		"size with a sign":    {strings.Replace(good, `"3000"`, `"+3000"`, 1), "not a positive decimal"},
		"size over uint64":    {strings.Replace(good, `"3000"`, `"99999999999999999999"`, 1), "not a uint64"},
		"size as a number":    {strings.Replace(good, `"3000"`, `3000`, 1), "line 1"},
		"root in upper case":  {strings.Replace(good, ma.MerkleRoot, strings.ToUpper(ma.MerkleRoot), 1), "not 64 lowercase hex"},
		"root too short":      {strings.Replace(good, ma.MerkleRoot, ma.MerkleRoot[:63], 1), "not 64 lowercase hex"},
		"an empty line":       {good + "\n", "line 2"},
		"a line after a good": {good + `{"id":"test-other"}` + "\n", "line 2"},
	}
	for name, c := range cases {
		path := filepath.Join(t.TempDir(), "m.jsonl")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readWeightsMeasures(pins, path, true); err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: want %q, got %v", name, c.reason, err)
		}
		if err := appendWeightsMeasure(pins, path, mb); err == nil {
			t.Errorf("%s: appended to a file that does not read", name)
		}
		if bz, _ := os.ReadFile(path); string(bz) != c.body {
			t.Errorf("%s: the refused append changed the file", name)
		}
	}
	missing := filepath.Join(t.TempDir(), "none.jsonl")
	if _, err := readWeightsMeasures(pins, missing, true); err == nil {
		t.Error("a missing file read as a measures file")
	}
	if got, err := readWeightsMeasures(pins, missing, false); err != nil || got != nil {
		t.Errorf("a file not written yet: %v, %v", got, err)
	}
	empty := filepath.Join(t.TempDir(), "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readWeightsMeasures(pins, empty, true); err != nil || len(got) != 0 {
		t.Errorf("an empty file: %v, %v", got, err)
	}
}
