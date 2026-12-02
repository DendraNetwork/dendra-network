package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// WeightsMeasure is what step 4 measures of one decided weights file of the mainnet genesis (mainnetWeightsPins),
// read once as a stream: its SHA-256, held to the pinned one, its exact size and its merkle root
// (x/modelregistry/types/merkle.go::WeightsMerkleRoot, chunks of 1 MiB). These are the three values of a registry
// record's weights artifact (Artifact.sha256, size_bytes, merkle_root) that only the file itself can give; the
// source, repository, revision and path, are the pin's own. The size is a decimal string, as the JSON of
// the chain writes a uint64.
type WeightsMeasure struct {
	ID         string `json:"id"`
	Sha256     string `json:"sha256"`
	SizeBytes  string `json:"size_bytes"`
	MerkleRoot string `json:"merkle_root"`
}

var (
	weightsHex64 = regexp.MustCompile(`\A[0-9a-f]{64}\z`)
	weightsSize  = regexp.MustCompile(`\A[1-9][0-9]{0,19}\z`)
)

// MeasureMainnetWeights reads the weights file of the decided model id from r, to its end, in one pass that keeps
// nothing but the hashes: the SHA-256 and the size of every byte read, and the merkle root of the same bytes. It
// refuses an id mainnetWeightsPins does not pin before reading anything, an empty or unreadable stream, and a
// stream whose SHA-256 is not the pinned one (another file, or one cut short: a download that stops ends the stream
// early and changes the digest).
func MeasureMainnetWeights(id string, r io.Reader) (WeightsMeasure, error) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		return WeightsMeasure{}, err
	}
	return measureWeights(pins, id, r)
}

type weightsCounter struct{ n uint64 }

func (c *weightsCounter) Write(p []byte) (int, error) {
	c.n += uint64(len(p))
	return len(p), nil
}

func measureWeights(pins map[string]decidedWeights, id string, r io.Reader) (WeightsMeasure, error) {
	pin, ok := pins[id]
	if !ok {
		return WeightsMeasure{}, fmt.Errorf("%q is not a decided model id of the mainnet genesis (pinned: %s)", id, strings.Join(weightsPinIDs(pins), ", "))
	}
	h := sha256.New()
	var size weightsCounter
	root, err := modelregistrytypes.WeightsMerkleRoot(io.TeeReader(r, io.MultiWriter(h, &size)))
	if err != nil {
		return WeightsMeasure{}, fmt.Errorf("%s: %w", id, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != pin.Sha256 {
		return WeightsMeasure{}, fmt.Errorf("%s: the stream's sha256 is %s over %d bytes, not the pinned %s of %s: it is not the decided file",
			id, sum, size.n, pin.Sha256, pin.source())
	}
	return WeightsMeasure{ID: id, Sha256: sum, SizeBytes: strconv.FormatUint(size.n, 10), MerkleRoot: root}, nil
}

func weightsPinIDs(pins map[string]decidedWeights) []string {
	ids := make([]string, 0, len(pins))
	for id := range pins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ReadMainnetWeightsMeasures reads a measures file, one JSON object per line, each ended by a newline, in the order
// written. Refused: a missing file when mustExist (false: a file not written yet holds no measure), a line that is
// not exactly a WeightsMeasure, an id mainnetWeightsPins does not pin or written twice, a SHA-256 other than the
// pinned one, a size that is not a positive decimal, a root that is not 64 lowercase hex digits.
func ReadMainnetWeightsMeasures(path string, mustExist bool) ([]WeightsMeasure, error) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		return nil, err
	}
	return readWeightsMeasures(pins, path, mustExist)
}

func readWeightsMeasures(pins map[string]decidedWeights, path string, mustExist bool) ([]WeightsMeasure, error) {
	bz, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !mustExist {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the measures file: %w", err)
	}
	if len(bz) > 0 && bz[len(bz)-1] != '\n' {
		return nil, fmt.Errorf("the measures file %s does not end with a newline: its last line is cut", path)
	}
	var out []WeightsMeasure
	seen := map[string]bool{}
	for n, line := range bytes.Split(bytes.TrimSuffix(bz, []byte("\n")), []byte("\n")) {
		if len(bz) == 0 {
			break
		}
		var m WeightsMeasure
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("the measures file %s, line %d: %w", path, n+1, err)
		}
		if dec.More() {
			return nil, fmt.Errorf("the measures file %s, line %d: more than one object", path, n+1)
		}
		if err := checkWeightsMeasure(pins, m); err != nil {
			return nil, fmt.Errorf("the measures file %s, line %d: %w", path, n+1, err)
		}
		if seen[m.ID] {
			return nil, fmt.Errorf("the measures file %s, line %d: %s is measured twice", path, n+1, m.ID)
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	return out, nil
}

func checkWeightsMeasure(pins map[string]decidedWeights, m WeightsMeasure) error {
	pin, ok := pins[m.ID]
	switch {
	case !ok:
		return fmt.Errorf("%q is not a decided model id (pinned: %s)", m.ID, strings.Join(weightsPinIDs(pins), ", "))
	case m.Sha256 != pin.Sha256:
		return fmt.Errorf("%s: sha256 %q is not the pinned %s", m.ID, m.Sha256, pin.Sha256)
	case !weightsSize.MatchString(m.SizeBytes):
		return fmt.Errorf("%s: size_bytes %q is not a positive decimal", m.ID, m.SizeBytes)
	case !weightsHex64.MatchString(m.MerkleRoot):
		return fmt.Errorf("%s: merkle_root %q is not 64 lowercase hex digits", m.ID, m.MerkleRoot)
	}
	if _, err := strconv.ParseUint(m.SizeBytes, 10, 64); err != nil {
		return fmt.Errorf("%s: size_bytes %q is not a uint64", m.ID, m.SizeBytes)
	}
	return nil
}

// CheckMainnetWeightsAppendable refuses, before any byte of a download is read, an id mainnetWeightsPins does not
// pin, a measures file that does not read, or one that already measures the id.
func CheckMainnetWeightsAppendable(path, id string) error {
	pins, err := mainnetWeightsPins()
	if err != nil {
		return err
	}
	return checkWeightsAppendable(pins, path, id)
}

func checkWeightsAppendable(pins map[string]decidedWeights, path, id string) error {
	if _, ok := pins[id]; !ok {
		return fmt.Errorf("%q is not a decided model id of the mainnet genesis (pinned: %s)", id, strings.Join(weightsPinIDs(pins), ", "))
	}
	have, err := readWeightsMeasures(pins, path, false)
	if err != nil {
		return err
	}
	for _, m := range have {
		if m.ID == id {
			return fmt.Errorf("the measures file %s already measures %s", path, id)
		}
	}
	return nil
}

// AppendMainnetWeightsMeasure adds the line of m at the end of the measures file, made with mode 0644 if it does not
// exist, after reading the file again (checkWeightsAppendable): the one file this step writes.
func AppendMainnetWeightsMeasure(path string, m WeightsMeasure) error {
	pins, err := mainnetWeightsPins()
	if err != nil {
		return err
	}
	return appendWeightsMeasure(pins, path, m)
}

func appendWeightsMeasure(pins map[string]decidedWeights, path string, m WeightsMeasure) error {
	if err := checkWeightsMeasure(pins, m); err != nil {
		return err
	}
	if err := checkWeightsAppendable(pins, path, m.ID); err != nil {
		return err
	}
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("the measures file: %w", err)
	}
	// The mode is the file's whatever the umask: the measures are public values, read by the composer and the review.
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("the measures file %s: %w", path, err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("the measures file %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("the measures file %s: %w", path, err)
	}
	return f.Close()
}
