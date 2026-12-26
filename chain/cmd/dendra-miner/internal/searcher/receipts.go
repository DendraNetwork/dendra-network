package searcher

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// receipts is a folder with one file for each UTC day, and in it one line for each request that left: the time, the source and
// the job that asked. A miner who is asked what left his connection has these lines to show. They hold no word of a query.
type receipts struct{ dir string }

const (
	receiptDays  = 90
	receiptProof = 7 // days with receipts near a date, before old ones are removed for it
)

var (
	receiptName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	plainJob    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// jobWord writes a job number that could hold anything as its hash: whoever knows the number can still find its line.
func jobWord(job string) string {
	if plainJob.MatchString(job) {
		return job
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(job)))
}

func (r receipts) add(now time.Time, source, job string) error {
	path := filepath.Join(r.dir, now.UTC().Format(time.DateOnly))
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) { // the first line of the day
		if err := r.prune(now); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s %s %s\n", now.UTC().Format(time.RFC3339), source, jobWord(job))
	return errors.Join(err, f.Sync(), f.Close())
}

func (r receipts) days() ([]string, error) {
	entries, err := os.ReadDir(r.dir)
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && receiptName.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, err
}

// prune removes the days of its own that are more than 90 days old, and nothing else. A clock that is a year ahead would
// make all of them old, so the date is believed only once several days near it have their receipts.
func (r receipts) prune(now time.Time) error {
	oldest := now.UTC().AddDate(0, 0, -receiptDays).Format(time.DateOnly)
	days, err := r.days()
	near := 1 // today, whose first line comes next
	for _, name := range days {
		if name >= oldest {
			near++
		}
	}
	if near < receiptProof {
		return err
	}
	for _, name := range days {
		if name < oldest {
			err = errors.Join(err, os.Remove(filepath.Join(r.dir, name)))
		}
	}
	return err
}

// Receipts prints every line that is kept in the state folder, the oldest first.
func Receipts(state string, to io.Writer) error {
	r := receipts{filepath.Join(state, receiptsFolder)}
	days, err := r.days()
	if err != nil {
		return err
	}
	w := bufio.NewWriter(to)
	for _, name := range days {
		f, err := os.Open(filepath.Join(r.dir, name))
		if err != nil {
			return err
		}
		_, err = io.Copy(w, f)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return w.Flush()
}
