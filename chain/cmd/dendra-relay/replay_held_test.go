package main

// The exact replay of a deposit the relay still holds. A miner signs its deposits at height 0, so a
// restart, or an answer lost on the way back, sends the very message the guard has already seen.

import (
	"net/http"
	"strings"
	"testing"
)

const heldMiner = "dm1abc"

// heldRelay is an enforcing relay without a token, where k operates heldMiner.
func heldRelay(t *testing.T, k testKey) (*relay, string) {
	t.Helper()
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	r.registry = newFakeRegistry(map[string]string{heldMiner: k.address})
	return r, testServer(t, r).URL
}

// wantReplayRefused sends one deposit and expects the 401 of the replay guard.
func wantReplayRefused(t *testing.T, base, path string, body []byte, h map[string]string) {
	t.Helper()
	if code, data, _ := postBody(t, base, path, body, h); code != http.StatusUnauthorized || whyOf(t, data) != reasonReplay {
		t.Fatalf("%s: %d %s, want 401 %s", path, code, data, reasonReplay)
	}
}

func TestReplayOfHeldDepositIsAccepted(t *testing.T) {
	for _, c := range []struct{ kind, key string }{
		{"pub", heldMiner},
		{"res", "j1__" + heldMiner},
		{"reveal", "j1__dm1juror__" + heldMiner},
		{"reveal", "markerlist__e4__" + heldMiner},
	} {
		t.Run(c.kind+"/"+c.key, func(t *testing.T) {
			k := newTestKey(t)
			r, base := heldRelay(t, k)
			body := []byte(`{"kit_version":7,"pub":"aa"}`)
			h := swHeaders(t, k, c.kind, c.key, body, heldMiner, 0)
			now := 1000.0
			r.now = func() float64 { return now }
			if code, data, _ := postBody(t, base, c.kind+"/"+c.key, body, h); code != http.StatusOK {
				t.Fatalf("the first deposit: %d %s", code, data)
			}
			version, at := r.store.version, r.store.kinds[c.kind].entries[c.key].ts
			now = 2000
			for i := 0; i < 2; i++ {
				code, data, _ := postBody(t, base, c.kind+"/"+c.key, body, h)
				if code != http.StatusOK || !strings.Contains(string(data), `"held":true`) {
					t.Fatalf("the same deposit again: %d %s, want 200 and held", code, data)
				}
			}
			if r.store.version != version || r.store.kinds[c.kind].entries[c.key].ts != at {
				t.Fatal("the replay rewrote what the relay already held")
			}
			st := r.signStatsSnapshot()
			if st.signedOK != 3 || st.attributed != 3 || st.unattributed != 0 || len(r.signRefusalsSnapshot()) != 0 {
				t.Fatalf("counters of three accepted deposits: %+v %v", st, r.signRefusalsSnapshot())
			}
		})
	}
}

func TestReplayOfOtherBytesStaysRefused(t *testing.T) {
	k := newTestKey(t)
	r, base := heldRelay(t, k)
	first, second := []byte(`{"pub":"aa"}`), []byte(`{"pub":"bb"}`)
	old := swHeaders(t, k, "pub", heldMiner, first, heldMiner, 0)
	for _, c := range []struct {
		body []byte
		h    map[string]string
	}{{first, old}, {second, swHeaders(t, k, "pub", heldMiner, second, heldMiner, 0)}} {
		if code, data, _ := postBody(t, base, "pub/"+heldMiner, c.body, c.h); code != http.StatusOK {
			t.Fatalf("the rotation: %d %s", code, data)
		}
	}
	wantReplayRefused(t, base, "pub/"+heldMiner, first, old)
	if got := r.get("pub", heldMiner); string(got) != string(second) {
		t.Fatalf("the replay brought the old key back: %s", got)
	}
}

func TestReplayOfAnAbsentKeyStaysRefused(t *testing.T) {
	// The empty body is the trap: an absent key must not read as a key holding nothing.
	for _, body := range [][]byte{[]byte(`{"pub":"aa"}`), {}} {
		k := newTestKey(t)
		r, base := heldRelay(t, k)
		h := swHeaders(t, k, "pub", heldMiner, body, heldMiner, 0)
		if code, data, _ := postBody(t, base, "pub/"+heldMiner, body, h); code != http.StatusOK {
			t.Fatalf("the first deposit: %d %s", code, data)
		}
		r.store.kinds["pub"].delete(heldMiner)
		wantReplayRefused(t, base, "pub/"+heldMiner, body, h)
	}
}

func TestHeldBytesExcuseNoOtherRefusal(t *testing.T) {
	k, stranger := newTestKey(t), newTestKey(t)
	r, base := heldRelay(t, k)
	body := []byte(`{"pub":"aa"}`)
	h := swHeaders(t, k, "pub", heldMiner, body, heldMiner, 0)
	if code, data, _ := postBody(t, base, "pub/"+heldMiner, body, h); code != http.StatusOK {
		t.Fatalf("the first deposit: %d %s", code, data)
	}
	expect := func(name, want string, headers map[string]string) {
		t.Helper()
		if code, data, _ := postBody(t, base, "pub/"+heldMiner, body, headers); code != http.StatusUnauthorized || whyOf(t, data) != want {
			t.Fatalf("%s: %d %s, want 401 %s", name, code, data, want)
		}
	}
	// The same message has the same digest whoever signs it.
	expect("another key", reasonForeignKey, swHeaders(t, stranger, "pub", heldMiner, body, heldMiner, 0))
	expect("a signature of another sequence", reasonInvalidSignature, withHeader(h, headerSeq, "161"))
	r.cfg.kit.floor = 7
	r.cfg.kit.deadlineTS = 1
	expect("a kit under the floor", reasonStaleKit, h)
	r.cfg.kit.floor = 0
	r.registry = newFakeRegistry(map[string]string{heldMiner: stranger.address})
	expect("a miner that changed operator", reasonForeignKey, h)
}

func TestReplayOfAttestStaysRefused(t *testing.T) {
	// The kinds outside the list keep the refusal; req has its own case, exact_replay.
	k := newTestKey(t)
	_, base := heldRelay(t, k)
	body := []byte(`{"sha256":"aa"}`)
	h := swHeaders(t, k, "attest", heldMiner, body, heldMiner, 0)
	if code, data, _ := postBody(t, base, "attest/"+heldMiner, body, h); code != http.StatusOK {
		t.Fatalf("the first deposit: %d %s", code, data)
	}
	wantReplayRefused(t, base, "attest/"+heldMiner, body, h)
}
