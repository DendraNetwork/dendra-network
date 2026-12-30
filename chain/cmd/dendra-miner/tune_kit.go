package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/tune"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

const kitTuneBudget = 90 * time.Second

// off is the default: a first installation and every restart pay nothing for a comparison nobody asked for.
const tuningOff = "Engine defaults. Tuning is off. Write DENDRA_TUNING_APPLY=show in the .env of the card to compare settings at an idle start, or on to use the result as well, then run the installer again."
const tuningDeferred = "Engine defaults. Measurement deferred until startup outside the work draw with no pending jobs. Check tune after the next idle start."

func kitTuneStatus(d tuneDeps, asJSON bool) int {
	line := wire.Text(docBlock(readDocument(filepath.Join(d.root, status.DefaultPath), true), "settings")["tuning"])
	if line == "" {
		fmt.Fprintln(d.stderr, "No recent tuning report. Wait for the miner to start and run tune again.")
		return exitUnproven
	}
	if asJSON {
		b, _ := json.Marshal(object{"state": line})
		line = string(b)
	}
	fmt.Fprintln(d.stdout, line)
	return exitStopped
}

// runCLI holds the run lock and has not started registration, polling or presence.
func (m *miner) startKitTuning(ctx context.Context) string {
	d := realTuneDeps()
	if d.env["DENDRA_TUNING_APPLY"] == "off" {
		enginepkg.SetTuning(nil)
		return tuningOff
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	d.do = func(method, url string, b []byte, h map[string]string, wait time.Duration) ([]byte, int, error) {
		return wire.HTTPJSONContext(ctx, method, url, b, h, wait)
	}
	dial := func() (net.Conn, error) {
		return net.DialTimeout("unix", filepath.Join(workmodel.Directory, tuningSocket), time.Second)
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	idle := sync.OnceValue(func() bool {
		var ok bool
		release, ok = m.tuningWindow(ctx, tuningIdle)
		return ok
	})
	var v models.Verdict
	if d.env["DENDRA_TUNING_CARDS"] == "1" && m.model == m.engine.Model && d.env[tuneOffEnv] != "1" {
		// Avoid hashing weights on a routine update with no usable profile or idle window.
		if _, err := (tune.Store{Dir: tuneDir(d.env)}).Load(m.model); err != nil && !idle() {
			return tuningDeferred
		}
		c := &chaincli.Chain{ID: m.id, Node: m.chain.Node, ChainID: m.chain.ChainID}
		gate, model := m.serving.gate, m.model
		ready := make(chan models.Verdict, 1)
		go func() { ready <- gate.Verdict(c, models.RoleWork, model, model) }()
		select {
		case v = <-ready:
		case <-ctx.Done():
			return tuningDeferred
		case <-time.After(20 * time.Second):
			return "Engine defaults. Registry and weights checks exceeded 20 seconds. Check the node and disk before the next start."
		}
	}
	return kitTuning(ctx, d, dial, v, idle)
}

// The startup guard has already loaded the work model. Count only its own allocation
// and free memory, leaving room for the embedder and engine overhead.
func kitTuning(ctx context.Context, d tuneDeps, dial cardDial, v models.Verdict, idle func() bool) string {
	enginepkg.SetTuning(nil)
	skip := func(reason string) string {
		return "Engine defaults. " + reason + ". Check the card and the kit settings before the next start."
	}
	mode := d.env["DENDRA_TUNING_APPLY"]
	if d.env[tuneOffEnv] == "1" || (mode != "on" && mode != "show") || d.env["DENDRA_TUNING_CARDS"] != "1" {
		return skip(fmt.Sprintf("Read apply=%q, disabled=%q and cards=%q, expected on or show, no override and one card", mode, d.env[tuneOffEnv], d.env["DENDRA_TUNING_CARDS"]))
	}
	if !v.Serve || v.Role != models.RoleWork || v.ContextTokens == 0 || !wire.HashPattern.MatchString(v.ConfigHash) || !wire.HashPattern.MatchString(v.WeightsHash) || v.Why() != "" {
		return skip(fmt.Sprintf("Model %q needs a verified registry configuration, weights and spare memory. %s", workmodel.Display(v.Model), workmodel.Display(v.Why())))
	}
	card, err := readTuningCard(dial, d.env["DENDRA_GPU_UUID"])
	if err != nil {
		return skip("Expected a fresh reading from hw-reader: " + err.Error())
	}
	ram, ok := d.ramMB()
	image := d.env["DENDRA_TOOLS_IMAGE"]
	endpoint := strings.TrimRight(d.env["OLLAMA_ENDPOINT"], "/")
	if !ok || ram == 0 || d.cores <= 0 || image == "" || endpoint == "" {
		return skip("Incomplete machine identity, expected CPU count, memory, engine image and endpoint")
	}
	version, why := tuneVersion(d.do, endpoint)
	if why != "" {
		return skip(why)
	}
	machine := tune.Machine{Cores: d.cores, RAMMB: ram, Cards: []string{fmt.Sprintf("%s:%d", card.Fingerprint, card.Total)}, Engine: version, Model: v.Model, ContextTokens: int(v.ContextTokens), Build: strings.Join([]string{image, card.Driver, v.ConfigHash, v.WeightsHash}, "|")}
	runner := tune.OllamaRunner{Endpoint: endpoint, Model: v.Model, NumCtx: int(v.ContextTokens), Limit: 64, Timeout: 5 * time.Second, Do: d.do, CardOnly: true}
	loaded, err := runner.LoadedMB()
	if err != nil {
		return skip(err.Error())
	}
	if loaded > card.Total || card.Free+loaded > card.Total+1 {
		return skip(fmt.Sprintf("Read %d MiB loaded and %d free on a %d MiB card, expected consistent readings", loaded, card.Free, card.Total))
	}
	ceiling := min(card.Total, loaded+card.Free) - tuningReserve
	store := tune.Store{Dir: tuneDir(d.env)}
	p, err := store.Load(v.Model)
	_, why = tune.Check(p, machine, d.now())
	axes := tune.DefaultAxes(d.cores)
	if err != nil || why != "" {
		if !idle() {
			return tuningDeferred
		}
		out, why := measureKit(ctx, d, runner, axes, ceiling)
		if why != "" {
			return skip(why)
		}
		p = tune.NewProfile(machine, out, d.now())
		if err := store.Save(p); err != nil {
			return skip("Could not save the choice in " + store.Dir + ": " + err.Error())
		}
	}
	s, why := tune.Check(p, machine, d.now())
	if why != "" {
		return skip(why)
	}
	if p.ContextTokens != machine.ContextTokens || p.PeakMB == 0 || p.PeakMB > ceiling || s.NumGPU != nil || (!s.IsZero() && (!slices.Contains(axes.Threads, s.NumThread) || p.TunedRate < p.BaselineRate*1.03)) {
		return skip(fmt.Sprintf("Read %s at %.1f against %.1f tokens/s and %d MiB, expected a tested thread count, 3%% gain and at most %d MiB", s, p.TunedRate, p.BaselineRate, p.PeakMB, ceiling))
	}
	line := fmt.Sprintf("%s: %s, %.1f against %.1f tokens/s with defaults, %d MiB loaded. ", workmodel.Display(v.Model), s, p.TunedRate, p.BaselineRate, p.PeakMB)
	if mode != "on" || s.IsZero() {
		return line + "Engine defaults in use. DENDRA_TUNING_APPLY=" + mode + "."
	}
	enginepkg.SetTuning(&enginepkg.Tuning{Model: v.Model, ForContext: machine.ContextTokens, EngineVersion: version, NumThread: s.NumThread})
	return line + "Applied at startup."
}

// Keep a single deadline across generation and memory reads, including repeats.
// A failed load or incomplete search invalidates even a faster earlier trial.
func measureKit(ctx context.Context, d tuneDeps, runner tune.OllamaRunner, axes tune.Axes, ceiling uint64) (tune.Outcome, string) {
	const cleanup = 5 * time.Second
	until := d.now().Add(kitTuneBudget - cleanup)
	runner.Timeout = kitTuneBudget
	runner.Do = func(method, url string, b []byte, h map[string]string, wait time.Duration) ([]byte, int, error) {
		left := until.Sub(d.now())
		if left <= 0 || ctx.Err() != nil {
			return nil, 0, context.DeadlineExceeded
		}
		return d.do(method, url, b, h, min(wait, left))
	}
	out := tune.Tune(runner, axes, tune.Limits{MemoryMB: ceiling, Prompts: tune.DefaultPrompts[:2], TimeBudget: kitTuneBudget, Now: d.now, StopOnFailure: true})
	tuneTrials(d.stderr, out)
	// The engine keeps a runner for an hour. Release the last trial even in preview mode.
	expired := !d.now().Before(until)
	body, _ := json.Marshal(object{"model": runner.Model, "keep_alive": 0, "stream": false})
	raw, code, err := d.do("POST", runner.Endpoint+"/api/generate", body, nil, cleanup)
	reply, parseErr := wire.Parse(raw)
	if err != nil || code != 200 || parseErr != nil || reply["done"] != true {
		return out, fmt.Sprintf("The engine returned %d (%v), expected a completed unload of the trial model", code, err)
	}
	if expired || ctx.Err() != nil {
		return out, "The startup comparison stopped before all answers were checked within 90 seconds"
	}
	if out.Reason != "" {
		return out, out.Reason
	}
	if len(out.Trials) != 1+len(axes.Threads) || out.BaselineRate <= 0 {
		return out, "Incomplete comparison, expected the baseline and all thread counts"
	}
	return out, ""
}
