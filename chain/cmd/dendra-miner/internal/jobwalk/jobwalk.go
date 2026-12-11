// Package jobwalk reads a paginated listing of x/jobs (`query jobs list-job`, `list-miner`) for the judge and the
// reveal worker: every page or nothing, a failed page tried again a bounded number of times, and the cause of a
// listing left unread named from what dendrad said.
//
// The audit of the judges (09/12, kit.md section 0) found the listing grown to 23 pages of 500 jobs, walked twice
// at once by one kit (judge and reveal), each walk dropped on its first failed call, and the cause thrown away. The
// listing keeps every job ever opened, so the walk keeps growing until the chain answers a judge's seats directly
// (the JudgeSeats query, written on another branch; judge_chain.go::judgeWorker.listJobs asks it first and walks
// when the chain or dendrad does not know it).
package jobwalk

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	// PageLimit is the size of one page: the chain's listing caps a request at its own maximum, and 500 keeps
	// one page near 190 KB (kit.md section 0.2).
	PageLimit = "500"
	// MaxPages bounds one walk; past it the listing is unread, a prefix is never returned.
	MaxPages = 400
	// Attempts is how many times one page is asked for before the walk gives up.
	Attempts = 3
	// FreshDefault is how long a finished walk is handed out again by Shared: the judge and the reveal worker each
	// pass every 4 s (run_verb.go), so one walk serves both passes, and a job disputed meanwhile is seen at most this
	// long after the walk ends, far inside a commit phase of 120 blocks.
	FreshDefault = 10 * time.Second
)

// pause is the wait before the next attempt at a page: one second, then two.
var pause = func(attempt int) { time.Sleep(time.Duration(attempt) * time.Second) }

// Run is one dendrad call: its stdout, its stderr and its error.
type Run func(args ...string) (string, string, error)

// Walk reads every page of `query jobs <sub>`; args are the other arguments of each call (a height, the node), and
// the page key goes last. A page that does not answer with a non-empty JSON object is asked for again, Attempts
// times in all; the error then names the page, the attempts and the last cause. The answer is the decoded pages,
// in order, shared read-only with whoever else reads them.
func Walk(run Run, sub string, args ...string) ([]wire.Object, error) {
	var pages []wire.Object
	key := ""
	for page := 1; page <= MaxPages; page++ {
		call := append([]string{"query", "jobs", sub, "--page-limit", PageLimit, "--output", "json"}, args...)
		if key != "" {
			call = append(call, "--page-key", key)
		}
		d, err := readPage(run, call)
		if err != nil {
			return nil, fmt.Errorf("%s unreadable: page %d failed %d time(s), last: %w", sub, page, Attempts, err)
		}
		pages = append(pages, d)
		next, err := NextKey(d)
		if err != nil {
			return nil, fmt.Errorf("%s unreadable: page %d: %w", sub, page, err)
		}
		if next == "" {
			return pages, nil
		}
		key = next
	}
	return nil, fmt.Errorf("%s unreadable: more than %d pages, and a prefix is never returned", sub, MaxPages)
}

func readPage(run Run, call []string) (wire.Object, error) {
	var last error
	for attempt := 1; attempt <= Attempts; attempt++ {
		if attempt > 1 {
			pause(attempt - 1)
		}
		out, stderr, err := run(call...)
		if err != nil {
			last = errors.New(chaincli.Cause(err, stderr))
			continue
		}
		d, err := wire.Parse([]byte(out))
		switch {
		case err != nil:
			last = fmt.Errorf("rc=0 but the answer is not a JSON object (%v)", err)
		case len(d) == 0:
			last = errors.New("rc=0 but the answer is an empty object")
		default:
			return d, nil
		}
	}
	return nil, last
}

// NextKey is the key of the page after d: "" at the end of the listing (no pagination, or an empty key), an error
// when the pagination or its key is not what the chain writes.
func NextKey(d wire.Object) (string, error) {
	raw, present := d["pagination"]
	if !present || raw == nil {
		return "", nil
	}
	page, ok := raw.(map[string]any)
	if !ok {
		return "", errors.New("pagination is not an object")
	}
	key := page["next_key"]
	if key == nil || key == "" {
		key = page["nextKey"]
	}
	if key == nil {
		return "", nil
	}
	s, ok := key.(string)
	if !ok {
		return "", errors.New("pagination key is not a string")
	}
	return s, nil
}

// Shared lets the tasks of one process share a listing. A walk finished less than Fresh ago is handed out again,
// and a caller that arrives while a walk runs waits for it instead of starting its own; a failed walk is never kept.
// The key names what is walked (the node): a caller with another key walks on its own. A nil Shared walks every
// time.
type Shared struct {
	Fresh time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu      sync.Mutex
	key     string
	pages   []wire.Object
	at      time.Time
	running *flight
}

type flight struct {
	key   string
	done  chan struct{}
	pages []wire.Object
	err   error
}

func (s *Shared) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Pages is the listing named key: the last walk when it is fresh, the walk under way when there is one, or the
// answer of walk.
func (s *Shared) Pages(key string, walk func() ([]wire.Object, error)) ([]wire.Object, error) {
	if s == nil {
		return walk()
	}
	s.mu.Lock()
	if now := s.now(); s.pages != nil && s.key == key && !now.Before(s.at) && now.Sub(s.at) < s.Fresh {
		pages := s.pages
		s.mu.Unlock()
		return pages, nil
	}
	if f := s.running; f != nil && f.key == key {
		s.mu.Unlock()
		<-f.done
		return f.pages, f.err
	}
	f := &flight{key: key, done: make(chan struct{})}
	s.running = f
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.running == f {
			s.running = nil
		}
		if f.err == nil && f.pages != nil {
			s.key, s.pages, s.at = key, f.pages, s.now()
		}
		s.mu.Unlock()
		close(f.done)
	}()
	f.err = errors.New("the walk did not finish")
	f.pages, f.err = walk()
	return f.pages, f.err
}
