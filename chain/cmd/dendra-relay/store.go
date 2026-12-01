package main

// Disk store of the relay: the sealed reveal stops being a volatile artifact.
//
// Every deposit is written before it is served, the boot re-reads everything, and the relay
// refuses to serve when the store cannot be opened for writing: a relay answering without
// persistence would freeze a held fee the first time the process restarted. Records are written
// atomically (temporary file, rename, fsync of the file and of the directory), so a crash in the
// middle leaves the previous state.
//
// The key comes from the network and never decides a path: the file name is the digest of
// kind and key, and the real key lives inside the record. Nothing is discarded at load on account
// of size or count; only age evicts, at load and at deposit, since a restart must never destroy
// evidence that ordinary traffic would not.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// recSuffix is the extension of a record file. Anything else in a kind directory is the leftover
// of an interrupted write and is ignored, never loaded.
const recSuffix = ".rec"

// errStoreFull: the store is full and no entry has passed its retention window. The deposit is
// refused rather than an older proof erased: a refusal is retried, destroyed evidence is not.
var errStoreFull = fmt.Errorf("store full")

// errStoreUnavailable: the store cannot be opened for writing. Fatal, never swallowed: no value of
// the store variable may make the relay volatile, so the location is configurable and the
// existence is not.
var errStoreUnavailable = fmt.Errorf("store unavailable")

// storeRecordName is the file name of one record: a digest, never the key.
func storeRecordName(kind, key string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + key))
	return hex.EncodeToString(sum[:]) + recSuffix
}

// storeRecord is one record as it sits in its file: the key, the rank, the deposit time and the
// body, base64. The rank is the ordering across restarts; the reference writes
// time_ns*1000+counter, a number past what an int64 holds, so the rank is kept here as the decimal
// digits the JSON carried and ordered by length, then lexicographically. Same digits, same order.
type storeRecord struct {
	key  string
	rank string
	ts   float64
	data []byte
}

// DiskStore mirrors the in-RAM kinds on disk. It has no ceiling of its own: the bound lives where
// the write is decided, and only there.
type DiskStore struct {
	root  string
	kinds []string

	lastLoadCorrupt int
	lastLoadExpired int
	lastRank        string // highest rank this process wrote, so ranks stay strictly increasing
}

// openDiskStore creates the tree and proves it is writable, failing loudly otherwise.
func openDiskStore(root string, kinds []string) (*DiskStore, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, root, err)
	}
	s := &DiskStore{root: abs, kinds: append([]string(nil), kinds...)}
	for _, k := range kinds {
		if err := os.MkdirAll(filepath.Join(abs, k), 0o700); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, abs, err)
		}
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, abs, err)
	}
	probe := filepath.Join(abs, ".probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, abs, err)
	}
	if err := syncFile(probe); err != nil {
		os.Remove(probe)
		return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, abs, err)
	}
	if err := os.Remove(probe); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errStoreUnavailable, abs, err)
	}
	return s, nil
}

// syncFile fsyncs one file, the part of the atomic write that makes the content durable.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// syncDir fsyncs a directory, so the rename itself is durable. Best effort: some systems refuse it.
func syncDir(path string) {
	d, err := os.Open(path)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// nextRank is the monotonic rank of the next record. The reference derives it from the clock with
// a counter for ties; here the clock feeds the same decimal space and the store keeps its own
// writes strictly increasing, so the FIFO order survives every restart.
func (s *DiskStore) nextRank(now time.Time) string {
	n := now.UnixNano()
	if s.lastRank != "" && len(s.lastRank) <= 19 {
		var last int64
		fmt.Sscanf(s.lastRank, "%d", &last)
		if n <= last {
			n = last + 1
		}
	}
	s.lastRank = fmt.Sprintf("%d", n)
	return s.lastRank
}

// rankLess orders two ranks: the shorter decimal is the smaller, equal lengths compare as strings.
func rankLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// Write puts one record on disk, atomically. The deposit time is what allows eviction by age: an
// entry is discardable only once it has passed the audit window, never because others arrived
// after it.
func (s *DiskStore) write(kind, key string, data []byte, seq string, ts float64) error {
	if ts == 0 {
		ts = float64(time.Now().UnixNano()) / 1e9
	}
	if seq == "" {
		seq = s.nextRank(time.Now())
	}
	rec := map[string]any{
		"k": key,
		"n": json.RawMessage(seq),
		"t": ts,
		"b": base64.StdEncoding.EncodeToString(data),
	}
	raw, err := marshalCompact(rec)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.root, kind)
	tmp, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, storeRecordName(kind, key))); err != nil {
		os.Remove(name)
		return err
	}
	syncDir(dir)
	return nil
}

