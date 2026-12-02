package main

import (
	"crypto/ecdh"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

// availabilityWindow is presence.Window on the daemon's unsigned readings.
func availabilityWindow(epoch, blocks, deadline, height uint64, deadlineKnown, heightKnown bool) (string, *uint64) {
	var dl, h *int64
	if deadlineKnown {
		v := int64(deadline)
		dl = &v
	}
	if heightKnown {
		v := int64(height)
		h = &v
	}
	state, next := presence.Window(int64(epoch), int64(blocks), dl, h)
	if next == nil {
		return state, nil
	}
	n := uint64(*next)
	return state, &n
}

// presence is the daemon's presence turn, delegated to internal/presence since step 4 of G73. The daemon
// keeps two decisions of its own, which the equivalence bench's sabotages name: whether a recorded proof is
// on this chain (recordIncluded) and the kit flags of the proof (chain.go::proofFlags).
func (m *miner) presence() {
	if m.prover == nil {
		m.prover = m.newProver()
	}
	m.prover.Pass(time.Now(), false, m.proofFlags)
}

func (m *miner) newProver() *presence.Prover {
	gen := presence.Generator{Endpoint: m.engine.Endpoint, Model: m.engine.Model, Context: func() int { return m.engine.NumCtx }}
	var generate interface {
		Generate(string, int, time.Duration) (any, error)
	} = gen
	if m.engine.Name == "mock" {
		generate = mockGenerator{m}
	}
	rec := &presence.Recorder{Probe: presence.Serving(func() presence.Reading {
		return presence.ProbeGeneration(generate, presence.Bound(func(s string) { fmt.Println(s) }), time.Now)
	}, m.engine.Embedding)}
	return &presence.Prover{ID: m.id, Dir: m.dir, VSK: m.vsk, Chain: cliChain{&m.chain.Chain}, Probe: rec.Run, Prove: vrfProve,
		Included: m.recordIncluded,
		Hold: func() string {
			if m.drain() {
				return "draining"
			}
			return ""
		},
		Allowed: m.presenceAllowed,
		Log:     func(s string) { fmt.Println(s) }}
}

type mockGenerator struct{ m *miner }

func (g mockGenerator) Generate(prompt string, limit int, bound time.Duration) (any, error) {
	out, _, _, err := g.m.engine.Generate(prompt, limit, bound)
	return out, err
}

// vrfProve is x/jobs/vrf.Prove on the raw key bytes the miner holds.
func vrfProve(sk, alpha []byte) ([]byte, error) { return vrf.Prove(sk, alpha) }

// presenceAllowed reads the registry: a miner the chain does not record proves nothing, a failed read never
// invents a missing key, and an encryption key that differs from the anchored one stops the proof.
func (m *miner) presenceAllowed() (bool, string) {
	reg, err := m.chain.query("get-miner", m.id)
	if err != nil {
		return true, ""
	}
	if reg["absent"] == true {
		return false, ""
	}
	if rec := obj(reg["miner"]); rec != nil {
		key, _ := ecdh.X25519().NewPrivateKey(m.sk)
		anchored := text(rec["enc_pubkey"])
		if anchored != "" && anchored != hex.EncodeToString(key.PublicKey().Bytes()) {
			return false, "the encryption key differs from the anchored one"
		}
	}
	return true, ""
}

// recordIncluded is miner.py::_tx_on_chain for a recorded proof: true only for an accepted inclusion.
func (m *miner) recordIncluded(hash string) bool {
	if !hashPattern.MatchString(hash) {
		return false
	}
	tx, err := m.chain.read("query", "tx", hash, "--output", "json")
	h, ok := zeroUint(tx, "height")
	code, codeOK := zeroUint(tx, "code")
	return err == nil && ok && h > 0 && codeOK && code == 0 && strings.EqualFold(text(tx["txhash"]), hash)
}

// cliChain is presence.Chain over the chain CLI of the identity.
type cliChain struct{ c *chaincli.Chain }

func (c cliChain) Run(args ...string) presence.Answer { return runAnswer(args...) }
func (c cliChain) NodeFlags() []string                { return c.c.NodeFlags() }
func (c cliChain) Tx(sub string, pos, flags []string) (string, error) {
	return c.c.Tx(sub, pos, flags)
}
func (c cliChain) Fate(out string) (uint64, bool) { return c.c.Fate(out) }

// runAnswer runs one CLI call and keeps its exit code apart (miner.py::run_rc).
func runAnswer(args ...string) presence.Answer {
	out, stderr, err := command("", args...)
	a := presence.Answer{Out: out, Err: stderr, Ran: true}
	if err != nil {
		code, ran := exitCode(err)
		a.Code, a.Ran = code, ran
	}
	return a
}

// exitCode is the exit code of a CLI call that ran to one, or false for one that did not start or end.
func exitCode(err error) (int, bool) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
}
