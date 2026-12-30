package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

// presence runs the daemon's proof after the upgrade reading is available.
func (m *miner) presence() {
	if m.prover == nil {
		m.prover = m.newProver(nil)
	}
	if m.mainnetWork {
		ok := m.serves()
		if m.cardNote != nil {
			if why := m.serving.verdict.CardReason; why != "" {
				m.cardNote(why)
			} else {
				m.cardNote(m.serving.verdict.CardNotice)
			}
		}
		if !ok {
			if m.prover.Note != nil {
				m.prover.Note("presence", map[string]any{"at": time.Now().Unix(), "result": "not attempted", "why": m.serving.verdict.Why()})
			}
			return
		}
	}
	if m.epochUnknown {
		if m.prover.Note != nil {
			m.prover.Note("presence", map[string]any{"at": time.Now().Unix(), "result": "not attempted", "why": "the chain upgrade could not be read"})
		}
		return
	}
	m.prover.Pass(time.Now(), false, m.proofFlags)
}

// Only a successful reading of the same source clears its outage.
func noteOutage(since *time.Time, err error, now time.Time) {
	if err == nil {
		*since = time.Time{}
	} else if since.IsZero() {
		*since = now
	}
}

func (m *miner) newProver(note func(string, map[string]any)) *presence.Prover {
	gen := presence.Generator{Endpoint: m.engine.Endpoint, Model: m.engine.Model, Context: func() int { return m.engine.NumCtx }}
	var generate interface {
		Generate(string, int, time.Duration) (any, error)
	} = gen
	if m.engine.Name == "mock" {
		generate = mockGenerator{m}
	}
	probe := presence.Serving(func() presence.Reading {
		return presence.ProbeGeneration(generate, presence.Bound(func(s string) { fmt.Println(s) }), time.Now)
	}, m.engine.Embedding)
	return &presence.Prover{ID: m.id, Dir: m.dir, VSK: m.vsk, Chain: cliChain{&m.chain.Chain},
		Probe: probe,
		Prove: vrfProve,
		Note:  note,
		Hold: func() string {
			if m.drain() {
				return "draining"
			}
			if m.mainnetWork {
				if !m.queueDown.IsZero() && time.Since(m.queueDown) >= status.RelayOutageDelay {
					return "The relay queue has been unreadable for at least two minutes. Check the relay connection. Presence resumes after a successful poll."
				}
				if !m.journalDown.IsZero() && time.Since(m.journalDown) >= status.RelayOutageDelay {
					return "The commitment journal has been unreadable for at least two minutes. Check the data volume and file permissions. Presence resumes after a successful read."
				}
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

func vrfProve(sk, alpha []byte) ([]byte, error) { return vrf.Prove(sk, alpha) }

func (m *miner) presenceAllowed() (bool, string) {
	if m.mainnetWork {
		if why := m.workPlacement(); why != "" {
			return false, why
		}
	}
	gate := proofGate(&m.chain.Chain, m.address, m.sk, m.vsk)
	return gate.Allowed()
}

func proofGate(c *chaincli.Chain, operator string, sk, vsk []byte) *presence.Gate {
	g := &presence.Gate{Operator: operator, Read: func() identity.Registration { return identity.Registry(c, c.ID) }}
	if key, err := ecdh.X25519().NewPrivateKey(sk); err == nil {
		g.Local = hex.EncodeToString(key.PublicKey().Bytes())
	}
	if len(vsk) == ed25519.PrivateKeySize {
		key := ed25519.NewKeyFromSeed(vsk[:ed25519.SeedSize])
		defer clear(key)
		if bytes.Equal(key, vsk) {
			g.VRF = hex.EncodeToString(key[ed25519.SeedSize:])
		}
	}
	return g
}

type cliChain struct{ c *chaincli.Chain }

func (c cliChain) Run(args ...string) presence.Answer { return runAnswer(args...) }
func (c cliChain) NodeFlags() []string                { return c.c.NodeFlags() }
func (c cliChain) Tx(sub string, pos, flags []string) (string, error) {
	return c.c.Tx(sub, pos, flags)
}
func (c cliChain) Fate(out string) (uint64, bool) { return c.c.Fate(out) }

// runAnswer runs one CLI call and keeps its exit code apart.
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
