package jobwalk

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() { pause = func(int) {} }

// pager answers page i (0-based) of n pages; fail says how many calls of a page fail first, with which stderr.
type pager struct {
	n     int
	fail  map[int]int
	cause string
	calls []string
}

func (p *pager) run(args ...string) (string, string, error) {
	p.calls = append(p.calls, strings.Join(args, " "))
	i := 0
	for j, a := range args {
		if a == "--page-key" {
			fmt.Sscanf(args[j+1], "k%d", &i)
		}
	}
	if p.fail[i] > 0 {
		p.fail[i]--
		return "", p.cause, errors.New("exit status 1")
	}
	next := ""
	if i+1 < p.n {
		next = fmt.Sprintf("k%d", i+1)
	}
	return fmt.Sprintf(`{"job":[{"job_id":"j%d"}],"pagination":{"next_key":%q}}`, i, next), "", nil
}

func TestWalkRetriesAFailedPage(t *testing.T) {
	p := &pager{n: 3, fail: map[int]int{1: 2}, cause: "Error: post failed: read: connection reset by peer"}
	pages, err := Walk(p.run, "list-job", "--node", "https://rpc.example")
	if err != nil || len(pages) != 3 || len(p.calls) != 5 {
		t.Fatalf("pages %d, err %v, calls %d", len(pages), err, len(p.calls))
	}
	if !strings.Contains(p.calls[0], "list-job --page-limit 500 --output json --node https://rpc.example") ||
		!strings.HasSuffix(p.calls[1], "--page-key k1") {
		t.Fatalf("argv: %q", p.calls)
	}
}

func TestWalkNamesTheCauseAfterItsAttempts(t *testing.T) {
	p := &pager{n: 3, fail: map[int]int{2: 9}, cause: "noise\nError: post failed: read: connection reset by peer\n"}
	_, err := Walk(p.run, "list-job")
	if err == nil || len(p.calls) != 2+Attempts {
		t.Fatalf("err %v after %d calls", err, len(p.calls))
	}
	for _, want := range []string{"list-job unreadable", "page 3", "3 time(s)", "exit status 1", "connection reset by peer"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "noise") {
		t.Fatalf("not the last line of stderr: %q", err)
	}
}

func TestWalkRefusesWhatIsNotAListing(t *testing.T) {
	for _, c := range []struct{ answer, want string }{
		{"not JSON", "not a JSON object"},
		{"{}", "empty object"},
		{`{"job":[],"pagination":"x"}`, "pagination is not an object"},
		{`{"job":[],"pagination":{"next_key":7}}`, "key is not a string"},
	} {
		_, err := Walk(func(...string) (string, string, error) { return c.answer, "", nil }, "list-job")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.answer, err)
		}
	}
	endless := func(...string) (string, string, error) { return `{"job":[],"pagination":{"nextKey":"again"}}`, "", nil }
	if _, err := Walk(endless, "list-job"); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("an endless listing returned a prefix: %v", err)
	}
}

func TestNextKeyReadsBothSpellings(t *testing.T) {
	for doc, want := range map[string]string{`{}`: "", `{"pagination":null}`: "", `{"pagination":{}}`: "",
		`{"pagination":{"next_key":"a"}}`: "a", `{"pagination":{"next_key":"","nextKey":"b"}}`: "b"} {
		d, _ := wire.Parse([]byte(doc))
		if got, err := NextKey(d); err != nil || got != want {
			t.Errorf("%s: %q %v", doc, got, err)
		}
	}
}

func TestSharedHandsOutOneWalk(t *testing.T) {
	now := time.Unix(1000, 0)
	s := &Shared{Fresh: 10 * time.Second, Now: func() time.Time { return now }}
	walks := 0
	walk := func() ([]wire.Object, error) { walks++; return []wire.Object{{"n": walks}}, nil }
	a, _ := s.Pages("node", walk)
	b, _ := s.Pages("node", walk)
	if walks != 1 || a[0]["n"] != b[0]["n"] {
		t.Fatalf("a fresh walk was not handed out again: %d walks", walks)
	}
	if _, _ = s.Pages("other", walk); walks != 2 {
		t.Fatal("another node shared the walk")
	}
	now = now.Add(11 * time.Second)
	if _, _ = s.Pages("other", walk); walks != 3 {
		t.Fatal("a stale walk was handed out")
	}
	fails := func() ([]wire.Object, error) { walks++; return nil, errors.New("down") }
	if _, err := s.Pages("node", fails); err == nil || walks != 4 {
		t.Fatal("a failed walk read")
	}
	if _, _ = s.Pages("other", walk); walks != 4 {
		t.Fatal("a failed walk dropped the fresh listing it did not replace")
	}
	now = now.Add(retryCap)
	if _, err := s.Pages("node", fails); err == nil {
		t.Fatal("a failed walk read")
	}
	// Past the pause a failure leaves, the next call walks again: the failure was never kept as a listing.
	now = now.Add(retryCap)
	if _, err := s.Pages("node", fails); err == nil || walks != 6 {
		t.Fatalf("a failed walk was kept: %d walks", walks)
	}
	var none *Shared
	if _, _ = none.Pages("node", walk); walks != 7 {
		t.Fatal("a nil Shared did not walk")
	}
}

