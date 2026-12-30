package main

import (
	"context"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

type cardRenewer interface{ RenewCard() bool }

// Only self-registering miners below the stake minimum need periodic card renewal.
func cardAttestTasks(owner string, r cardRenewer, period time.Duration) []supervise.Task {
	if owner != "" || r == nil {
		return nil
	}
	return []supervise.Task{{Name: "cardattest", Run: func(ctx context.Context, beat func()) error {
		return every(ctx, beat, period, func() { r.RenewCard() })
	}}}
}
