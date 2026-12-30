package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// heldRelay answers like a relay that holds the list of a miner (cmd/dendra-relay/wait.go), or like one that does not
// know the preference when plain is set.
type heldRelay struct {
	*httptest.Server
	plain bool

	mu       sync.Mutex
	req      map[string]any // the stored requests
	version  int            // of the list
	woken    chan struct{}
	lists    []time.Time
	waits    []string
	dialled  map[string]bool // the connections that carried a list
	taken    map[string]time.Time
	refusing bool

	// The pieces of the answers: what the relay says to the nth one, 200 when piece is nil.
	piece  func(n int, frame []byte) (status int, word string)
	posts  int
	frames [][]byte
	tokens map[string]bool
}

func newHeldRelay(t *testing.T, plain bool) *heldRelay {
	t.Helper()
	r := &heldRelay{plain: plain, req: map[string]any{}, woken: make(chan struct{}), dialled: map[string]bool{}, taken: map[string]time.Time{}, tokens: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /list", r.list)
	mux.HandleFunc("GET /req/{key}", func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		key := q.PathValue("key")
		if r.taken[key].IsZero() {
			r.taken[key] = time.Now()
		}
		_ = json.NewEncoder(w).Encode(r.req[key])
	})
	mux.HandleFunc("POST /live/{key}", r.live)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	type connection struct{}
	r.Server = httptest.NewUnstartedServer(mux)
	r.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, connection{}, c)
	}
	r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/list" {
			r.mu.Lock()
			r.dialled[q.Context().Value(connection{}).(net.Conn).RemoteAddr().String()] = true
			r.mu.Unlock()
		}
		mux.ServeHTTP(w, q)
	})
	r.Start()
	t.Cleanup(func() {
		r.CloseClientConnections()
		r.Close()
	})
	return r
}

