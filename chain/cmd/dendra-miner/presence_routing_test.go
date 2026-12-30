package main

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestPresenceReadsAndSendsThroughTheChosenNode(t *testing.T) {
	dir := t.TempDir()
	hash := strings.Repeat("a", 64)
	bin := filepath.Join(dir, "dendrad")
	calls := filepath.Join(dir, "calls")
	failure := filepath.Join(dir, "failure")
	sk := make([]byte, 32)
	vsk := ed25519.NewKeyFromSeed(make([]byte, 32))
	key, _ := ecdh.X25519().NewPrivateKey(sk)
	fake := fmt.Sprintf(`#!/bin/sh
echo "$*" >> '%s'
case "$1,$2,$3" in
query,jobs,get-miner) echo '{"miner":{"miner_id":"dm1bench","creator":"dendra1bench","operator":"dendra1bench","enc_pubkey":"%x","vrf_pubkey":"%x"}}' ;;
query,jobs,get-avail-challenge)
 if [ -f '%s' ]; then echo "RPC deadline exceeded" >&2; exit 1; fi
 echo '{"challenge":"bench-challenge","epoch":"7","avail_epoch_blocks":"10"}' ;;
query,jobs,params) echo '{"params":{"avail_deadline_blocks":"10"}}' ;;
status,*,*) echo '{"sync_info":{"latest_block_height":"77"}}' ;;
tx,jobs,prove-availability) echo '{"txhash":"%s"}' ;;
query,tx,*) echo '{"txhash":"%s","height":"78"}' ;;
*) exit 1 ;;
esac
`, calls, key.PublicKey().Bytes(), []byte(vsk[32:]), failure, hash, hash)
	if err := os.WriteFile(bin, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil); chaincli.Choose(nil) })
	const remote = "https://rpc.example"
	const local = "tcp://127.0.0.1:26657"
	for _, tc := range []struct {
		name, fetching, want string
		fail                 bool
	}{
		{"catching up", "true", remote, false},
		{"unresponsive", "", remote, false},
		{"synced", "false", local, false},
		{"challenge error", "true", remote, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			chaincli.Choose(&chaincli.NodeChoice{Local: local, Remote: remote, ChainID: "dendra-bench", Status: func(string) ([]byte, error) {
				if tc.fetching == "" {
					return nil, fmt.Errorf("offline")
				}
				return []byte(fmt.Sprintf(`{"node_info":{"network":"dendra-bench"},"sync_info":{"catching_up":%s,"latest_block_height":"77","latest_block_time":%q}}`, tc.fetching, now.UTC().Format(time.RFC3339Nano))), nil
			}})
			if tc.fail {
				if err := os.WriteFile(failure, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(calls, nil, 0600); err != nil {
				t.Fatal(err)
			}
			b := status.NewBoard()
			m := miner{id: "dm1bench", dir: t.TempDir(), vsk: vsk, sk: sk, address: "dendra1bench", chain: chain{Chain: chaincli.Chain{ID: "dm1bench", Node: remote, ChainID: "dendra-bench"}}}
			p := m.newProver(noteInto(b))
			p.Probe = func() presence.Reading { return presence.Reading{State: presence.Answered} }
			p.Prove = func([]byte, []byte) ([]byte, error) { return []byte{1}, nil }
			p.Pass(now, true, nil)
			d, err := b.Document(nil, now)
			if err != nil {
				t.Fatal(err)
			}
			state, err := wire.Parse(d.Blocks["presence"])
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if !strings.Contains(line+" ", "--node "+tc.want+" ") {
					t.Fatalf("chain command went elsewhere: %s", line)
				}
			}
			if tc.fail {
				if state["result"] != "skipped" || !strings.Contains(wire.Text(state["why"]), "RPC deadline exceeded") || strings.Contains(string(raw), "prove-availability") {
					t.Fatalf("challenge failure missing from status: %v, calls %s", state, raw)
				}
			} else if state["result"] != "proven" || !strings.Contains(string(raw), "tx jobs prove-availability") || !strings.Contains(string(raw), "query tx") {
				t.Fatalf("proof not included: %v, calls %s", state, raw)
			}
		})
	}
}

