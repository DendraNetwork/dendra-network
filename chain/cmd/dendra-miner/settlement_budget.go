package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// A reservation covers one broadcast whose fee may be paid, even if the signer stops
// before reading its reply. A definite refusal releases it under the same directory lock.
type settlementSpend struct {
	At  time.Time `json:"at"`
	Fee uint64    `json:"fee"`
}

func saveSettlementBudget(path string, entries []settlementSpend) error {
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(path, data)
}

// Allow one minute of clock correction between reservations on this machine.
const settlementClockSkew = time.Minute

func checkSettlementTime(path string, at, now time.Time) error {
	latest := now.Add(settlementClockSkew)
	if at.IsZero() || at.After(latest) {
		return fmt.Errorf("%s: timestamp %s, expected a nonzero time at or before %s, check the clock and restore verified fee history",
			path, at.UTC().Format(time.RFC3339Nano), latest.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

// reserveSettlementFee saves the fee before signing and returns the previous budget
// so the caller can release a free attempt without dropping another signer's reservation.
func reserveSettlementFee(path string, now time.Time, fee uint64) ([]settlementSpend, error) {
	if fee == 0 || fee > chaincli.SettlementFeeCap {
		return nil, fmt.Errorf("%s: fee %d udndr outside 1..%d udndr, check the gas estimate and price", path, fee, chaincli.SettlementFeeCap)
	}
	cutoff := now.Add(-time.Hour)
	// Read the date before interpreting the fee under the current limits.
	var prior []struct {
		At  time.Time       `json:"at"`
		Fee json.RawMessage `json:"fee"`
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Older kits kept only empty attempt markers. Their fees cannot be recovered.
		// Wait out the most recent one before starting an empty account.
		files, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		var newest time.Time
		var newestPath string
		for _, file := range files {
			hash, marker := strings.CutPrefix(file.Name(), "settlement-")
			if marker && wire.HashPattern.MatchString(hash) {
				info, err := file.Info()
				if err != nil {
					return nil, err
				}
				markerPath := filepath.Join(filepath.Dir(path), file.Name())
				if err := checkSettlementTime(markerPath, info.ModTime(), now); err != nil {
					return nil, err
				}
				if info.ModTime().After(newest) {
					newest, newestPath = info.ModTime(), markerPath
				}
			}
		}
		if newest.After(cutoff) {
			return nil, fmt.Errorf("%s: marker %s from %s has no fee history, wait until %s",
				path, newestPath, newest.UTC().Format(time.RFC3339Nano), newest.Add(time.Hour).UTC().Format(time.RFC3339Nano))
		}
	case err != nil:
		return nil, fmt.Errorf("cannot read %s: %w, check budget file permissions", path, err)
	default:
		if err := json.Unmarshal(data, &prior); err != nil {
			return nil, fmt.Errorf("%s: expected a reservation array: %w, restore verified fee history", path, err)
		}
		if prior == nil {
			return nil, fmt.Errorf("%s: read null, expected a reservation array, restore verified fee history", path)
		}
	}
	live := make([]settlementSpend, 0, len(prior)+1)
	total := fee
	for _, entry := range prior {
		if err := checkSettlementTime(path, entry.At, now); err != nil {
			return nil, err
		}
		if !entry.At.After(cutoff) {
			continue
		}
		var amount uint64
		if err := json.Unmarshal(entry.Fee, &amount); err != nil {
			return nil, fmt.Errorf("%s: invalid fee at %s, expected an integer in 1..%d udndr, restore verified fee history", path, entry.At, chaincli.SettlementFeeCap)
		}
		if amount == 0 || amount > chaincli.SettlementFeeCap {
			return nil, fmt.Errorf("%s: fee %d at %s outside 1..%d udndr, restore verified fee history", path, amount, entry.At, chaincli.SettlementFeeCap)
		}
		total += amount
		live = append(live, settlementSpend{At: entry.At, Fee: amount})
	}
	if total > settlementHourlyFeeCap {
		// Clock corrections can leave entries out of order. Find when this fee fits.
		sort.Slice(live, func(i, j int) bool { return live[i].At.Before(live[j].At) })
		remaining := total
		var release time.Time
		for _, entry := range live {
			remaining -= entry.Fee
			if remaining <= settlementHourlyFeeCap {
				release = entry.At.Add(time.Hour)
				break
			}
		}
		return nil, fmt.Errorf("%s: the hourly budget of %d udndr is spent for this fee (%d committed, %d requested), wait until %s",
			path, settlementHourlyFeeCap, total-fee, fee, release.UTC().Format(time.RFC3339Nano))
	}
	if err := saveSettlementBudget(path, append(live, settlementSpend{At: now, Fee: fee})); err != nil {
		return nil, err
	}
	return live, nil
}