func (r *heldRelay) list(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	r.lists = append(r.lists, time.Now())
	r.waits = append(r.waits, q.Header.Get(live.WaitHeader))
	if r.refusing {
		r.mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	tag := func() string { return fmt.Sprintf(`"%d"`, r.version) }
	seconds := live.WaitSeconds(q.Header.Values(live.WaitHeader))
	if r.plain || q.Header.Get("If-None-Match") == "" || q.URL.Query().Get("suffix") == "" {
		seconds = 0
	}
	over := time.After(time.Duration(seconds) * time.Second)
	for waiting := seconds > 0; waiting && q.Header.Get("If-None-Match") == tag(); {
		woken := r.woken
		r.mu.Unlock()
		select {
		case <-woken:
		case <-over:
			waiting = false
		case <-q.Context().Done():
			waiting = false
		}
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	if seconds > 0 {
		w.Header().Set(live.AppliedHeader, live.Wait(seconds))
	}
	w.Header().Set("ETag", tag())
	if q.Header.Get("If-None-Match") == tag() {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	keys := []string{}
	for key := range r.req {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	_ = json.NewEncoder(w).Encode(map[string]any{"req": keys, "res": []string{}})
}

func (r *heldRelay) live(w http.ResponseWriter, q *http.Request) {
	frame, _ := io.ReadAll(q.Body)
	r.mu.Lock()
	r.posts++
	n, answer := r.posts, r.piece
	r.mu.Unlock()
	status, word := http.StatusOK, ""
	if answer != nil {
		status, word = answer(n, frame)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if status == http.StatusOK {
		r.frames = append(r.frames, frame)
		r.tokens[q.Header.Get(live.TokenHeader)] = true
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": word})
}

// store puts a request on the relay and says when.
func (r *heldRelay) store(key string, body any) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.req[key] = body
	r.version++
	close(r.woken)
	r.woken = make(chan struct{})
	return time.Now()
}

func (r *heldRelay) read(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// pollMiner runs the daemon's loop against a relay until the test ends.
func pollMiner(t *testing.T, r *heldRelay, change ...func(*miner)) {
	t.Helper()
	fakeCLI(t, "exit 1")
	sk, _ := sealedDelivery(t)
	m := &miner{id: "m1", relay: r.URL, dir: t.TempDir(), sk: sk, epochAt: time.Now(), done: map[string]bool{}, engine: engine{Name: "mock", EmbedMode: "hash"}}
	for _, f := range change {
		f(m)
	}
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() {
		defer close(over)
		_ = m.poll(ctx, func() {}, func() error { return m.passHeld(ctx, pollWait) })
	}()
	t.Cleanup(func() {
		stop()
		<-over
	})
}

// A question stored while the relay holds the miner's list is taken at once, not at the next round.
func TestAQuestionIsTakenDuringTheWait(t *testing.T) {
	r := newHeldRelay(t, false)
	pollMiner(t, r)
	// The second list is the first one the relay can hold: it needs the tag of the first.
	waitFor(t, 15*time.Second, func() bool {
		held := false
		r.read(func() { held = len(r.lists) == 2 })
		return held
	})
	best := time.Hour // of a few: the machine of the bench may be busy
	for i := 0; i < 4 && best > 300*time.Millisecond; i++ {
		time.Sleep(400 * time.Millisecond)
		key := fmt.Sprintf("w%d__m1", i)
		stored := r.store(key, map[string]any{"client_eph_pk": "00"})
		var taken time.Time
		waitFor(t, 10*time.Second, func() bool {
			r.read(func() { taken = r.taken[key] })
			return !taken.IsZero()
		})
		best = min(best, taken.Sub(stored))
	}
	if best > 300*time.Millisecond {
		t.Fatalf("a question is taken %s after its deposit", best.Round(time.Millisecond))
	}
}

func waitFor(t *testing.T, bound time.Duration, ready func() bool) {
	t.Helper()
	for end := time.Now().Add(bound); !ready(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("nothing after %s", bound)
		}
	}
}

// A relay that does not know the preference sees one list every 3 seconds, as before.
func TestAnOlderRelayKeepsItsPace(t *testing.T) {
	r := newHeldRelay(t, true)
	pollMiner(t, r)
	// Measure the interval between requests. Setup before the first
	// request and descheduling the observer after the window do not count.
	var end time.Time
	waitFor(t, 6500*time.Millisecond, func() bool {
		r.read(func() {
			if len(r.lists) > 0 {
				end = r.lists[0].Add(6500 * time.Millisecond)
			}
		})
		return !end.IsZero()
	})
	// Stop early on a fourth request, otherwise close the observation
	// window at its original length. Use arrival times even if we wake late.
	for time.Now().Before(end) {
		fourth := false
		r.read(func() { fourth = len(r.lists) >= 4 })
		if fourth {
			break
		}
		time.Sleep(min(50*time.Millisecond, time.Until(end)))
	}
	r.read(func() {
		n := 0
		for _, at := range r.lists {
			if at.Before(end) {
				n++
			}
		}
		if n < 2 || n > 3 || shortest(r.lists) < pollEvery-500*time.Millisecond {
			t.Errorf("%d lists in 6.5 s, got %v", n, r.lists)
		}
		if len(r.waits) < 2 || r.waits[0] != "" || r.waits[1] != live.Wait(pollWait) {
			t.Errorf("preferences %q: the first list has no tag to wait with", r.waits)
		}
	})
}

// The held lists follow each other on one connection, no faster than the floor when the list keeps changing.
func TestHeldListsUseOneConnection(t *testing.T) {
	r := newHeldRelay(t, false)
	var upkeep atomic.Int32
	pollMiner(t, r, func(m *miner) {
		m.epochUnknown = true
		m.prover = m.newProver(func(string, map[string]any) { upkeep.Add(1) })
	})
	waitFor(t, 15*time.Second, func() bool {
		held := false
		r.read(func() { held = len(r.lists) == 2 })
		return held
	})
	before := 0
	r.read(func() { before = len(r.lists) })
	started, turns := time.Now(), upkeep.Load()
	for i := 0; time.Since(started) < 2*time.Second; i++ {
		r.store(fmt.Sprintf("w%d__other", i), map[string]any{})
		time.Sleep(20 * time.Millisecond)
	}
	r.read(func() {
		if n, gap := len(r.lists)-before, shortest(r.lists[1:]); gap < pollFloor/2 || n < 2 || n > 9 {
			t.Errorf("%d lists in 2 s, the two closest %s apart", n, gap)
		}
		if len(r.dialled) != 1 {
			t.Errorf("the lists came by %d connections", len(r.dialled))
		}
	})
	if n := upkeep.Load() - turns; n > 1 {
		t.Errorf("the chain was looked at %d times in 2 s", n)
	}
}

func TestThePauseAfterATurn(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		listed   time.Duration // since the list was asked for, 0 for never
		held     bool
		err      error
		low, top time.Duration
	}{
		{"no list", 0, false, nil, pollEvery, pollEvery},
		{"answered at once", 100 * time.Millisecond, false, nil, 2900 * time.Millisecond, 2900 * time.Millisecond},
		{"after a long job", time.Minute, false, nil, 0, 0},
		{"held to the end", pollEvery, true, nil, 0, 0},
		{"told at once", 50 * time.Millisecond, true, nil, 200 * time.Millisecond, 200 * time.Millisecond},
		{"error", time.Minute, true, errors.New("no relay"), pollEvery, pollEvery + 2*time.Second},
	} {
		m := &miner{listHeld: tc.held}
		if tc.listed > 0 {
			m.listedAt = now.Add(-tc.listed)
		}
		least, most := time.Hour, time.Duration(0)
		for range 200 {
			p := m.pause(tc.err, now)
			least, most = min(least, p), max(most, p)
		}
		if least < tc.low || most > tc.top || tc.err != nil && most-least < time.Second {
			t.Errorf("%s: a pause from %s to %s, want %s to %s", tc.name, least, most, tc.low, tc.top)
		}
	}
}

// A stop does not wait for the end of a held list, and is no error of the relay.
func TestAStopEndsAHeldList(t *testing.T) {
	r := newHeldRelay(t, false)
	fakeCLI(t, "exit 1")
	m := &miner{id: "m1", relay: r.URL, dir: t.TempDir(), epochAt: time.Now(), done: map[string]bool{}}
	if err := m.passHeld(t.Context(), pollWait); err != nil || m.listHeld {
		t.Fatalf("first list: %v, held %v", err, m.listHeld)
	}
	ctx, stop := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, stop)
	m.listingNote = func(_ int, err error) { t.Errorf("the stop was noted as a reading: %v", err) }
	started := time.Now()
	if err := m.poll(ctx, func() {}, func() error { return m.passHeld(ctx, pollWait) }); err != nil || time.Since(started) > 2500*time.Millisecond {
		t.Fatalf("stopped after %s, %v", time.Since(started), err)
	}
}

// After an error the next list waits, and the miner takes up the held lists again.
func TestALostRelayIsAskedSlowly(t *testing.T) {
	r := newHeldRelay(t, false)
	r.refusing = true
	pollMiner(t, r)
	waitFor(t, 30*time.Second, func() bool {
		back := false
		r.read(func() {
			r.refusing = len(r.lists) < 1
			back = len(r.lists) == 3 && r.waits[2] != ""
		})
		return back
	})
	r.read(func() {
		if gap := r.lists[1].Sub(r.lists[0]); gap < pollEvery || gap > pollEvery+6*time.Second {
			t.Errorf("asked again %s after an error", gap)
		}
	})
}
