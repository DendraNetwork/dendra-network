package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const hourlyHealthPeriod = time.Hour

func hourlyHealthPath(statusPath string) string {
	return filepath.Join(filepath.Dir(statusPath), "miner-health.last.json")
}

type hourlyHealthReport struct {
	*selftest.Report
	RC       int               `json:"rc"`
	Period   int64             `json:"schedule_period_s"`
	Alert    bool              `json:"ALERT"`
	Notified map[string]string `json:"notified_failures,omitempty"`
}

// recordHourlyHealth keeps the last verdict and preserves a standing alert when a check is unmeasured.
// It sends an alert only after the full report is available locally.
func recordHourlyHealth(path, alertURL string, report *selftest.Report, send func(string, []byte) error) error {
	doc := hourlyHealthReport{Report: report, RC: report.RC, Period: int64(hourlyHealthPeriod / time.Second)}
	var old struct {
		Alert    *bool             `json:"ALERT"`
		Notified map[string]string `json:"notified_failures"`
	}
	raw, readErr := os.ReadFile(path)
	var parseErr error
	if readErr == nil {
		parseErr = json.Unmarshal(raw, &old)
	}
	switch report.RC {
	case selftest.ExitKO:
		doc.Alert = true
	case selftest.ExitOK:
	default:
		doc.RC = 2 // The hourly health format uses 2 for an unmeasured run.
		switch {
		case os.IsNotExist(readErr):
			if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
				return fmt.Errorf("previous hourly alert could not be opened: %w", readErr)
			}
		case readErr != nil:
			return fmt.Errorf("previous hourly alert could not be read: %w", readErr)
		case parseErr != nil || old.Alert == nil:
			return errors.New("previous hourly alert is unreadable")
		default:
			doc.Alert = *old.Alert
		}
	}
	doc.Notified = make(map[string]string)
	pending := make(map[string]string)
	for _, check := range report.Checks {
		key := check.ID
		if key == "" {
			key = check.Name
		}
		reason, notified := old.Notified[key]
		if parseErr != nil {
			notified = false
		}
		switch {
		case check.State == selftest.OK:
		case notified && (check.State != selftest.KO || reason == check.Reason):
			doc.Notified[key] = reason
		case check.State == selftest.KO:
			pending[key] = check.Reason
		}
	}
	save := func() error {
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		if err := wire.PrivateWrite(path, raw); err != nil {
			return fmt.Errorf("hourly health report could not be written: %w", err)
		}
		return nil
	}
	if err := save(); err != nil {
		return err
	}
	if report.RC != selftest.ExitKO || alertURL == "" || len(pending) == 0 {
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
	if err := send(alertURL, alert); err != nil {
		return err
	}
	for key, reason := range pending {
		doc.Notified[key] = reason
	}
	return save()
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
	opts selftest.Options, board *status.Board, localNode bool, log func(string)) error {
	// Let the first capacity round and heartbeat finish before the first check.
	ticks := time.NewTimer(2 * time.Minute)
	defer ticks.Stop()
	// Spread the second check by identity, then vary each subsequent interval.
	const spread = hourlyHealthPeriod / 10
	hash := sha256.Sum256([]byte(opts.ID))
	offset := time.Duration(binary.BigEndian.Uint64(hash[:]) % uint64(2*spread+1))
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticks.C:
		}
		ticks.Reset(hourlyHealthPeriod - spread + offset)
		offset = time.Duration(rand.Int64N(int64(2*spread) + 1))
		beat()
		e := processEnv()
		e[config.CapacityURLEnv], _ = capacity.RegistryURL(e)
		checkOpts := hourlyOptions(opts, e, network, nodes)
		setSelftestRole(e, roles.current())
		var disk []selftest.Result
		if s.Network == "mainnet" {
			disk = publishDiskHealth(board, opts.StatusPath, filepath.Join(hardwareDetailDir, windowsDiskSample), e,
				localNode, time.Now(), readDiskSpace, log)
		}
		lock, release := selftest.OneAtATime(e, opts.Keydir)
		if lock != selftest.Busy {
			report := selftest.Run(ctx, checkOpts, e)
			release()
			if ctx.Err() != nil {
				return nil
			}
			if len(disk) != 0 {
				addDiskHealth(report, disk)
			}
			if err := recordHourlyHealth(hourlyHealthPath(opts.StatusPath), s.AlertURL, report, postHealthAlert); err != nil {
				log(err.Error())
			}
		} else {
			log("hourly health check skipped: another self-test is running")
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