func TestPresenceRequiresCurrentRegistryKeys(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "dendrad")
	source := filepath.Join(dir, "record")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+source+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	m := miner{id: "dm1bench", address: "dendra1bench", sk: make([]byte, 32), vsk: ed25519.NewKeyFromSeed(make([]byte, 32))}
	m.chain.ID = m.id
	x, _ := ecdh.X25519().NewPrivateKey(m.sk)
	enc := hex.EncodeToString(x.PublicKey().Bytes())
	vrf := hex.EncodeToString(m.vsk[32:])
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{fmt.Sprintf(`{"miner":{"miner_id":"dm1bench","creator":"dendra1bench","operator":"dendra1bench","enc_pubkey":"%s","vrf_pubkey":"%s"}}`, enc, vrf), true},
		{"unavailable", false},
		{fmt.Sprintf(`{"miner":{"miner_id":"dm1bench","creator":"dendra1bench","operator":"other","enc_pubkey":"%s","vrf_pubkey":"%s"}}`, enc, vrf), false},
		{fmt.Sprintf(`{"miner":{"miner_id":"dm1bench","creator":"dendra1bench","operator":"dendra1bench","enc_pubkey":"%s","vrf_pubkey":"old"}}`, enc), false},
	} {
		if err := os.WriteFile(source, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		ok, why := m.presenceAllowed()
		if ok != tc.ok || (!ok && why == "") {
			t.Errorf("registry %s: allowed %t, %q", tc.body, ok, why)
		}
	}
}

func TestDaemonWaitsForUpgradeReading(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "dendrad")
	source := filepath.Join(dir, "upgrade")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+source+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	attempts := 0
	m := miner{prover: &presence.Prover{VSK: make([]byte, 64), Allowed: func() (bool, string) {
		attempts++
		return false, ""
	}}}
	m.epochTick()
	m.presence()
	if attempts != 0 {
		t.Fatal("daemon attempted presence with an unread upgrade")
	}
	if err := os.WriteFile(source, []byte(`{"height":"10"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.epochAt = time.Now().Add(-3 * time.Minute)
	m.epochTick()
	m.presence()
	if attempts != 1 || !m.epochApplied {
		t.Fatalf("recovered daemon: attempts %d, applied %t", attempts, m.epochApplied)
	}
}

func TestDaemonResumesLastEpochAfterRestart(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "dendrad")
	source := filepath.Join(dir, "upgrade")
	calls := filepath.Join(dir, "proofs")
	hash := strings.Repeat("a", 64)
	fake := fmt.Sprintf(`#!/bin/sh
case "$1,$2,$3" in
query,upgrade,applied) cat '%s' ;;
query,jobs,get-avail-challenge) echo '{"challenge":"bench-challenge","epoch":"7","avail_epoch_blocks":"10"}' ;;
query,jobs,params) echo '{"params":{"avail_deadline_blocks":"10"}}' ;;
status,*,*) echo '{"sync_info":{"latest_block_height":"77"}}' ;;
tx,jobs,prove-availability)
 if [ "$4" = --help ]; then
  printf 'Usage:\n  dendrad tx jobs prove-availability [flags]\nFlags:\n  --kit-version uint\n'
 else
  echo "$*" >> '%s'
  echo '{"txhash":"%s"}'
 fi ;;
