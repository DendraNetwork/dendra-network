package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	ct "github.com/cometbft/cometbft/rpc/core/types"
)

type outageNode struct {
	LocalNode
	info p2p.DefaultNodeInfo
}

func (n outageNode) Status(context.Context) (*ct.ResultStatus, error) {
	return &ct.ResultStatus{NodeInfo: n.info}, nil
}

func (n outageNode) NetInfo(context.Context) (*ct.ResultNetInfo, error) {
	return &ct.ResultNetInfo{}, nil
}

func TestRouterWithdrawalUpdatesLiveAnnouncement(t *testing.T) {
	const address = "192.0.2.1:28000"
	t.Setenv("DENDRA_EXTERNAL_ADDRESS", "")
	for _, state := range []string{"off", "failed", "removed", "expired"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			path, router := filepath.Join(dir, "status"), filepath.Join(dir, "router")
			t.Setenv("DENDRA_ROUTER_RESULT", router)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
				witness := ed25519.GenPrivKey()
				pin := fmt.Sprintf("https://127.0.0.1:0/mesh#%x", witness.PubKey().Bytes())
				node := outageNode{info: p2p.DefaultNodeInfo{DefaultNodeID: key.ID(), Network: "dendra"}}
				issued := start.Add(-time.Hour).Unix()
				if state == "expired" {
					issued = start.Add(-24*time.Hour + time.Minute).Unix()
				}
				o := Observation{ID: string(key.ID()), Chain: "dendra", At: issued, Address: address, Peers: map[string]bool{}}
				expires := issued + lifetime
				proof := signReply(witness, Reply{Request: o, Issued: issued, Expires: expires, Version: 1, State: Verified, Directory: []Entry{{o.ID, address, expires}}})
				if err := writeState(path+".announcement", map[string]signedReply{pin: proof}); err != nil {
					t.Fatal(err)
				}
				writeRouter := func(next string) {
					t.Helper()
					if err := writeState(router, map[string]any{"state": next, "external_address": address, "checked_at": time.Now().Unix()}); err != nil {
						t.Fatal(err)
					}
				}
				readStatus := func() map[string]any {
					t.Helper()
					raw, err := os.ReadFile(path)
					var status map[string]any
					if err != nil || json.Unmarshal(raw, &status) != nil {
						t.Fatalf("cannot read mesh status: %v", err)
					}
					return status
				}
				writeRouter("mapped")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go Run(ctx, node, key, []string{pin}, nil, path, 10, nil, "", func(msg string) { t.Error(msg) })
				synctest.Wait()
				if status := readStatus(); status["address"] != address {
					t.Fatalf("mapped announcement = %v", status)
				}
				want := "no current local address"
				switch state {
				case "expired":
					want = "saved announcement expired"
				case "removed":
					if err := os.Remove(router); err != nil {
						t.Fatal(err)
					}
				default:
					writeRouter(state)
				}
				time.Sleep(time.Minute + time.Second)
				synctest.Wait()
				if status := readStatus(); status["address"] != nil || status["announcement_status"] != want || status["checked_at"] != float64(start.Add(time.Minute).Unix()) {
					t.Errorf("after %s: address=%v, announcement_status=%v, want no address and %q", state, status["address"], status["announcement_status"], want)
				}
			})
		})
	}
}

