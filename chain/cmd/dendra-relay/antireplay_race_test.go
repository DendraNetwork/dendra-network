package main

// The replay guard under concurrent deposits: every HTTP request reaches it in its own goroutine.
// Run with -race; TestConcurrentReplayGuardAcceptsOnce also fails without the detector.

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"sync"
	"testing"
)

// together runs n calls at once and waits for them.
func together(n int, call func(i int)) {
	var gate, done sync.WaitGroup
	gate.Add(1)
	for i := 0; i < n; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			gate.Wait()
			call(i)
		}()
	}
	gate.Done()
	done.Wait()
}

func TestConcurrentSignedDeposits(t *testing.T) {
	const n = 24
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	r.registry = newFakeRegistry(map[string]string{"dm1abc": k.address})
	srv := testServer(t, r)
	body := []byte(`{"ct":"aa"}`)
	keys, headers, codes := make([]string, n), make([]map[string]string, n), make([]int, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("j%d__dm1abc", i)
		headers[i] = swHeaders(t, k, "res", keys[i], body, "dm1abc", 0)
	}
	together(n, func(i int) {
		codes[i], _, _ = callReq(t, srv.URL, http.MethodPost, "res/"+keys[i], body, headers[i])
	})
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("deposit %d: %d, want 200", i, code)
		}
	}
	if len(r.antireplay.seen) != n || len(r.antireplay.order) != n || r.antireplay.acceptedDegraded != n {
		t.Fatalf("%d deposits left %d digests, %d in order, %d accepted", n,
			len(r.antireplay.seen), len(r.antireplay.order), r.antireplay.acceptedDegraded)
	}
}

func TestConcurrentReplayGuardAcceptsOnce(t *testing.T) {
	// Eight copies of each message, beside readers of the summary: one acceptance per message, every
	// other copy refused and counted.
	const messages, copies = 400, 8
	a, err := newAntireplay(timeNowSeconds, 600, 200)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	accepted := make([]int, messages)
	together(copies+2, func(i int) {
		for m := 0; m < messages; m++ {
			if i >= copies {
				a.summary()
				continue
			}
			digest := sha256.Sum256(fmt.Appendf(nil, "message %d", m))
			if a.verify([]byte("key"), 0, digest[:], nil).accepted {
				mu.Lock()
				accepted[m]++
				mu.Unlock()
			}
		}
	})
	for m, n := range accepted {
		if n != 1 {
			t.Errorf("message %d accepted %d times", m, n)
		}
	}
	if got := a.refusals[reasonReplay]; got != messages*(copies-1) {
		t.Errorf("%d replays counted, want %d", got, messages*(copies-1))
	}
}
