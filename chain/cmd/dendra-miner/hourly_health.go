package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const hourlyHealthPeriod = time.Hour

func hourlyHealthPath(statusPath string) string {
	return filepath.Join(filepath.Dir(statusPath), "miner-health.last.json")
}

type hourlyHealthReport struct {
	*selftest.Report
	RC     int   `json:"rc"`
	Period int64 `json:"schedule_period_s"`
	Alert  bool  `json:"ALERT"`
}

// recordHourlyHealth keeps the last verdict and preserves a standing alert when a check is unmeasured.
// It sends an alert only after the full report is available locally.
func recordHourlyHealth(path, alertURL string, report *selftest.Report, send func(string, []byte) error) error {
	doc := hourlyHealthReport{Report: report, RC: report.RC, Period: int64(hourlyHealthPeriod / time.Second)}
	switch report.RC {
	case selftest.ExitKO:
		doc.Alert = true
	case selftest.ExitOK:
	default:
		doc.RC = 2 // The hourly health format uses 2 for an unmeasured run.
		raw, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
			if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
				return fmt.Errorf("previous hourly alert could not be opened: %w", err)
			}
		case err != nil:
			return fmt.Errorf("previous hourly alert could not be read: %w", err)
		default:
			var old struct {
				Alert *bool `json:"ALERT"`
			}
			if err := json.Unmarshal(raw, &old); err != nil || old.Alert == nil {
				return errors.New("previous hourly alert is unreadable")
			}
			doc.Alert = *old.Alert
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err := wire.PrivateWrite(path, raw); err != nil {
		return fmt.Errorf("hourly health report could not be written: %w", err)
	}
	if report.RC != selftest.ExitKO || alertURL == "" {
		return nil
	}
	alert, err := json.Marshal(struct {
		MinerID string         `json:"miner_id"`
		At      int64          `json:"generated_epoch"`
		Alert   bool           `json:"ALERT"`
		Summary map[string]int `json:"summary"`
	}{report.MinerID, report.GeneratedEpoch, true, report.Summary})
	if err != nil {
		return err
	}
	return send(alertURL, alert)
}

func postHealthAlert(url string, body []byte) error {
	// The operator can supply a webhook on the LAN. Send only the verdict and counts.
	_, code, err := wire.HTTPJSON("POST", url, body, nil, 10*time.Second)
	if err != nil {
		return errors.New("hourly health alert could not be delivered")
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("hourly health alert returned HTTP %d", code)
	}
	return nil
}

func runHourlyHealth(ctx context.Context, beat func(), s *config.Settings, network *config.Network, nodes *chaincli.NodeChoice, roles *roleGate,
	opts selftest.Options, log func(string)) error {
	// Let the first capacity round and heartbeat finish before the first check.
	start := time.NewTimer(2 * time.Minute)
	defer start.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-start.C:
	}
	ticks := time.NewTicker(hourlyHealthPeriod)
	defer ticks.Stop()
	for {
		beat()
		e := processEnv()
		e[config.CapacityURLEnv], _ = capacity.RegistryURL(e)
		checkOpts := hourlyOptions(opts, e, network, nodes)
		setSelftestRole(e, roles.current())
		lock, release := selftest.OneAtATime(e, opts.Keydir)
		if lock != selftest.Busy {
			report := selftest.Run(ctx, checkOpts, e)
			release()
			if ctx.Err() != nil {
				return nil
			}
			if err := recordHourlyHealth(hourlyHealthPath(opts.StatusPath), s.AlertURL, report, postHealthAlert); err != nil {
				log(err.Error())
			}
		} else {
			log("hourly health check skipped: another self-test is running")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticks.C:
		}
	}
}

func hourlyOptions(opts selftest.Options, e selftest.Env, network *config.Network, nodes *chaincli.NodeChoice) selftest.Options {
	opts.ReferenceRPC = network.Node
	_, _, opts.PrivateCapacity = telemetryTarget(network)
	inv, why := capacity.ReadInventory(filepath.Join(opts.Keydir, capacity.InventoryName))
	opts.NodeID = ""
	opts.InventoryError = why
	if inv != nil {
		if err := json.Unmarshal(inv.Get("node_id"), &opts.NodeID); err != nil {
			opts.InventoryError = err.Error()
		}
	}
	if nodes != nil {
		e[config.NodeEnv] = nodes.Node()
	}
	return opts
}