// remove erases one record. Already gone is the intended state.
func (s *DiskStore) remove(kind, key string) {
	_ = os.Remove(filepath.Join(s.root, kind, storeRecordName(kind, key)))
}

// load reads every record of every kind, oldest first, and purges the ones past the retention. An
// unreadable record is ignored and counted, never guessed: returning approximate content would be
// worse than absence, since a judge would conclude on a lie.
func (s *DiskStore) load(retention float64, now float64) map[string][]storeRecord {
	if now == 0 {
		now = float64(time.Now().UnixNano()) / 1e9
	}
	s.lastLoadCorrupt = 0
	s.lastLoadExpired = 0
	out := map[string][]storeRecord{}
	for _, kind := range s.kinds {
		dir := filepath.Join(s.root, kind)
		names, err := os.ReadDir(dir)
		if err != nil {
			out[kind] = nil
			continue
		}
		var items []storeRecord
		for _, e := range names {
			name := e.Name()
			if !strings.HasSuffix(name, recSuffix) {
				continue // the leftover of an interrupted write: ignored, never loaded
			}
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				s.lastLoadCorrupt++
				continue
			}
			var rec struct {
				K string          `json:"k"`
				N json.RawMessage `json:"n"`
				T *float64        `json:"t"`
				B string          `json:"b"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				s.lastLoadCorrupt++
				continue
			}
			data, err := base64.StdEncoding.DecodeString(rec.B)
			if err != nil {
				s.lastLoadCorrupt++
				continue
			}
			rank := strings.TrimSpace(string(rec.N))
			// A record without t is an older one: the rank carries the time, so the instant is
			// derived from it instead of making such records immortal or erasing them all.
			ts := 0.0
			if rec.T != nil {
				ts = *rec.T
			} else {
				ts = rankToSeconds(rank)
			}
			items = append(items, storeRecord{key: rec.K, rank: rank, ts: ts, data: data})
		}
		if retention > 0 {
			kept := items[:0]
			for _, it := range items {
				if now-it.ts > retention {
					s.remove(kind, it.key)
					s.lastLoadExpired++
					continue
				}
				kept = append(kept, it)
			}
			items = kept
		}
		sort.SliceStable(items, func(i, j int) bool { return rankLess(items[i].rank, items[j].rank) })
		out[kind] = items
	}
	return out
}

// rankToSeconds derives an instant from a reference rank (time_ns*1000+counter): nanoseconds with
// three zero digits appended.
func rankToSeconds(rank string) float64 {
	v, ok := newNumberFromString(rank)
	if !ok {
		return 0
	}
	return v / 1e9 / 1e3
}

// count reads how many records each kind holds on disk.
func (s *DiskStore) count() map[string]int {
	c := map[string]int{}
	for _, kind := range s.kinds {
		names, err := os.ReadDir(filepath.Join(s.root, kind))
		if err != nil {
			c[kind] = 0
			continue
		}
		n := 0
		for _, e := range names {
			if strings.HasSuffix(e.Name(), recSuffix) {
				n++
			}
		}
		c[kind] = n
	}
	return c
}

// newNumberFromString parses a decimal of any size into a float64, the precision a rank needs for
// ordering records that are seconds or days apart.
func newNumberFromString(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	var v float64
	if _, err := fmt.Sscanf(s, "%g", &v); err != nil {
		return 0, false
	}
	return v, true
}
