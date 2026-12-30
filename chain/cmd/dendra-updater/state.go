package main

// The tool's own record, $KIT/updater/state.json, written whole by a temporary file, fsync and rename:
// the releases seen and when, the refusals of tag objects (keyed by the object, the tree the clone sits on
// and the revocations, never fetched again under that key, and forgotten once origin no longer publishes
// the object: the record is bounded by what the forge publishes, never by a count that a flood of tags
// would cycle through), every revocation followed (kept for good, so that a forge that deletes one does
// not make the kit forget it), the release this tool applied, the last pass and the history of updates. A record that does not parse is moved aside and said, and a
// fresh one starts: the delays then count again from now (stricter), and the revocations are read again
// from the forge at the same pass.

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	stateSchema   = 1
	historyMax    = 50
	logMaxBytes   = 1 << 20
	stateFileName = "state.json"
)

type cachedRefusal struct {
	Obj    string    `json:"object"`
	Tag    string    `json:"tag"`
	Key    string    `json:"key"`
	Why    string    `json:"why"`
	Dep    string    `json:"depends_on"`       // depObject, depTrust or depTree: what the key of this entry names
	Signed bool      `json:"signed,omitempty"` // a refusal of a project release (evaluation.Signed)
	When   time.Time `json:"when"`
}

type revokedEntry struct {
	From string   `json:"from"` // the revocation tag, and its object id
	Obj  string   `json:"object"`
	Tags []string `json:"tags,omitempty"`
	Keys []string `json:"keys,omitempty"`
}

type updateRecord struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	At     time.Time `json:"at"`
	Result string    `json:"result"`
}

// stageTry is a stage of a release of a higher epoch that failed or stayed without its node image, Fails
// times in a row, the last at Last: the next try waits stageRetryWait(Fails) (suite s3).
type stageTry struct {
	Tag    string    `json:"tag"`
	Commit string    `json:"commit"`
	Fails  int       `json:"fails"`
	Why    string    `json:"why"`
	Last   time.Time `json:"last"`
}

// currentRelease is the release this tool verified and moved the clone to (or found the clone on).
type currentRelease struct {
	Tag    string `json:"tag"`
	Obj    string `json:"object"`
	Commit string `json:"commit"`
}

type kitState struct {
	Schema     int                      `json:"schema"`
	Seen       map[string]*seenRelease  `json:"seen"`        // tag object id -> first sight
	Refused    map[string]cachedRefusal `json:"refused"`     // what it depends on (runner.refusalKey) -> refusal of a release tag
	RevRefused map[string]cachedRefusal `json:"rev_refused"` // the same, for a revocation tag
	Current    *currentRelease          `json:"current,omitempty"`
	StageTry   *stageTry                `json:"stage_try,omitempty"` // the stage that failed last, and how often
	Revoked    []revokedEntry           `json:"revoked"`
	History    []updateRecord           `json:"history"`
	Status     *statusDoc               `json:"status,omitempty"`
}

func newState() *kitState {
	return &kitState{Schema: stateSchema, Seen: map[string]*seenRelease{}, Refused: map[string]cachedRefusal{}, RevRefused: map[string]cachedRefusal{}}
}

// loadState reads the record; note tells of a record moved aside.
func loadState(dir string) (st *kitState, note string, err error) {
	p := filepath.Join(dir, stateFileName)
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return newState(), "", nil
	}
	if err != nil {
		return nil, "", err
	}
	st = newState()
	if jerr := json.Unmarshal(b, st); jerr != nil || st.Schema != stateSchema {
		aside := fmt.Sprintf("%s.unreadable-%s", p, time.Now().UTC().Format("20060102T150405Z"))
		os.Rename(p, aside)
		return newState(), fmt.Sprintf("the record %s did not parse and is kept as %s: delays count again from now, and revocations are read again from the forge", p, aside), nil
	}
	if st.Seen == nil {
		st.Seen = map[string]*seenRelease{}
	}
	if st.Refused == nil {
		st.Refused = map[string]cachedRefusal{}
	}
	if st.RevRefused == nil {
		st.RevRefused = map[string]cachedRefusal{}
	}
	for _, cache := range []map[string]cachedRefusal{st.Refused, st.RevRefused} {
		for key, c := range cache {
			if !namedRefusal(c.Key) || key != "object "+c.Obj {
				continue
			}
			delete(cache, key)
			tag := tagKey(remoteTag{Name: c.Tag, Obj: c.Obj})
			if _, exists := cache[tag]; !exists && c.Key == "header" && c.Tag != "" {
				cache[tag] = c
			}
		}
	}
	return st, "", nil
}

// save writes the record whole, then trims what grows.
func (st *kitState) save(dir string) error {
	st.trim()
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, stateFileName), append(b, '\n'), 0o644)
}

func (st *kitState) trim() {
	if len(st.History) > historyMax {
		st.History = st.History[len(st.History)-historyMax:]
	}
}

// prune forgets the refusals and the first sights of objects origin no longer publishes, and the refusals
// whose key no longer names what they depend on now (holds: a tree the clone left, a signers file or a set
// of revocations that changed), so the record does not grow at each update. A revocation followed is never
// forgotten.
func (st *kitState) prune(published map[string]bool, holds func(key string, c cachedRefusal) bool) {
	for k, v := range st.Refused {
		if !published[v.Obj] || !holds(k, v) {
			delete(st.Refused, k)
		}
	}
	for k, v := range st.RevRefused {
		if !published[v.Obj] || !holds(k, v) {
			delete(st.RevRefused, k)
		}
	}
	for obj := range st.Seen {
		if !published[obj] {
			delete(st.Seen, obj)
		}
	}
}

func (st *kitState) revocations() revocationSet {
	r := newRevocationSet()
	for _, e := range st.Revoked {
		for _, t := range e.Tags {
			r.Tags[t] = true
		}
		for _, k := range e.Keys {
			r.Keys[k] = true
		}
	}
	return r
}

func (st *kitState) hasRevocation(obj string) bool {
	for _, e := range st.Revoked {
		if e.Obj == obj {
			return true
		}
	}
	return false
}

// writeAtomic writes a file by a temporary file in the same directory, fsync, rename, and fsync of the
// directory: a reader sees the old file or the new one, never a part.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// loadSeed reads the kit's spread seed, made once from the system's random source.
func loadSeed(dir string) ([]byte, error) {
	p := filepath.Join(dir, "seed")
	if b, err := os.ReadFile(p); err == nil && len(b) == 32 {
		return b, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if err := writeAtomic(p, b, 0o600); err != nil {
		return nil, err
	}
	return b, nil
}
