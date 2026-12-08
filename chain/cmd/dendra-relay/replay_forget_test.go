package main

// A deposit the store could not take: the guard recorded its digest, nothing was written. The same
// message of a res or a reveal must pass once the store takes deposits again.

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
)

// The two ways a store refuses a deposit, and how each ends.
var storeOutages = []struct {
	name          string
	code          int
	start, finish func(r *relay)
}{
	{"full", http.StatusInsufficientStorage,
		func(r *relay) { r.cfg.kindBudget = 1 }, func(r *relay) { r.cfg.kindBudget = 1 << 20 }},
	{"broken", http.StatusServiceUnavailable,
		func(r *relay) { r.disk.root += "-gone" }, func(r *relay) { r.disk.root = r.cfg.storeDir }},
}

func wantCode(t *testing.T, what string, want int, base, path string, body []byte, h map[string]string) {
	t.Helper()
	if code, data, _ := postBody(t, base, path, body, h); code != want {
		t.Fatalf("%s: %d %s, want %d", what, code, data, want)
	}
}

func TestDepositTheStoreRefusedCanBeSentAgain(t *testing.T) {
	for _, o := range storeOutages {
		for kind, key := range map[string]string{"res": "j1__" + heldMiner, "reveal": "j1__dm1juror__" + heldMiner} {
			t.Run(o.name+"/"+kind, func(t *testing.T) {
				k := newTestKey(t)
				r, base := heldRelay(t, k)
				body, path := []byte(`{"ct":"aa"}`), kind+"/"+key
				h := swHeaders(t, k, kind, key, body, heldMiner, 50)
				o.start(r)
				for i := 0; i < 2; i++ {
					wantCode(t, "during the outage", o.code, base, path, body, h)
				}
				o.finish(r)
				// The high-water stays where the refused deposit put it.
				late := swHeaders(t, k, kind, key, body, heldMiner, 49)
				if code, data, _ := postBody(t, base, path, body, late); code != http.StatusUnauthorized || whyOf(t, data) != reasonHeightRegression {
					t.Fatalf("a lower height: %d %s, want 401 %s", code, data, reasonHeightRegression)
				}
				wantCode(t, "after the outage", http.StatusOK, base, path, body, h)
				if got := r.get(kind, key); string(got) != string(body) {
					t.Fatalf("stored: %q", got)
				}
				// Accepted this time, so the digest is recorded again.
				r.store.kinds[kind].delete(key)
				wantReplayRefused(t, base, path, body, h)
			})
		}
	}
}

func TestReplaceableDepositStaysRecordedAfterAnOutage(t *testing.T) {
	// pub and attest are replaceable: an old message forgotten here could come back over a newer one.
	for _, o := range storeOutages {
		for _, kind := range []string{"pub", "attest"} {
			k := newTestKey(t)
			r, base := heldRelay(t, k)
			body := []byte(`{"pub":"aa"}`)
			h := swHeaders(t, k, kind, heldMiner, body, heldMiner, 0)
			o.start(r)
			wantCode(t, "during the outage", o.code, base, kind+"/"+heldMiner, body, h)
			o.finish(r)
			wantReplayRefused(t, base, kind+"/"+heldMiner, body, h)
		}
	}
}

func TestRequestStaysRecordedAfterAnOutage(t *testing.T) {
	for _, o := range storeOutages {
		payer := newTestKey(t)
		c37 := newC37Tables([]string{heldMiner})
		r, srv := accessRelay(t, "enforce", newFakeRegistry(map[string]string{heldMiner: payer.address}), "t0ken", func(r *relay) {
			r.cfg.requestPrice = 1000
			r.jobs = newFakeJobs(map[string]string{"jobPaid1": payer.address})
			r.jobDocReader, r.committeeReader = c37.readJob, c37.readCommittee
		})
		key, body := "jobPaid1__"+heldMiner, []byte(`{"ct":"p"}`)
		h := swHeaders(t, payer, "req", key, body, heldMiner, 1)
		o.start(r)
		wantCode(t, "during the outage", o.code, srv.URL, "req/"+key, body, h)
		o.finish(r)
		wantReplayRefused(t, srv.URL, "req/"+key, body, h)
	}
}

func TestConflictingDepositStaysRecorded(t *testing.T) {
	// A 409 is not an outage: the key holds another artifact.
	k := newTestKey(t)
	r, base := heldRelay(t, k)
	key := "j1__" + heldMiner
	first, second := []byte(`{"ct":"aa"}`), []byte(`{"ct":"bb"}`)
	wantCode(t, "the first", http.StatusOK, base, "res/"+key, first, swHeaders(t, k, "res", key, first, heldMiner, 0))
	h := swHeaders(t, k, "res", key, second, heldMiner, 0)
	wantCode(t, "the second", http.StatusConflict, base, "res/"+key, second, h)
	r.store.kinds["res"].delete(key)
	wantReplayRefused(t, base, "res/"+key, second, h)
}

func TestTokenDepositForgetsNoOneElsesDigest(t *testing.T) {
	// The digest of a stored deposit, replayed with the token during an outage: this request did not
	// record it, so it does not forget it.
	k := newTestKey(t)
	r, base := heldRelay(t, k)
	r.cfg.token = "t0ken"
	key, body := "j1__"+heldMiner, []byte(`{"ct":"aa"}`)
	h := swHeaders(t, k, "res", key, body, heldMiner, 0)
	wantCode(t, "the deposit", http.StatusOK, base, "res/"+key, body, h)
	r.store.kinds["res"].delete(key)
	storeOutages[1].start(r)
	wantCode(t, "with the token", http.StatusServiceUnavailable, base, "res/"+key, body, withHeader(h, "X-Dendra-Token", "t0ken"))
	storeOutages[1].finish(r)
	wantReplayRefused(t, base, "res/"+key, body, h)
}

func TestForgottenDigestKeepsItsNewAge(t *testing.T) {
	// Forgotten, then accepted again: the first acceptance must not age the second one out.
	now := 0.0
	a, err := newAntireplay(func() float64 { return now }, 600, 200)
	if err != nil {
		t.Fatal(err)
	}
	digest, other := sha256.Sum256([]byte("x")), sha256.Sum256([]byte("y"))
	accepted := func(d [32]byte) bool { return a.verify([]byte("key"), 0, d[:], nil).accepted }
	if !accepted(digest) || !accepted(other) {
		t.Fatal("two fresh digests")
	}
	a.forget(digest[:])
	if len(a.seen) != 1 || len(a.order) != 1 {
		t.Fatalf("one digest is left, not %d, %d of them in order", len(a.seen), len(a.order))
	}
	if accepted(other) {
		t.Fatal("another digest was forgotten with it")
	}
	now = 500
	if !accepted(digest) {
		t.Fatal("a forgotten digest is accepted again")
	}
	now = 700
	if accepted(digest) {
		t.Fatal("a replay reopened: the first acceptance aged the second one out")
	}
}

func TestConcurrentForget(t *testing.T) {
	a, err := newAntireplay(timeNowSeconds, 600, 200)
	if err != nil {
		t.Fatal(err)
	}
	together(8, func(i int) {
		for m := 0; m < 200; m++ {
			digest := sha256.Sum256(fmt.Appendf(nil, "%d/%d", i, m))
			a.verify([]byte("key"), 0, digest[:], nil)
			a.forget(digest[:])
		}
	})
	if len(a.seen) != 0 || len(a.order) != 0 {
		t.Fatalf("%d digests left, %d in order", len(a.seen), len(a.order))
	}
}
