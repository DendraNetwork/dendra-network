package mesh

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	bolt "go.etcd.io/bbolt"
)

func TestSourceAdmissionBudgets(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	now := time.Unix(1000, 0)
	for i := 0; i < 16; i++ {
		w.admit("2001:4860:1:2::1", fmt.Sprint(i), now)
	}
	if w.admit("2001:4860:1:2::2", "extra", now) {
		t.Error("one IPv6 prefix received two budgets")
	}
	if !w.admit("2001:4860:1:3::1", "other", now) {
		t.Error("independent prefix refused")
	}
	for i := 0; i < 16; i++ {
		w.admit("192.0.2.1", fmt.Sprintf("v4-%d", i), now)
	}
	if !w.admit("192.0.2.2", "neighbor", now) {
		t.Error("independent IPv4 address refused")
	}
}

func TestFullCooldownAdmitsFreshSource(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	now := time.Unix(1000, 0)
	for i := 0; i < 4096; i++ {
		w.last[fmt.Sprint(i)] = now
		w.sources[fmt.Sprintf("fixture-%d", i)] = []time.Time{now}
	}
	w.sources["fixture-0"] = []time.Time{now.Add(-time.Second)}
	w.last["0"] = now.Add(-time.Second)
	if !w.admit("192.0.2.1", "new", now) {
		t.Fatal("full cooldown refused new source")
	}
	if _, ok := w.last["0"]; ok || len(w.last) != 4096 {
		t.Fatal("oldest cooldown retained")
	}
	if _, ok := w.sources["fixture-0"]; ok || len(w.sources) != cooldownCapacity {
		t.Fatal("oldest source window retained")
	}
}

func TestVerifiedReportSlots(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	put := func(id, target, state string, at int64) {
		t.Helper()
		_, err := w.record(Observation{ID: id, At: at}, state, target, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	put("failed", "", "address not confirmed", 1000)
	if len(w.reports) != 0 {
		t.Error("unsuccessful callback occupied a slot")
	}
	for i := 0; i < 9; i++ {
		put(fmt.Sprint(i), fmt.Sprintf("[2001:4860:1:2::%x]:30000", i+1), Verified, 1000+int64(i))
	}
	if _, ok := w.directory["0"]; ok || len(w.directory) != 8 {
		t.Error("source retained more than eight slots or evicted a newer report")
	}
	put("8", "", "address not confirmed", 1010)
	if _, ok := w.reports["8"]; ok {
		t.Error("failed recheck retained a report")
	}
}

func TestFullDirectoryEvictsOldest(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	for i := 0; i <= MaxPeers; i++ {
		id := fmt.Sprint(i)
		at := int64(1000 + i)
		_, err := w.record(Observation{ID: id, At: at}, Verified, fmt.Sprintf("192.0.2.%d:30000", i+1), at)
		if err != nil {
			t.Fatal("new source refused at capacity", err)
		}
	}
	if _, ok := w.directory["0"]; ok || len(w.reports) != MaxPeers {
		t.Fatal("global report eviction failed")
	}
}

func TestDirectoryReservesOutbound(t *testing.T) {
	entries := []Entry{}
	for i := 1; i <= 12; i++ {
		entries = append(entries, Entry{fmt.Sprintf("%040x", i), "192.0.2.1:30000", 1100})
	}
	o := Observation{ID: fmt.Sprintf("%040x", 0), Peers: map[string]bool{}}
	for _, tc := range []struct{ limit, out, want int }{{50, 0, 4}, {3, 0, 1}, {1, 0, 0}, {10, 3, 1}, {10, 4, 0}} {
		o.Peers = map[string]bool{"inbound": false}
		for i := 0; i < tc.out; i++ {
			o.Peers[fmt.Sprint(i)] = true
		}
		if got := len(missingPeers(o, entries, 1000, true, tc.limit, nil)); got != tc.want {
			t.Errorf("outbound budget %d/%d: got %d want %d", tc.out, tc.limit, got, tc.want)
		}
	}
}

func TestObservedIdentityRetention(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "history"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWitness("dendra", ed25519.GenPrivKey(), db)
	put := func(id string, at int64) {
		t.Helper()
		_, err := w.record(Observation{ID: id, At: at}, Verified, "192.0.2.1:30000", at)
		if err != nil {
			t.Fatal(err)
		}
	}
	// The previous schema stored an undated byte for every identity.
	if err := db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte("observed-ids"))
		if err != nil {
			return err
		}
		return b.Put([]byte("legacy"), []byte{1})
	}); err != nil {
		t.Fatal(err)
	}
	put("0", 900)
	if err := db.View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("observed-ids")).Get([]byte("legacy")) != nil {
			return fmt.Errorf("undated legacy identity retained")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= MaxPeers; i++ {
		put(fmt.Sprint(i), int64(1000+i*2))
	}
	check := func(want int) {
		t.Helper()
		err := db.View(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte("observed-ids"))
			if got := b.Stats().KeyN; got != want || b.Get([]byte("0")) != nil {
				return fmt.Errorf("observed identity retention: got %d want %d", got, want)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	check(MaxPeers)
	put("current", 100000)
	check(1)
}

func TestPublicEndpointExcludesHardwareIdentifier(t *testing.T) {
	if PublicIP(netip.MustParseAddr("2001:4860:1:2:211:22ff:fe33:4455")) {
		t.Fatal("hardware identifier accepted")
	}
}

// An unconfirmed node still receives a signed directory so that it can dial out.
func TestUnconfirmedObservationGetsDirectory(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	now := time.Now()
	_, err := w.record(Observation{ID: "existing", At: now.Unix()}, Verified, "192.0.2.2:30000", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.GenPrivKey()
	o := Observation{ID: string(p2p.PubKeyToID(key.PubKey())), Chain: "dendra", Address: "", At: now.Unix(), Nonce: "0123456789abcdef0123456789abcdef", Peers: map[string]bool{}}
	sig, err := key.Sign(message("observation", o))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(request{o, key.PubKey().Bytes(), sig})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/mesh", bytes.NewReader(body))
	req.RemoteAddr = "[2001:4860:1:2::1]:40000"
	out := httptest.NewRecorder()
	w.ServeHTTP(out, req)
	var reply signedReply
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &reply) != nil || !reply.valid(w.key.PubKey(), o, now) || reply.Reply.State == Verified || len(reply.Reply.Directory) != 1 || len(w.reports) != 1 {
		t.Fatal("unconfirmed observation did not receive the existing directory without occupying a slot")
	}
}
