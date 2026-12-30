package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/conn"
	bolt "go.etcd.io/bbolt"
)

func TestCallbackBindsIdentityNetworkAndEndpoint(t *testing.T) {
	key := ed25519.GenPrivKey()
	witness := ed25519.GenPrivKey()
	for _, tc := range []struct{ name, id, network, want string }{
		{"right peer", string(p2p.PubKeyToID(key.PubKey())), "dendra", Verified},
		{"wrong peer", strings.Repeat("a", 40), "dendra", "wrong ID"},
		{"wrong network", string(p2p.PubKeyToID(key.PubKey())), "other", "wrong network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, err := l.Accept()
				if err == nil {
					defer c.Close()
					exchange(c, key, tc.network)
				}
			}()
			got := callback(context.Background(), witness, l.Addr().String(), tc.id, "dendra")
			<-done
			if got != tc.want {
				t.Fatalf("callback = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCallbackOnlyToRequestSource(t *testing.T) {
	for _, tc := range []struct {
		source, endpoint string
		ok               bool
	}{
		{"8.8.8.8:50000", "8.8.8.8:26656", true},
		{"8.8.8.8:50000", "1.1.1.1:26656", false},
		{"127.0.0.1:50000", "127.0.0.1:26656", false},
		{"100.64.1.2:50000", "100.64.1.2:26656", false},
		{"8.8.8.8:50000", "8.8.8.8:22", false},
	} {
		_, err := callbackTarget(context.Background(), tc.source, tc.endpoint)
		if (err == nil) != tc.ok {
			t.Errorf("%s to %s: %v", tc.source, tc.endpoint, err)
		}
	}
}

func TestProofCannotBeReplayed(t *testing.T) {
	key := ed25519.GenPrivKey()
	now := time.Now().UTC().Truncate(time.Second)
	r := Observation{ID: strings.Repeat("a", 40), Address: "8.8.8.8:26656", Chain: "dendra", At: now.Unix(), Nonce: "one"}
	p := Reply{Request: r, State: Verified, Issued: now.Unix(), Expires: now.Add(3 * time.Minute).Unix()}
	signed := signReply(key, p)
	if !signed.valid(key.PubKey(), r, now) {
		t.Fatal("fresh proof refused")
	}
	if signed.valid(key.PubKey(), r, now.Add(4*time.Minute)) {
		t.Fatal("expired proof accepted")
	}
	changed := r
	changed.Nonce = "two"
	if signed.valid(key.PubKey(), changed, now) {
		t.Fatal("old nonce accepted")
	}
	signed.Reply.State = "wrong ID"
	if signed.valid(key.PubKey(), r, now) {
		t.Fatal("edited proof accepted")
	}
}

func TestMeshNeedsBothEnds(t *testing.T) {
	observations := map[string]Observation{}
	now := time.Now().Unix()
	for i, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		peers := map[string]bool{}
		for j, other := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
			if j != i {
				peers[other] = j > i
			}
		}
		observations[id] = Observation{ID: id, At: now, Peers: peers}
	}
	if n := confirmedEdges(observations, now); n != 45 {
		t.Fatalf("full mesh: %d", n)
	}
	for id, r := range observations {
		if id != "a" {
			r.Peers = map[string]bool{"a": false}
			observations[id] = r
		}
	}
	if n := confirmedEdges(observations, now); n != 9 {
		t.Fatalf("star: %d", n)
	}
	r := observations["a"]
	r.At -= 600
	observations["a"] = r
	if n := confirmedEdges(observations, now); n != 0 {
		t.Fatalf("expired hub: %d", n)
	}
}

func TestWitnessRefusesUnsignedRequest(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	r := httptest.NewRequest("POST", "/mesh", strings.NewReader("{}"))
	out := httptest.NewRecorder()
	w.ServeHTTP(out, r)
	if out.Code != 400 {
		t.Fatalf("received %d", out.Code)
	}
}

func TestFarmAdmissionAndCooldown(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	now := time.Now()
	for i := 0; i < 16; i++ {
		if !w.admit("192.0.2.1", fmt.Sprint(i), now) {
			t.Fatalf("farm node %d refused", i)
		}
	}
	if w.admit("192.0.2.1", "new", now) || w.admit("192.0.2.2", "0", now) {
		t.Fatal("cooldown bypassed")
	}
	if !w.admit("192.0.2.1", "0", now.Add(61*time.Second)) {
		t.Fatal("cooldown never ended")
	}
}
func TestPrivateAggregateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWitness("dendra", ed25519.GenPrivKey(), db)
	record := func(id string, at int64, peers map[string]bool) {
		_, err := w.record(Observation{ID: id, At: at, Peers: peers}, Verified, "192.0.2.1:26656", at)
		if err != nil {
			t.Fatal(err)
		}
	}
	record("access", 1000, map[string]bool{"kit": true})
	record("kit", 1001, map[string]bool{"access": false})
	read := func() map[string]int {
		data, err := os.ReadFile(path + ".summary.json")
		if err != nil {
			t.Fatal(err)
		}
		var stats map[string]int
		if err := json.Unmarshal(data, &stats); err != nil {
			t.Fatal(err)
		}
		return stats
	}
	if a := read(); a["edges"] != 1 || a["reporting"] != 2 {
		t.Fatal(a)
	}
	w = newWitness("dendra", w.key, db)
	record("kit", 1300, nil)
	if a := read(); a["expected"] != 2 || a["reporting"] != 1 || a["edges"] != 0 || a["isolated"] != 1 {
		t.Fatal(a)
	}
	record("kit", 100000, nil)
	if err := db.View(func(tx *bolt.Tx) error {
		if n := tx.Bucket([]byte("mesh-v1")).Stats().KeyN; n != 1 {
			return fmt.Errorf("expired private history retained: %d", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

}

func TestRouterCandidateExpires(t *testing.T) {
	f := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(f, []byte(`{"state":"direct","external_address":"198.51.100.2:28000","checked_at":1000}`), 0600); err != nil {
		t.Fatal(err)
	}
	if addr, ok := RouterAddress(f, time.Unix(1001, 0)); !ok || addr == "" {
		t.Fatal("fresh candidate missing")
	}
	if addr, _ := RouterAddress(f, time.Unix(1180, 0)); addr != "" {
		t.Fatal("expired candidate", addr)
	}
}

func TestObservationRequiresDirections(t *testing.T) {
	for _, doc := range []string{`{}`, `{"peers":null}`, `{"peers":{"some-peer":null}}`} {
		var o Observation
		if json.Unmarshal([]byte(doc), &o) == nil {
			t.Fatalf("unmeasured direction accepted: %s", doc)
		}
	}
	var empty Observation
	if err := json.Unmarshal([]byte(`{"peers":{}}`), &empty); err != nil {
		t.Fatal(err)
	}
}

func TestFarmLocalRouteRequiresVerifiedPeer(t *testing.T) {
	id := strings.Repeat("a", 40)
	routes, err := LocalRoutes(id + "@192.168.10.8:26658")
	if err != nil {
		t.Fatal(err)
	}
	o := Observation{ID: strings.Repeat("b", 40)}
	entry := Entry{ID: id, Address: "198.51.100.3:28000", Expires: 1100}
	next := missingPeers(o, []Entry{entry}, 1000, false, 10, routes)
	if len(next) != 1 || next[0] != id+"@192.168.10.8:26658" {
		t.Fatalf("unusable farm route: %v", next)
	}
	entry.Expires = 999
	if n := missingPeers(o, []Entry{entry}, 1000, false, 10, routes); len(n) > 0 {
		t.Fatal("expired farm route")
	}
	if _, err := LocalRoutes(id + "@127.0.0.1:20"); err == nil {
		t.Fatal("invalid local route accepted")
	}
}

func TestWitnessRequestUsesAdvertisedFamily(t *testing.T) {
	for address, want := range map[string]string{"198.51.100.5:26656": "tcp4", "[2606:4700::3]:26656": "tcp6", "peer.example:28000": "tcp"} {
		if actual := witnessFamily(address); actual != want {
			t.Fatalf("witness route %s: %s", address, actual)
		}
	}
}

// TestFullNodeHandshakeDeadlines runs against the fifth public node inside the isolated mesh bench.
func TestFullNodeHandshakeDeadlines(t *testing.T) {
	if os.Getenv("DENDRA_ISOLATED_HANDSHAKE_BENCH") != "1" {
		t.Skip("requires an isolated node at 198.51.100.15:26656 and DENDRA_ISOLATED_HANDSHAKE_BENCH=1")
	}
	for _, phase := range []string{"secret connection", "node info"} {
		t.Run(phase, func(t *testing.T) {
			raw, err := net.DialTimeout("tcp", "198.51.100.15:26656", 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if err = raw.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var session net.Conn = raw
			if phase == "node info" {
				session, err = conn.MakeSecretConnection(raw, ed25519.GenPrivKey())
				if err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			_, err = io.Copy(io.Discard, session)
			elapsed := time.Since(start)
			if (err != nil && !errors.Is(err, syscall.ECONNRESET)) || elapsed < 2500*time.Millisecond || elapsed > 5*time.Second {
				t.Fatalf("full node %s deadline %v: %v", phase, elapsed, err)
			}
			t.Logf("full node %s deadline %.2f seconds", phase, elapsed.Seconds())
		})
	}
}
