package searcher

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// record is what the machine keeps of its past searches: counts, times and names of sources. It never holds a word of a
// query, and an account is only a tag that changes each day. Times are Unix seconds, or milliseconds where the name says so.
type record struct {
	At  int64 // the last time it was written: the clock never goes back before it
	Day int64 // days since 1970, UTC

	// When counts were lost, no web engine is asked for 24 hours from the moment of the loss. When they were given up because
	// the clock went back, none is asked either for 24 hours from the time they were of: if that clock was the right one,
	// the time comes again.
	Lost []int64

	Searches []int64 // of the last hour
	Web      webRecord
	Accounts map[string]accountRecord // of the day
	TagKey   []byte                   // makes the tags of the day

	Engines map[string]*engineRecord
	Sources map[string]*sourceRecord
	Tool    toolRecord
}

type webRecord struct {
	Hour     []int64 // starts of the searches of the last hour
	Today    int
	Requests int // sent today to the engines for an account other than the site's
	Ended    int64
	Job      string // the last question that searched
	Rounds   int    // and how many searches it made
}

type accountRecord struct {
	Searches int
	Closed   bool // an engine refused one of its queries
}

type sourceRecord struct {
	RecentMS []int64 // requests of the last minute
	Rest     int64
}

// toolRecord counts the leases in a row that the door cut because the search tool sent too much.
type toolRecord struct {
	Cuts    int
	Stopped string // the digest of the tool that is not used any more
}

// The first line of the file names its form and holds the hash of the rest, so that a cut or changed file is never read as a
// smaller count. Another form is another name.
const recordForm = "dendra-search-pace/1 "

const (
	recordMax = 1 << 20
	lostMax   = 8 // of record.Lost
)

var errRecord = errors.New("the record of past searches cannot be read")

func readRecord(path string) (*record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, recordMax+1))
	if err != nil {
		return nil, err
	}
	first, body, _ := bytes.Cut(b, []byte("\n"))
	sum, ok := strings.CutPrefix(string(first), recordForm)
	if !ok || len(b) > recordMax || sum != fmt.Sprintf("%x", sha256.Sum256(body)) {
		return nil, errRecord
	}
	r := &record{}
	if err := json.Unmarshal(body, r); err != nil || r.At == 0 {
		return nil, errRecord
	}
	return r, nil
}

// writeRecord replaces the file whole: written beside, flushed, then renamed. A stop at any moment leaves the old one or the
// new one.
func writeRecord(path string, r *record) error {
	body, err := json.Marshal(r)
	if err == nil && len(recordForm)+2*sha256.Size+1+len(body) > recordMax {
		err = errors.New("the record of past searches is longer than this program reads")
	}
	if err != nil {
		return err
	}
	beside := path + ".new"
	f, err := os.OpenFile(beside, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s%x\n%s", recordForm, sha256.Sum256(body), body)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(beside, path); err != nil {
		return err
	}
	return syncFolder(filepath.Dir(path))
}

func syncFolder(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func newRecord(now time.Time) *record {
	r := &record{At: now.Unix(), Day: day(now), Engines: map[string]*engineRecord{}, Sources: map[string]*sourceRecord{}}
	r.newDay()
	return r
}

func day(t time.Time) int64 { return t.Unix() / 86400 }

// openRecord reads the file or starts a new one. One that cannot be read is set aside, and the web engines then rest for a
// whole day: what was already asked today is not known.
func openRecord(path string, now time.Time) (*record, error) {
	r, err := readRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return newRecord(now), nil
	case err == nil:
		return r, nil
	case !errors.Is(err, errRecord):
		return nil, err // the disk is at fault, and may be read the next time
	}
	return setAside(path, now, nil)
}

// setAside starts a new record in the place of one that is given up. The new one is on disk before the old one leaves its name:
// a stop at any moment, or a full disk, leaves the old one, and never no record, which would be read as a first start.
func setAside(path string, now time.Time, lost []int64) (*record, error) {
	r := newRecord(now)
	r.Lost = append(lost, now.Unix())
	r.Lost = r.Lost[max(0, len(r.Lost)-lostMax):]
	// A second name for whoever wants to see what was in it. Nothing depends on it.
	_ = os.Remove(path + ".unreadable")
	_ = os.Link(path, path+".unreadable")
	if err := writeRecord(path, r); err != nil {
		return nil, err
	}
	return r, nil
}

// lostUntil is when the engines may be asked again after a loss, 0 when none matters now.
func (r *record) lostUntil(now time.Time) (end int64) {
	for _, t := range r.Lost {
		if t <= now.Unix() && now.Unix() < t+86400 {
			end = max(end, t+86400)
		}
	}
	return end
}
