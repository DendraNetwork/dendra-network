package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	setExpectedServices = "DENDRA_ALERT_EXPECTED_SERVICES"
	setReceiptFile      = "DENDRA_ALERT_RECEIPT_FILE"
	setWitnessFile      = "DENDRA_ALERT_WITNESS_FILE"
	setTolerance        = "DENDRA_ALERT_INTERVAL_TOLERANCE_PCT"
	witnessTimeout      = 10 * time.Minute
)

// Publish only the time of a completed pass. The witness needs no access to the
// host state, its alerts, or its webhook. A rename also works for directory mounts.
func (a *app) writeWatchReceipt() error {
	path := a.cfg.receiptFile
	f, err := os.CreateTemp(filepath.Dir(path), ".last-pass-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := fmt.Fprintln(f, a.now().Unix())
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (a *app) checkWatchReceipt(ctx context.Context, st *alertState) checkResult {
	last := st.Blocks
	node := a.checkBlocks(ctx, st)
	data, err := os.ReadFile(a.cfg.witnessFile)
	if err == nil {
		at, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		age := a.now().Sub(time.Unix(at, 0))
		if err == nil && age >= 0 && age < witnessTimeout {
			return checkResult{Note: "host pass received within ten minutes"}
		}
	}
	network := "network height is unknown"
	if node.Err == nil {
		switch {
		case !last.Seen:
			network = "first network height observed"
		case node.fig.height > last.Height && !node.fig.catchingUp && !node.fig.blockTime.IsZero() &&
			!node.fig.blockTime.After(a.now()) && a.now().Sub(node.fig.blockTime) < witnessTimeout:
			network = "network height is advancing"
		case node.fig.height == last.Height:
			network = "network height is unchanged"
		default:
			network = "network progress is unconfirmed"
		}
	}
	return checkResult{Findings: []finding{{Key: "watch-silent", Fingerprint: network,
		Text: "No current host watch receipt. The independent RPC reading says: " + network + ".",
		Read: "Check the host timer, its last service run and the private receipt path."}}}
}

type emissionParams struct {
	Params struct {
		Model       string `json:"model"`
		EpochBlocks uint64 `json:"epoch_blocks,string"`
	} `json:"params"`
}

// The mainnet pays at multiples of the governed epoch length. Even a payout
// with zero coins emits emission_presence_epoch. Read the local node's block
// results inside the container because the public RPC gate excludes that method.
func (a *app) checkEpochPayout(ctx context.Context, blocks checkResult) checkResult {
	if blocks.Err != nil {
		return checkResult{Err: blocks.Err}
	}
	var params emissionParams
	if err := a.getJSON(ctx, a.cfg.restURL+"/dendra/emission/v1/params", &params); err != nil {
		return checkResult{Err: err}
	}
	size := params.Params.EpochBlocks
	if params.Params.Model != "EMISSION_MODEL_PRESENCE" || size == 0 || blocks.fig.height <= 0 {
		return checkResult{Err: fmt.Errorf("cannot determine the presence payout schedule")}
	}
	tip := uint64(blocks.fig.height)
	due := tip - tip%size
	if due == 0 {
		return checkResult{Note: "the first presence payout is not due yet"}
	}
	height := strconv.FormatUint(due, 10)
	container := a.cfg.project + "-" + a.cfg.service + "-1"
	raw, err := a.readCmd(ctx, "docker", "exec", container, "dendrad", "query", "block-results", height, "--node", "tcp://127.0.0.1:26657", "--output", "json")
	if err != nil {
		return checkResult{Err: err}
	}
	var results struct {
		Height uint64 `json:"height"`
		Events []struct {
			Type string `json:"type"`
		} `json:"finalize_block_events"`
	}
	if err := json.Unmarshal(raw, &results); err != nil || results.Height != due || results.Events == nil {
		return checkResult{Err: fmt.Errorf("cannot read the finalization events of block %d", due)}
	}
	for _, event := range results.Events {
		if event.Type == "" {
			return checkResult{Err: fmt.Errorf("unreadable event at block %s", height)}
		}
		if event.Type == "emission_presence_epoch" {
			return checkResult{Note: "presence payout recorded at block " + height}
		}
	}
	// A vote may have changed epoch_blocks since this block. Before reporting
	// a missing event, check whether a payout really was due under its rules.
	old, err := a.readCmd(ctx, "docker", "exec", container, "dendrad", "query", "emission", "params", "--height", height,
		"--node", "tcp://127.0.0.1:26657", "--output", "json")
	if err != nil {
		return checkResult{Err: err}
	}
	var then emissionParams
	if err := json.Unmarshal(old, &then); err != nil || (then.Params.Model != "EMISSION_MODEL_RESERVE_SPLIT" && then.Params.Model != "EMISSION_MODEL_PRESENCE") || then.Params.EpochBlocks == 0 {
		return checkResult{Err: fmt.Errorf("cannot read the emission schedule at block %s", height)}
	}
	if then.Params.Model != "EMISSION_MODEL_PRESENCE" || due%then.Params.EpochBlocks != 0 {
		return checkResult{Note: "waiting for the first payout under the new schedule", paused: true}
	}
	return checkResult{Findings: []finding{{Key: "payout-missed", Fingerprint: height,
		Text: "Block " + height + " was due for a presence payout and has no completed payout event.", Read: "Inspect the node's finalization events for block " + height + "."}}}
}

// Keep incidental node outages quiet only at the observed, voted halt. Disk,
// readable low balances and unrelated service conditions are still evaluated.
func expectedDuringStop(name string, r checkResult) bool {
	switch name {
	case "blocks", "front":
		return r.Err != nil || name == "blocks" && len(r.Findings) > 0
	case "memory":
		return len(r.Findings) == 1 && r.Findings[0].Key == "chain-down"
	case "balance":
		for _, f := range r.Findings {
			if f.Fingerprint != "unreadable" {
				return false
			}
		}
		return len(r.Findings) > 0
	}
	return false
}

var composeService = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*/[a-z0-9][a-z0-9_.-]*$`)

// Read the Compose labels once so the absence of one service can be reported
// while the node, or a service with the same name in another project, runs.
func (a *app) checkServices(ctx context.Context, view chainView) []namedResult {
	if len(a.cfg.services) == 0 {
		return nil
	}
	list, err := a.readCmd(ctx, "docker", "ps", "--format", `{{.Label "com.docker.compose.project"}}/{{.Label "com.docker.compose.service"}}`)
	running := make(map[string]bool)
	for _, service := range strings.Fields(string(list)) {
		running[service] = true
	}
	var results []namedResult
	for _, service := range a.cfg.services {
		key := "service-" + service
		r := checkResult{Note: service + " is running", Err: err}
		if err == nil && !running[service] {
			if planned, why := a.stopPlanned(view); planned && (service == "dendra-validator/node" || (a.cfg.mainnet && service == "dendra-node/gate")) {
				r = checkResult{Note: why, paused: true}
			} else {
				r = checkResult{Findings: []finding{{Key: key, Fingerprint: "missing", Text: "No running container for " + service + ".", Read: "docker compose ls"}}}
			}
		}
		results = append(results, namedResult{key, r})
	}
	return results
}
