package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
)

func TestWitnessConcurrentSources(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	const honest = "192.0.2.200"
	entered, release := make(chan struct{}), make(chan struct{})
	honestKey := ed25519.GenPrivKey()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		c, err := listener.Accept()
		if err == nil {
			defer c.Close()
			exchange(c, honestKey, "dendra")
		}
	}()
	w.verify = func(ctx context.Context, key crypto.PrivKey, target, id, chain string) string {
		if target == net.JoinHostPort(honest, "28000") {
			return callback(ctx, key, listener.Addr().String(), id, chain)
		}
		entered <- struct{}{}
		<-release
		return Verified
	}
	type result struct {
		*httptest.ResponseRecorder
		observation Observation
	}
	post := func(host string) <-chan result {
		t.Helper()
		key := ed25519.GenPrivKey()
		if host == honest {
			key = honestKey
		}
		address := net.JoinHostPort(host, "28000")
		o := Observation{ID: string(p2p.PubKeyToID(key.PubKey())), Chain: "dendra", At: time.Now().Unix(), Address: address, Nonce: strings.Repeat("a", 32), Peers: map[string]bool{}}
		sig, err := key.Sign(message("observation", o))
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(request{o, key.PubKey().Bytes(), sig})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/mesh", bytes.NewReader(body))
		r.RemoteAddr = net.JoinHostPort(host, "50000")
		done := make(chan result, 1)
		go func() {
			out := httptest.NewRecorder()
			w.ServeHTTP(out, r)
			done <- result{out, o}
		}()
		return done
	}
	var held []<-chan result
	defer func() {
		close(release)
		for _, done := range held {
			<-done
		}
		if len(w.active) != 0 {
			t.Errorf("callback slots still occupied after completion: %d", len(w.active))
		}
	}()
	for round := 1; round <= 2; round++ {
		for group := 1; group <= 12; group++ {
			host := fmt.Sprintf("192.0.2.%d", group)
			if group%2 == 0 {
				host = fmt.Sprintf("2001:4860:%x::%x", group, round)
			}
			done := post(host)
			select {
			case <-entered:
				held = append(held, done)
			case r := <-done:
				if round == 1 || r.Code != 429 {
					t.Fatalf("group %d round %d: HTTP %d", group, round, r.Code)
				}
			}
		}
	}
	reply := <-post(honest)
	var proof signedReply
	if reply.Code != 200 || json.Unmarshal(reply.Body.Bytes(), &proof) != nil || !proof.valid(w.key.PubKey(), reply.observation, time.Now()) || proof.confirmedEndpoint(fmt.Sprintf("https://w.example/mesh#%x", w.key.PubKey().Bytes()), reply.observation.ID, "dendra", reply.observation.Address, time.Now()) != reply.observation.Address {
		t.Errorf("honest proof under occupancy: HTTP %d", reply.Code)
	}
	if len(held) != 12 {
		t.Errorf("occupied callbacks %d, want one per group", len(held))
	}
	// A refused concurrent request still counts towards the source's rate window.
	w.mu.Lock()
	count := len(w.sources["192.0.2.1"])
	w.mu.Unlock()
	if count != 2 {
		t.Errorf("source rate window count %d, want 2", count)
	}
}

func TestWitnessSlotCapacity(t *testing.T) {
	w := newWitness("dendra", ed25519.GenPrivKey(), nil)
	for i := range 16 {
		if !w.reserve(fmt.Sprint(i)) {
			t.Fatalf("slot %d unavailable", i)
		}
	}
	if w.reserve("next") {
		t.Fatal("global slot ceiling exceeded")
	}
	w.release("0")
	if !w.reserve("next") {
		t.Fatal("released slot unavailable")
	}
}
