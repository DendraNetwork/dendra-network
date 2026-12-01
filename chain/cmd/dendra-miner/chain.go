package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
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
func (c *chain) nodeFlags() []string                             { return c.NodeFlags() }
func (c *chain) keyFlags() []string                              { return c.KeyFlags() }
func (c *chain) input() string                                   { return c.Input() }
func (c *chain) read(args ...string) (object, error)             { return c.Read(args...) }
func (c *chain) query(sub string, pos ...string) (object, error) { return c.Query(sub, pos...) }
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

func (m *miner) epochTick() {
	now := time.Now()
	period := 600 * time.Second
	if m.epochUnknown {
		period = 120 * time.Second
	}
	if !m.epochAt.IsZero() && now.Sub(m.epochAt) < period {
		return
	}
	m.epochAt = now
	m.epochUnknown = true
	d, err := m.chain.read("query", "upgrade", "applied", "--output", "json", "--", "epoch-15-jurors-are-judges")
	if err != nil {
		return
	}
	for k := range d {
		if k != "height" {
			return
		}
	}
	h, ok := zeroUint(d, "height")
	if !ok {
		return
	}
	applied := h > 0
	if !applied {
		v, err := m.chain.read("query", "upgrade", "module-versions", "--output", "json", "--", "jobs")
		if err != nil {
			return
		}
		found := false
		list, _ := v["module_versions"].([]any)
		for _, row := range list {
			r := obj(row)
			if text(r["name"]) == "jobs" {
				n, ok := zeroUint(r, "version")
				if !ok {
					return
				}
				applied = n >= 2
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	m.epochApplied = applied
	m.epochUnknown = false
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
