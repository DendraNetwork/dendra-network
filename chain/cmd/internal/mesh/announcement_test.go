package mesh

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
)

func TestSavedAnnouncementNeedsCurrentEndpoint(t *testing.T) {
	const address = "192.0.2.1:28000"
	start := time.Unix(1000, 0)
	key := ed25519.GenPrivKey()
	pin := fmt.Sprintf("https://w.example/mesh#%x", key.PubKey().Bytes())
	pins := []string{pin}
	o := Observation{ID: "node", Chain: "chain", At: start.Unix(), Address: address, Peers: map[string]bool{}}
	expires := start.Unix() + lifetime
	proof := signReply(key, Reply{Request: o, Issued: start.Unix(), Expires: expires, Version: 1, State: Verified, Directory: []Entry{{o.ID, address, expires}}})
	path := filepath.Join(t.TempDir(), "status")
	if err := writeState(path+".announcement", map[string]signedReply{pin: proof}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, candidate, want string
		age                   time.Duration
	}{
		{"same address", address, address, time.Hour},
		{"same mapped IPv4 address", "[::ffff:192.0.2.1]:28000", address, time.Hour},
		{"changed IP", "192.0.2.2:28000", "", time.Hour},
		{"changed port", "192.0.2.1:28001", "", time.Hour},
		{"empty address", "", "", time.Hour},
		{"last second", address, address, 24*time.Hour - time.Second},
		{"expired", address, "", 24 * time.Hour},
		{"thirty days", address, "", 30 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ConfirmedAddress(path, pins, o.ID, o.Chain, tc.candidate, start.Add(tc.age)); got != tc.want {
				t.Fatalf("saved announcement %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAnnouncementUsesLatestProof(t *testing.T) {
	const address = "192.0.2.1:28000"
	now := time.Unix(1000, 0)
	path := filepath.Join(t.TempDir(), "status")
	var pins []string
	cache := map[string]signedReply{}
	for i := range 2 {
		key := ed25519.GenPrivKey()
		pin := fmt.Sprintf("https://w%d.example/mesh#%x", i, key.PubKey().Bytes())
		issued := now.Unix() - 60 + int64(i)*30
		expires := issued + lifetime
		o := Observation{ID: "node", Chain: "chain", At: issued, Address: address, Peers: map[string]bool{}}
		cache[pin] = signReply(key, Reply{Request: o, Issued: issued, Expires: expires, Version: 1, State: Verified, Directory: []Entry{{o.ID, address, expires}}})
		pins = append(pins, pin)
	}
	want := now.Add(24*time.Hour - 30*time.Second).Unix()
	read := func() {
		t.Helper()
		got, err := confirmedAnnouncement(t.Context(), path, cache, pins, "node", "chain", address, now)
		if err != nil || got.address != address || got.until != want {
			t.Fatalf("announcement deadline %d, want latest proof deadline %d (error: %v)", got.until, want, err)
		}
	}
	read()
	delete(cache, pins[1])
	read()
}

func TestFailedCallbackWithdrawsSavedAnnouncement(t *testing.T) {
	const address = "192.0.2.1:28000"
	witness := ed25519.GenPrivKey()
	other := ed25519.GenPrivKey()
	pin := fmt.Sprintf("https://w.example/mesh#%x", witness.PubKey().Bytes())
	pins := []string{pin}
	start := time.Unix(1000, 0)
	path := filepath.Join(t.TempDir(), "status")
	o := Observation{ID: "node", Chain: "chain", At: start.Unix(), Address: address, Peers: map[string]bool{}}
	expires := start.Unix() + lifetime
	confirmed := signReply(witness, Reply{Request: o, Issued: start.Unix(), Expires: expires, Version: 1, State: Verified, Directory: []Entry{{o.ID, address, expires}}})
	if err := writeState(path+".announcement", map[string]signedReply{pin: confirmed}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, candidate, want string
		age                   time.Duration
		signer                ed25519.PrivKey
	}{
		{"newer failure", address, "", time.Minute, witness},
		{"older failure", address, address, -time.Minute, witness},
		{"different endpoint", "192.0.2.1:28001", address, time.Minute, witness},
		{"unknown signer", address, address, time.Minute, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issued := start.Add(tc.age).Unix()
			probe := Observation{ID: o.ID, Chain: o.Chain, At: issued, Address: tc.candidate, Peers: map[string]bool{}}
			failure := signReply(tc.signer, Reply{Request: probe, Issued: issued, Expires: issued + lifetime, Version: 1, State: "outbound only"})
			got, err := confirmedAnnouncement(t.Context(), path, map[string]signedReply{pin: failure}, pins, o.ID, o.Chain, address, start.Add(time.Hour))
			if err != nil || got.address != tc.want {
				t.Fatalf("after failed callback: address %q, want %q (error: %v)", got.address, tc.want, err)
			}
			if tc.want == "" && got.status != "last callback did not confirm the address" {
				t.Fatalf("after failed callback: status %q", got.status)
			}
		})
	}
}

func TestAnnounceOnlyConfirmedEndpoint(t *testing.T) {
	key := ed25519.GenPrivKey()
	pin := fmt.Sprintf("https://w.example/mesh#%x", key.PubKey().Bytes())
	candidate := "node.example:28000"
	const ip = "192.0.2.1:28000"
	now := time.Unix(1000, 0)
	o := Observation{ID: "node", Chain: "chain", At: 1000, Address: candidate, Peers: map[string]bool{}}
	p := Reply{Request: o, Issued: 1000, Expires: 1180, Version: 1, State: Verified, Directory: []Entry{{"node", ip, 1180}}}
	for _, tc := range []struct {
		name   string
		change func(*Reply)
		want   string
	}{
		{"current", func(*Reply) {}, ip},
		{"node", func(r *Reply) { r.Request.ID = "another" }, ""},
		{"chain", func(r *Reply) { r.Request.Chain = "other" }, ""},
		{"candidate", func(r *Reply) { r.Request.Address = "new.example:28000" }, ""},
		{"state", func(r *Reply) { r.State = "address not confirmed" }, ""},
		{"expiry", func(r *Reply) { r.Expires = 1000 }, ""},
		{"port", func(r *Reply) { r.Directory = []Entry{{"node", "192.0.2.1:27000", 1180}} }, ""},
		{"entry", func(r *Reply) { r.Directory = nil }, ""},
		{"identity in address", func(r *Reply) { r.Directory = []Entry{{"node", "[2001:4860:1:2:211:22ff:fe33:4455]:28000", 1180}} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := p
			tc.change(&r)
			if got := signReply(key, r).confirmedEndpoint(pin, o.ID, o.Chain, candidate, now); got != tc.want {
				t.Fatalf("announced %q want %q", got, tc.want)
			}
			if signReply(ed25519.GenPrivKey(), r).confirmedEndpoint(pin, o.ID, o.Chain, candidate, now) != "" {
				t.Fatal("untrusted proof announced")
			}
		})
	}
}
