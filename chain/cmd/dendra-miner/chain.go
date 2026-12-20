package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The daemon and the judge keep their own names for the shared primitives; the bodies live in
// internal/wire and internal/chaincli since step 0 of G73.
type object = wire.Object

func parse(b []byte) (object, error)                 { return wire.Parse(b) }
func obj(v any) object                               { return wire.Obj(v) }
func text(v any) string                              { return wire.Text(v) }
func uintValue(v any) (uint64, bool)                 { return wire.UintValue(v) }
func zeroUint(d object, field string) (uint64, bool) { return wire.ZeroUint(d, field) }
func pythonInt(v any) (int, error)                   { return wire.PythonInt(v) }

var hashPattern = wire.HashPattern

// chain is one identity's view of the chain; the judge adds its reads as methods.
type chain struct{ chaincli.Chain }

func command(input string, args ...string) (string, string, error) {
	return chaincli.Command(input, args...)
}
func (c *chain) nodeFlags() []string                 { return c.NodeFlags() }
func (c *chain) keyFlags() []string                  { return c.KeyFlags() }
func (c *chain) input() string                       { return c.Input() }
func (c *chain) read(args ...string) (object, error) { return c.Read(args...) }
func (c *chain) tx(sub string, pos []string, flags []string) (string, error) {
	return c.Tx(sub, pos, flags)
}
func (c *chain) txRetry(sub string, pos, flags []string, retry func(string) bool) (string, error) {
	return c.TxRetry(sub, pos, flags, retry)
}
func transaction(out string) (object, uint64, bool) { return chaincli.Transaction(out) }
func (c *chain) fate(out string) (uint64, bool)     { return c.Fate(out) }
func (c *chain) matches(key, expected string) bool  { return c.Matches(key, expected) }
func (c *chain) status() object                     { return c.Status() }

func (m *miner) restoreEpoch(stateDir, chainID string) {
	m.epochCache = presence.EpochCache{Path: filepath.Join(stateDir, "chain-epoch.json"), ChainID: chainID}
	version, at := m.epochCache.Read(time.Now())
	m.epochApplied, m.epochConfirmedAt = version == 15, at
}

func (m *miner) epochTick() {
	now := time.Now()
	period := presence.EpochProbeEvery
	if m.epochWait > 0 {
		period = m.epochWait
	}
	if m.epochApplied && !presence.EpochFresh(m.epochConfirmedAt, now) {
		m.epochApplied, m.epochUnknown = false, true
	}
	if !m.epochAt.IsZero() && !now.Before(m.epochAt) && now.Sub(m.epochAt) < period {
		return
	}
	read, why, _ := presence.ReadEpoch(presence.Reader(cliChain{&m.chain.Chain}))
	m.epochAt = time.Now()
	if read == presence.EpochUnknown {
		m.epochUnknown = !m.epochApplied
		m.epochWait = min(max(3*time.Second, 2*m.epochWait), presence.EpochRetryEvery)
		fmt.Fprintf(os.Stderr, "[daemon] Consensus epoch could not be read (%s). Retrying in %s.\n", why, m.epochWait)
		return
	}
	m.epochWait = 0
	m.epochUnknown = false
	m.epochApplied, m.epochConfirmedAt = read == presence.EpochApplied, m.epochAt
	version := uint64(14)
	if m.epochApplied {
		version = 15
	}
	if err := m.epochCache.Write(version, m.epochConfirmedAt); err != nil {
		fmt.Fprintln(os.Stderr, "[daemon] Could not save the consensus epoch:", err)
	}
}

func (m *miner) proofFlags() []string {
	if !m.epochApplied || m.kit == nil || *m.kit == 0 {
		return nil
	}
	if m.kitCLI == nil {
		o, e, err := command("", "tx", "jobs", "prove-availability", "--help")
		if err != nil {
			return nil
		}
		lines := strings.Split(o+"\n"+e, "\n")
		usage, own, flag := false, false, false
		for _, ln := range lines {
			ln = strings.TrimSpace(ln)
			if ln == "Usage:" {
				usage = true
				continue
			}
			if usage && ln != "" {
				own = ln == "dendrad tx jobs prove-availability" || strings.HasPrefix(ln, "dendrad tx jobs prove-availability ")
				usage = false
			}
			if len(strings.Fields(ln)) > 0 && strings.Fields(ln)[0] == "--kit-version" {
				flag = true
			}
		}
		if !strings.Contains(o+e, "Usage:") {
			return nil
		}
		value := own && flag
		m.kitCLI = &value
	}
	if !*m.kitCLI {
		return nil
	}
	return []string{"--kit-version", strconv.FormatUint(*m.kit, 10)}
}