query,tx,*) echo '{"txhash":"%s","height":"78"}' ;;
*) exit 1 ;;
esac
`, source, calls, hash, hash)
	if err := os.WriteFile(bin, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	newMiner := func() *miner {
		kit := uint64(9)
		m := &miner{kit: &kit, chain: chain{Chain: chaincli.Chain{ID: "dm1bench", Node: "https://rpc.invalid", ChainID: "dendra-test"}}}
		m.restoreEpoch(dir, "dendra-test")
		m.prover = &presence.Prover{
			ID: "dm1bench", Dir: t.TempDir(), VSK: make([]byte, 64), Chain: cliChain{&m.chain.Chain},
			Probe: func() presence.Reading { return presence.Reading{State: presence.Answered} },
			Prove: func([]byte, []byte) ([]byte, error) { return []byte{1}, nil },
		}
		return m
	}
	sent := func(want int) {
		t.Helper()
		b, err := os.ReadFile(calls)
		if want == 0 && os.IsNotExist(err) {
			return
		}
		if err != nil || strings.Count(string(b), "\n") != want || strings.Count(string(b), "--kit-version 9") != want {
			t.Fatalf("expected %d proofs with the kit version, got %q (%v)", want, b, err)
		}
	}
	m := newMiner()
	m.epochTick()
	m.presence()
	sent(0)
	if !m.epochUnknown || m.epochWait <= 0 {
		t.Fatal("an absent reading did not pause proofs and schedule a retry")
	}
	wait := m.epochWait
	m.epochAt = time.Now().Add(-wait)
	m.epochTick()
	if m.epochWait <= wait {
		t.Fatal("consecutive failures did not increase the retry wait")
	}
	if err := os.WriteFile(source, []byte(`{"height":"10"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.epochAt = time.Now().Add(-m.epochWait)
	m.epochTick()
	if m.epochUnknown || !m.epochApplied || m.epochWait != 0 {
		t.Fatal("the recovered RPC did not clear the pause and retry wait")
	}
	m.presence()
	sent(1)
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	m = newMiner()
	m.epochTick()
	m.presence()
	sent(2)
	other := &miner{}
	other.restoreEpoch(dir, "another-chain")
	other.epochTick()
	if !other.epochUnknown {
		t.Fatal("the saved epoch was used for another chain")
	}
}

func TestDaemonCommitWaitsForEpochBeforeDendrad(t *testing.T) {
	dir := t.TempDir()
	bin, calls := filepath.Join(dir, "dendrad"), filepath.Join(dir, "calls")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" >> '"+calls+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	ready := false
	c := &chaincli.Chain{ID: "dm1bench", ChainID: "dendra-test", CommitKit: func() ([]string, error) {
		if !ready {
			return nil, fmt.Errorf("jobs version unread")
		}
		return []string{"--kit-version", "9"}, nil
	}}
	_, err := c.Tx("create-commit", []string{"bench"}, nil)
	if err == nil {
		t.Fatal("an unread jobs version reached the signer")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("dendrad ran before the jobs version was read")
	}
	ready = true
	if _, err := c.Tx("create-commit", []string{"bench"}, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(calls); err != nil || !strings.Contains(string(b), "--kit-version 9") {
		t.Fatalf("the commit did not carry its kit version: %s (%v)", b, err)
	}
}

func TestPresenceFollowsWorkAdmission(t *testing.T) {
	attempts := 0
	m := miner{mainnetWork: true, model: "text-24gb", prover: &presence.Prover{VSK: make([]byte, 64), Allowed: func() (bool, string) {
		attempts++
		return false, ""
	}}}
	g := &fixedGate{v: models.Verdict{CardReason: "card memory is unread"}}
	m.serving.gate = g
	m.presence()
	if attempts != 0 {
		t.Fatal("presence attempted for refused work")
	}
	g.v = models.Verdict{Serve: true}
	m.presence()
	if attempts != 1 {
		t.Fatal("verified work lost presence")
	}
}

func TestDaemonRevalidatesEpoch(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "dendrad")
	fake := func(body string) {
		t.Helper()
		if err := os.WriteFile(bin, []byte(`#!/bin/sh
`+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fake(`echo '{"height":"10"}'`)
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	m := &miner{}
	m.restoreEpoch(dir, "dendra")
	m.epochTick()
	if !m.epochApplied {
		t.Fatal("first reading was lost")
	}
	fake(`exit 1`)
	m.epochConfirmedAt = time.Now().Add(-time.Hour)
	m.epochAt = m.epochConfirmedAt
	m.epochTick()
	if m.epochApplied || !m.epochUnknown {
		t.Fatal("the offline daemon kept an expired epoch")
	}
	m.restoreEpoch(dir, "dendra")
	if !m.epochApplied {
		t.Fatal("missing saved epoch before revalidation")
	}
	fake(`case "$3" in
 applied) echo '{}' ;;
 module-versions) echo '{"module_versions":[{"name":"jobs","version":"1"}]}' ;;
 *) exit 1 ;;
 esac`)
	m.epochAt = time.Now().Add(-time.Hour)
	m.epochTick()
	if m.epochApplied || m.epochUnknown {
		t.Fatal("fresh reading did not correct the saved epoch")
	}
	other := &miner{}
	other.restoreEpoch(dir, "dendra")
	if other.epochApplied {
		t.Fatal("restart revived the old epoch")
	}
}
