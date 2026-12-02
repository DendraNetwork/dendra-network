package main

// Translated from test_relay_concurrency.py: two guards that only hold under concurrency — atomic
// write-once, and the silent socket — plus the third case, that a 409 is a delivery. All three run
// the shipped code paths, never a restatement of them.

import (
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestConcurrencyWriteOnceRace(t *testing.T) {
	// test_relay_concurrency.py case 1: two concurrent deposits of different bytes on one fresh
	// key: exactly one is accepted, the other is a conflict, and RAM and disk hold the same
	// artifact after the race.
	r := newTestRelay(t, nil)
	results := make([]string, 2)
	var gate, done sync.WaitGroup
	gate.Add(1)
	done.Add(2)
	deposit := func(i int, payload []byte) {
		gate.Wait()
		err := r.put("res", "jobX__minerY", payload)
		if err == nil {
			results[i] = "ok"
		} else {
			var conflict conflictErr
			if asErr(err, &conflict) {
				results[i] = "conflict"
			} else {
				results[i] = "error"
			}
		}
		done.Done()
	}
	go deposit(0, []byte(`{"a":1}`))
	go deposit(1, []byte(`{"b":2}`))
	gate.Done()
	done.Wait()
	ok, conflict := 0, 0
	for _, res := range results {
		switch res {
		case "ok":
			ok++
		case "conflict":
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("the race produced %v, want 1 ok + 1 conflict", results)
	}
	// What is in RAM must be what is on disk: a partial overwrite would separate the two.
	ram := r.get("res", "jobX__minerY")
	restarted := newTestRelay(t, func(c *config) { c.storeDir = r.cfg.storeDir })
	disk := restarted.get("res", "jobX__minerY")
	if ram == nil || string(ram) != string(disk) {
		t.Fatalf("RAM=%q disk=%q: the race split them apart", ram, disk)
	}
	// Re-depositing the same bytes stays accepted: a lost ok must not freeze the job it completes.
	if err := r.put("res", "jobX__minerY", ram); err != nil {
		t.Fatalf("a re-deposit of identical bytes was refused: %v", err)
	}
}

func TestConcurrencySilentSocketDropped(t *testing.T) {
	// test_relay_concurrency.py case 2: a connection that sends nothing is dropped, not held, and
	// the timeout value falls back to the default on a zero or an unreadable value.
	r := newTestRelay(t, func(c *config) { c.timeout = 2 })
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: r,
		ReadTimeout: time.Duration(r.cfg.timeout * float64(time.Second))}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	buf := make([]byte, 1)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, rerr := conn.Read(buf)
	conn.Close()
	elapsed := time.Since(start)
	if rerr == nil {
		t.Fatalf("the silent socket received data")
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Fatalf("the silent socket is still held after %s", elapsed)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("the silent socket took %s to drop", elapsed)
	}
	// The three answers on the value: unreadable and zero fall back to the default.
	for raw, want := range map[string]float64{"": 30.0, "0": 30.0, "-5": 30.0, "abc": 30.0, "7.5": 7.5} {
		if got := readTimeout(raw); got != want {
			t.Fatalf("DENDRA_RELAY_TIMEOUT=%q -> %v, want %v", raw, got, want)
		}
	}
}

func TestConcurrencyConflictIsADelivery(t *testing.T) {
	// test_relay_concurrency.py case 3, over HTTP: every seal draws a fresh ephemeral key, so a
	// retry of a reveal deposit comes back 409, and reading it as a failure would make a worker
	// report fewer deliveries than there are readable reveals. The status is a delivery: the first
	// ok, the re-seal a conflict with the artifact intact, the identical bytes an ok again.
	r := newTestRelay(t, nil)
	srv := testServer(t, r)
	first := []byte(`{"ct":"aaaa"}`)
	resealed := []byte(`{"ct":"bbbb"}`)
	code, _, _ := postBody(t, srv.URL, "reveal/jobZ__jurorA", first, nil)
	if code != http.StatusOK {
		t.Fatalf("the first deposit: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "reveal/jobZ__jurorA", resealed, nil)
	if code != http.StatusConflict {
		t.Fatalf("the re-sealed deposit: %d, want 409", code)
	}
	code, _, _ = postBody(t, srv.URL, "reveal/jobZ__jurorA", first, nil)
	if code != http.StatusOK {
		t.Fatalf("the identical bytes: %d, want 200, nothing destroyed", code)
	}
	if got := r.get("reveal", "jobZ__jurorA"); string(got) != string(first) {
		t.Fatalf("the stored artifact changed: %q", got)
	}
}
