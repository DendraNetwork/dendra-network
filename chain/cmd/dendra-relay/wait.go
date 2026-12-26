package main

// Held requests. A reader that sends `Prefer: wait=N` (RFC 7240) is answered when what it waits for
// arrives, or after N seconds with the answer it gets today. Preference-Applied says that the relay
// did so; a reader that does not find it goes on at its own pace.
//
// The wait is a comfort, never a right: when there is no room the reader is answered at once.

import (
	"net/http"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// holdMargin is what must remain of the connection's write timeout after a wait, in seconds: a
// registry read before it, the answer after it.
const holdMargin = 5.0

// waiter is one held request.
type waiter struct {
	topic   string
	ip      string
	trusted bool          // carries the relay token
	wake    chan struct{} // holds one wake-up, so one that comes before the sleep is not lost
}

// waitBook is the table of the held requests, by what they wait for. Its lock is never held with
// the store's.
type waitBook struct {
	mu     sync.Mutex
	topics map[string]map[*waiter]bool
	open   map[string]int // waiters without the token, per address
	total  int
	token  int // waiters with the token
}

func newWaitBook() *waitBook {
	return &waitBook{topics: map[string]map[*waiter]bool{}, open: map[string]int{}}
}

// register takes a place, or answers nil when there is none. The two sorts of readers are counted
// apart for a topic too: the keys are public in /list, and strangers waiting on one must not take
// the places of the reader it was made for. Without the token, an address has one place per topic.
func (b *waitBook) register(topic, ip string, trusted bool) *waiter {
	b.mu.Lock()
	defer b.mu.Unlock()
	same := 0
	for w := range b.topics[topic] {
		if w.trusted != trusted {
			continue
		}
		if same++; !trusted && w.ip == ip {
			return nil
		}
	}
	if same >= live.WaitersPerKey || b.total >= live.MaxWaiters {
		return nil
	}
	if !trusted && (b.total-b.token >= live.MaxWaiters-live.ReservedWaiters || b.open[ip] >= live.WaitersPerAddress) {
		return nil
	}
	w := &waiter{topic: topic, ip: ip, trusted: trusted, wake: make(chan struct{}, 1)}
	if b.topics[topic] == nil {
		b.topics[topic] = map[*waiter]bool{}
	}
	b.topics[topic][w] = true
	b.total++
	if trusted {
		b.token++
	} else {
		b.open[ip]++
	}
	return w
}

func (b *waitBook) release(w *waiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.topics[w.topic], w)
	if len(b.topics[w.topic]) == 0 {
		delete(b.topics, w.topic)
	}
	b.total--
	if w.trusted {
		b.token--
	} else if b.open[w.ip]--; b.open[w.ip] == 0 {
		delete(b.open, w.ip)
	}
}

func (b *waitBook) wake(topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for w := range b.topics[topic] {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (b *waitBook) size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

// The topics: the queue of a miner, the answer to a request, the pieces of an answer.
func queueTopic(miner string) string { return "list/" + miner }
func answerTopic(key string) string  { return "res/" + key }
func piecesTopic(key string) string  { return "live/" + key }

// announce tells the readers a stored deposit is for. The caller holds no lock.
func (s *relay) announce(kind, key string) {
	s.live.forget(s.now())
	switch kind {
	case "req":
		s.waits.wake(queueTopic(minerNamedByKey(kind, key)))
	case "res":
		s.live.answered(key, s.now())
		s.waits.wake(answerTopic(key))
		s.waits.wake(piecesTopic(key))
	}
}

// wantedWait is the wait a request asks for, 0 for none. One that the server's own timeout would
// cut is not granted.
func (s *relay) wantedWait(r *http.Request) int {
	n := live.WaitSeconds(r.Header.Values(live.WaitHeader))
	if float64(n) > s.cfg.timeout-holdMargin {
		return 0
	}
	return n
}

// hold keeps a request until ready says yes, the time is over or the reader is gone. It answers
// false, at once, when there is no room. ready looks for the thing after the place is taken: in the
// other order, a deposit between the look and the sleep would wake nobody.
func (s *relay) hold(r *http.Request, topic string, seconds int, ready func() bool) bool {
	w := s.waits.register(topic, s.clientIP(r), s.carriesToken(r))
	if w == nil {
		return false
	}
	defer s.waits.release(w)
	over := time.NewTimer(time.Duration(seconds) * time.Second)
	defer over.Stop()
	for !ready() {
		select {
		case <-w.wake:
		case <-over.C:
			return true
		case <-r.Context().Done():
			return true
		}
	}
	return true
}

// knownMiner keeps the places for the queues of miners that exist. The registry copy is refreshed at
// its own pace, never once per request.
func (s *relay) knownMiner(miner string) bool {
	if s.registry == nil {
		return false
	}
	s.refreshRegistry(false)
	operator, _ := s.registry.operator(miner)
	return operator != ""
}

// answerQueue answers /list, held when the reader has the current list of one miner. A reader
// without a validator is answered at once and without the header, or it could ask in a loop.
func (s *relay) answerQueue(w http.ResponseWriter, r *http.Request, suffix string) {
	var body []byte
	var tag string
	validator := r.Header.Get("If-None-Match")
	changed := func() bool {
		body, tag = s.listCache.answer(s.store, suffix)
		return !etagMatches(validator, tag)
	}
	n := s.wantedWait(r)
	miner := minerNamedByKey("req", suffix)
	if validator == "" || miner == "" || suffix != "__"+miner {
		n = 0
	}
	held := changed() && n > 0
	if !held && n > 0 && s.knownMiner(miner) {
		held = s.hold(r, queueTopic(miner), n, changed)
		changed() // a deposit of the miner itself changes its list and wakes nobody
	}
	hdrs := append([]string{"ETag", tag, "Cache-Control", "no-cache"}, appliedWait(r, held)...)
	if suffix != "" {
		hdrs = append(hdrs, listSuffixHeader, suffix)
	}
	if etagMatches(validator, tag) {
		s.send(w, http.StatusNotModified, nil, hdrs...)
		return
	}
	s.send(w, http.StatusOK, body, hdrs...)
}

// answerObject answers a stored object. The answer to a request that is here is worth waiting for;
// for any other object the relay says at once that it is absent.
func (s *relay) answerObject(w http.ResponseWriter, r *http.Request, kind, key string) {
	data := s.get(kind, key)
	held := false
	if n := s.wantedWait(r); n > 0 && kind == "res" {
		stored := func() bool {
			data = s.get(kind, key)
			return data != nil
		}
		held = data != nil || s.get("req", key) != nil && s.hold(r, answerTopic(key), n, stored)
	}
	hdrs := appliedWait(r, held)
	if data == nil {
		s.send(w, http.StatusNotFound, []byte(`{"error":"not found"}`), hdrs...)
		return
	}
	s.send(w, http.StatusOK, data, hdrs...)
}

// appliedWait is the header that says a wait was granted.
func appliedWait(r *http.Request, held bool) []string {
	if !held {
		return nil
	}
	return []string{live.AppliedHeader, live.Wait(live.WaitSeconds(r.Header.Values(live.WaitHeader)))}
}
