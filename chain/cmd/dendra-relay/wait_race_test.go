package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// depositNow is one deposit through the handler, on the goroutine of the caller.
func depositNow(r *relay, path string, body []byte) int {
	req := httptest.NewRequest(http.MethodPost, "/"+path, bytes.NewReader(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	req.Header.Set("X-Dendra-Token", r.cfg.token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// The deposit lands right after the relay looked and found nothing, which is the one moment a
// waiter that registers too late would sleep through.
func TestADepositBetweenTheLookAndTheSleepIsNotLost(t *testing.T) {
	r := newTestRelay(t, nil)
	looks := 0
	look := func() bool {
		there := r.get("res", "j1__dm1a") != nil
		if looks++; looks == 1 {
			if code := depositNow(r, "res/j1__dm1a", []byte(`{"ct":"a"}`)); code != http.StatusOK {
				t.Errorf("deposit: %d", code)
			}
		}
		return there
	}
	begin := time.Now()
	req := httptest.NewRequest(http.MethodGet, "/res/j1__dm1a", nil)
	if !r.hold(req, answerTopic("j1__dm1a"), 5, look) || time.Since(begin) > time.Second {
		t.Fatalf("answered after %s and %d looks", time.Since(begin), looks)
	}
}

func TestPlacesOfTheWaiters(t *testing.T) {
	b := newWaitBook()
	var taken []*waiter
	take := func(topic, ip string, trusted bool) bool {
		w := b.register(topic, ip, trusted)
		if w != nil {
			taken = append(taken, w)
		}
		return w != nil
	}
	// One address, then one topic.
	for i := 0; i < live.WaitersPerAddress; i++ {
		if !take("a"+strconv.Itoa(i), "192.0.2.1", false) {
			t.Fatalf("waiter %d of one address has no place", i+1)
		}
	}
	if take("more", "192.0.2.1", false) {
		t.Error("an address holds more than its share")
	}
	for i := 0; i < live.WaitersPerKey; i++ {
		if !take("one", "198.51.100."+strconv.Itoa(i), false) {
			t.Fatalf("waiter %d of one topic has no place", i+1)
		}
	}
	if take("one", "198.51.100.99", false) {
		t.Error("a topic holds more than its share")
	}
	// Strangers on a topic do not take the place of the holder of the token.
	if !take("one", "192.0.2.1", true) {
		t.Error("the token finds no place on a topic strangers filled")
	}
	// The whole table: the open places, then the reserved ones, whatever their address.
	for i := 0; b.total-b.token < live.MaxWaiters-live.ReservedWaiters; i++ {
		if !take("b"+strconv.Itoa(i), "10.1."+strconv.Itoa(i/50)+".1", false) {
			t.Fatalf("no place at %d waiters", b.total)
		}
	}
	if take("last", "203.0.113.9", false) {
		t.Error("the reserved places were given away")
	}
	for i := 0; b.token < live.ReservedWaiters; i++ {
		if !take("c"+strconv.Itoa(i), "192.0.2.1", true) {
			t.Fatalf("the token finds no place at %d waiters", b.total)
		}
	}
	if b.total != live.MaxWaiters || take("past", "192.0.2.1", true) || take("past", "203.0.113.8", false) {
		t.Errorf("waiter %d has a place", b.total+1)
	}
	for _, w := range taken {
		b.release(w)
	}
	if b.total != 0 || b.token != 0 || len(b.open) != 0 || len(b.topics) != 0 {
		t.Errorf("left behind: %+v", b)
	}
}

// Past the last place a reader is answered at once, as today, and is not told it was held.
func TestTheReaderAfterTheLastPlaceIsAnsweredAtOnce(t *testing.T) {
	r, srv := waitServer(t, nil)
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	for i := 0; r.waits.size() < live.MaxWaiters; i++ {
		if r.waits.register("x"+strconv.Itoa(i), "10.0."+strconv.Itoa(i/60)+".1", i >= live.MaxWaiters-live.ReservedWaiters) == nil {
			t.Fatalf("no place at %d", i)
		}
	}
	for _, headers := range []map[string]string{{"Prefer": "wait=10"}, {"Prefer": "wait=10", "X-Dendra-Token": waitToken}} {
		got := ask(srv.URL, "res/j1__dm1a", headers)
		if got.code != http.StatusNotFound || got.took > time.Second || got.head.Get("Preference-Applied") != "" {
			t.Errorf("%d after %s, %v", got.code, got.took, got.head)
		}
	}
}

// A wake-up that had to wait for the table of the waiters must not keep the store closed meanwhile.
func TestAWakeUpIsNeverMadeUnderTheStoreLock(t *testing.T) {
	r := newTestRelay(t, nil)
	r.waits.mu.Lock()
	done := make(chan int, 1)
	go func() { done <- depositNow(r, "req/j1__dm1a", []byte(`{}`)) }()
	observeBeforeWake(t, r, "j1__dm1a", done, nil)
	if code := <-done; code != http.StatusOK {
		t.Errorf("deposit: %d", code)
	}
}

// The caller holds waits.mu. A 500 ms start can outlast the old 300 ms
// sample. Use the same registration guard as the held-reader tests.
func observeBeforeWake(t *testing.T, r *relay, key string, done <-chan int, inspect func()) {
	t.Helper()
	defer r.waits.mu.Unlock()
	// A free mutex before the writer starts proves nothing. Observe the
	// committed request under that mutex while wake-up is still blocked.
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case code := <-done:
			t.Fatalf("the deposit woke nobody: %d", code)
		default:
		}
		if r.store.mu.TryLock() {
			_, stored := r.store.kinds["req"].get(key)
			r.store.mu.Unlock()
			if stored {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("cannot read the deposited request while wake-up is blocked")
		}
		time.Sleep(time.Millisecond)
	}
	if inspect != nil {
		inspect()
	}
}