// The miner builds its Shared as a literal (run_verb.go::runCLI): a failed walk must still pause the next ones for
// that node, as NewShared does, so a relay or a node down is not walked again by every pass.
func TestLiteralSharedPausesAfterFailure(t *testing.T) {
	now := time.Unix(1000, 0)
	s := &Shared{Fresh: 10 * time.Second, Now: func() time.Time { return now }}
	walks := 0
	fails := func() ([]wire.Object, error) { walks++; return nil, errors.New("down") }
	if _, err := s.Pages("node", fails); err == nil || walks != 1 {
		t.Fatal("a failed walk read")
	}
	if _, err := s.Pages("node", fails); err == nil || walks != 1 {
		t.Fatalf("a failure right after a failure walked again: %d walks", walks)
	}
	now = now.Add(retryCap)
	if _, err := s.Pages("node", fails); err == nil || walks != 2 {
		t.Fatalf("the pause did not end: %d walks", walks)
	}
}

func TestSharedCallersWaitForTheWalkUnderWay(t *testing.T) {
	s := &Shared{Fresh: time.Minute}
	var walks atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	walk := func() ([]wire.Object, error) {
		if walks.Add(1) == 1 {
			close(started)
		}
		<-release
		return []wire.Object{{"ok": true}}, nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = s.Pages("node", walk) }()
	<-started
	got := make(chan []wire.Object)
	go func() { p, _ := s.Pages("node", walk); got <- p }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if p := <-got; len(p) != 1 || walks.Load() != 1 {
		t.Fatalf("a second caller walked on its own: %d walks", walks.Load())
	}
}

func TestSharedWalkBacksOffAfterLatePageFailure(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewShared()
	s.Now = func() time.Time { return now }
	p := &pager{n: 64, fail: map[int]int{49: 6 * Attempts}, cause: "Error: connection reset by peer"}
	walk := func() ([]wire.Object, error) { return Walk(p.run, "list-job") }
	for _, delay := range []time.Duration{30, 60, 120, 120, 120, 120} {
		delay *= time.Second
		start := now
		before := len(p.calls)
		pages, err := s.Pages("public", walk)
		if pages != nil || err == nil || !strings.Contains(err.Error(), "page 50") || len(p.calls)-before != 49+Attempts {
			t.Fatalf("failed walk = %d pages, %d calls, error %v", len(pages), len(p.calls)-before, err)
		}
		if wait := s.retries["public"].until.Sub(start); wait < delay*4/5 || wait >= delay {
			t.Fatalf("delay %s has no jitter within [%s, %s)", wait, delay*4/5, delay)
		}
		before = len(p.calls)
		for now = now.Add(4 * time.Second); now.Before(start.Add(delay * 4 / 5)); now = now.Add(4 * time.Second) {
			pages, err = s.Pages("public", walk)
			if pages != nil || err == nil || !strings.Contains(err.Error(), "connection reset by peer") || len(p.calls) != before {
				t.Fatalf("poll after %s ran another walk or lost the failure: %v", now.Sub(start), err)
			}
		}
		now = start.Add(delay)
	}
	if pages, err := s.Pages("public", walk); err != nil || len(pages) != p.n {
		t.Fatalf("recovered walk = %d pages, error %v", len(pages), err)
	}
	now = now.Add(time.Minute)
	p.fail[49] = Attempts
	if _, err := s.Pages("public", walk); err == nil {
		t.Fatal("the expired walk hid the failure")
	}
	if pages, err := s.Pages("local", walk); err != nil || len(pages) != p.n {
		t.Fatalf("the public failure prevented a local walk: %v", err)
	}
	now = now.Add(30 * time.Second)
	if pages, err := s.Pages("public", walk); err != nil || len(pages) != p.n {
		t.Fatalf("the successful walk did not reset the public delay: %v", err)
	}
}
