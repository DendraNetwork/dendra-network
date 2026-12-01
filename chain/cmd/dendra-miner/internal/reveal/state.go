package reveal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The reveal state (G127): what the worker must remember across a restart to finish a reveal it began, and
// nothing it could reveal. It holds job and juror identifiers, heights and flags; the question, the answer,
// the prompt salt and the key never enter it. Everything a reveal seals is read again from the relay with the
// key on disk, as on the first attempt, so a restart costs a read and never a secret written down.
//
// The file lives in the miner's data volume beside the state document (internal/status::DefaultPath), mode
// 0600, written through a synced temporary file and a rename (wire.PrivateWrite).

// stateSchema is the version of the file; another version is set aside, never read as this one.
const stateSchema = 1

// jobRecord is one disputed job of this primary.
type jobRecord struct {
	Window    *Window  `json:"window,omitempty"`
	Members   []string `json:"members,omitempty"`   // the jury as last read
	Delivered []string `json:"delivered,omitempty"` // the jurors whose deposit the relay holds (stored or 409)
	Complete  bool     `json:"complete,omitempty"`  // every keyed juror of the last read holds its deposit
	Marked    bool     `json:"marked,omitempty"`    // listed in a marker epoch already
	Closed    bool     `json:"closed,omitempty"`    // the window ended: nothing more is deposited
	Seen      int64    `json:"first_seen"`          // UTC seconds of the first round that saw the dispute
}

func (r *jobRecord) delivered(id string) bool {
	i := sort.SearchStrings(r.Delivered, id)
	return i < len(r.Delivered) && r.Delivered[i] == id
}

func (r *jobRecord) deliver(ids ...string) {
	r.Delivered = uniqueSorted(append(r.Delivered, ids...))
}

// stateDoc is the file.
type stateDoc struct {
	Schema int                   `json:"schema"`
	Miner  string                `json:"miner"`
	Jobs   map[string]*jobRecord `json:"jobs"`
	// Markers are the jobs revealed in each epoch whose marker is not anchored yet, by epoch number.
	Markers map[string][]string `json:"markers"`
}

func newState(miner string) *stateDoc {
	return &stateDoc{Schema: stateSchema, Miner: miner, Jobs: map[string]*jobRecord{}, Markers: map[string][]string{}}
}

// loadState reads the state at path. An absent file is an empty state. A file that cannot be read as this
// miner's state is set aside under a new name, never erased, and the worker starts empty: the alert says so.
// When it cannot even be set aside, the state is kept in memory only for this run, so that nothing overwrites it.
func loadState(path, miner string, now time.Time) (st *stateDoc, persist bool, alert string) {
	st = newState(miner)
	if path == "" {
		return st, false, ""
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, true, ""
	}
	if err == nil {
		var d stateDoc
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&d); err == nil && (d.Schema != stateSchema || d.Miner != miner) {
			err = fmt.Errorf("schema %d of miner %q, not schema %d of %q", d.Schema, d.Miner, stateSchema, miner)
		}
		if err == nil {
			if d.Jobs == nil {
				d.Jobs = map[string]*jobRecord{}
			}
			if d.Markers == nil {
				d.Markers = map[string][]string{}
			}
			for job, r := range d.Jobs {
				if r == nil || !SafeJobID(job) {
					delete(d.Jobs, job)
					continue
				}
				r.Delivered = uniqueSorted(r.Delivered)
			}
			return &d, true, ""
		}
	}
	aside := fmt.Sprintf("%s.unreadable-%d", path, now.Unix())
	if _, statErr := os.Lstat(aside); statErr == nil {
		return st, false, fmt.Sprintf("reveal state %s unreadable (%s) and %s already exists: kept in memory only for this run",
			path, clip(err.Error(), 120), aside)
	}
	if rerr := os.Rename(path, aside); rerr != nil {
		return st, false, fmt.Sprintf("reveal state %s unreadable (%s) and not set aside (%s): kept in memory only for this run",
			path, clip(err.Error(), 120), clip(rerr.Error(), 120))
	}
	return st, true, fmt.Sprintf("reveal state %s unreadable (%s): set aside as %s, started empty", path, clip(err.Error(), 120), aside)
}

// encode is the file's bytes.
func (s *stateDoc) encode() ([]byte, error) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// write replaces the file; a directory it creates is the owner's only.
func (s *stateDoc) write(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return wire.PrivateWrite(path, raw)
}

func epochKey(e uint64) string { return strconv.FormatUint(e, 10) }

// markerEpochs are the epochs with jobs waiting for their marker, in order.
func (s *stateDoc) markerEpochs() []uint64 {
	var out []uint64
	for k := range s.Markers {
		if e, err := strconv.ParseUint(k, 10, 64); err == nil {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s *stateDoc) mark(e uint64, job string) {
	s.Markers[epochKey(e)] = uniqueSorted(append(s.Markers[epochKey(e)], job))
}