func TestWitnessOutageKeepsAnnouncement(t *testing.T) {
	const address = "192.0.2.1:28000"
	t.Setenv("DENDRA_EXTERNAL_ADDRESS", address)
	path := filepath.Join(t.TempDir(), "status")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		node := outageNode{info: p2p.DefaultNodeInfo{DefaultNodeID: key.ID(), Network: "dendra", ListenAddr: address}}
		o := Observation{ID: string(key.ID()), Chain: "dendra", At: start.Unix(), Address: address, Peers: map[string]bool{}}
		var pins []string
		cache := map[string]signedReply{}
		for i := range 2 {
			w := ed25519.GenPrivKey()
			pin := fmt.Sprintf("https://127.0.0.1:0/mesh%d#%x", i, w.PubKey().Bytes())
			pins = append(pins, pin)
			expires := start.Unix() + lifetime
			cache[pin] = signReply(w, Reply{Request: o, Issued: start.Unix(), Expires: expires, Version: 1, State: Verified, Directory: []Entry{{o.ID, address, expires}}})
		}
		if err := writeState(path+".proofs", cache); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour+time.Second)
		defer cancel()
		Run(ctx, node, key, pins, nil, path, 10, nil, "", func(msg string) { t.Error(msg) })
		raw, err := os.ReadFile(path)
		var status Result
		if err != nil || json.Unmarshal(raw, &status) != nil || status.Checked < start.Add(time.Hour).Unix() || status.Inbound != "proof expired" || status.ProofExpires > status.Checked {
			t.Errorf("missing expired measurement at the end of the hour: %s", raw)
		}
		if status.Address != address {
			t.Errorf("live announcement at the end of the hour = %q, want %q", status.Address, address)
		}
		for _, pin := range pins {
			uri, _, _ := Endpoint(pin)
			if status.Witnesses[uri] != "witness unavailable" {
				t.Errorf("missing outage for %s", uri)
			}
		}
		if err := os.Remove(path + ".proofs"); err != nil {
			t.Fatal(err)
		}
		read := func(pins []string, id, chain, candidate string) string {
			return ConfirmedAddress(path, pins, id, chain, candidate, time.Now())
		}
		if got := read(pins, o.ID, o.Chain, address); got != address {
			t.Errorf("saved announcement %q, want %q", got, address)
		}
		for _, tc := range []struct {
			pins      []string
			id, chain string
		}{{nil, o.ID, o.Chain}, {pins[1:], o.ID, o.Chain}, {pins, "new-node", o.Chain}, {pins, o.ID, "other"}} {
			if got := read(tc.pins, tc.id, tc.chain, address); got != "" {
				t.Fatalf("restored address outside original trust scope: %s", got)
			}
		}

		// Editing the saved proof must also invalidate the previously selected endpoint.
		selected := cache[pins[0]]
		selected.Reply.Directory[0].Address = "192.0.2.2:28000"
		selected.Reply.Request.Address = selected.Reply.Directory[0].Address
		if err := writeState(path+".announcement", map[string]signedReply{pins[0]: selected}); err != nil {
			t.Fatal(err)
		}
		if got := read(pins, o.ID, o.Chain, selected.Reply.Request.Address); got != "" {
			t.Fatalf("restored an edited announcement: %s", got)
		}
	})
}

func TestFreshCallbacksRenewAnnouncement(t *testing.T) {
	const address = "192.0.2.1:28000"
	t.Setenv("DENDRA_EXTERNAL_ADDRESS", address)
	path := filepath.Join(t.TempDir(), "status")
	w := ed25519.GenPrivKey()
	var reading int
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		reading++
		switch reading {
		case 1, 16:
			var req request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			o := req.Observation
			expires := o.At + lifetime
			reply := Reply{Request: o, Version: 1, State: Verified, Issued: o.At, Expires: expires, Directory: []Entry{{o.ID, address, expires}}}
			json.NewEncoder(out).Encode(signReply(w, reply))
		default:
			http.Error(out, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	cert, err := Certificate(w)
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	base := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = base }()
	pin := fmt.Sprintf("%s/mesh#%x", server.URL, w.PubKey().Bytes())
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		node := outageNode{info: p2p.DefaultNodeInfo{DefaultNodeID: key.ID(), Network: "dendra"}}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
		defer cancel()
		Run(ctx, node, key, []string{pin}, nil, path, 10, nil, "", func(msg string) { t.Error(msg) })
		proof := readProofs(path + ".announcement")[pin].Reply
		if want := start.Add(15 * time.Minute).Unix(); proof.Issued != want {
			t.Fatalf("saved callback time %d, want the minute 15 callback at %d", proof.Issued, want)
		}
	})
}
