package main

import (
	"context"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

// cardRenewer is what the task renews with (identity.Registrar.RenewCard): it says whether it asked.
type cardRenewer interface{ RenewCard() bool }

// cardAttestTasks is the renewal of the card statement (R227): an identity registered under min_stake asks the card
// attestor again at the start and then every period (identity.Registrar.RenewCard asks nothing at min_stake, nor
// without an attestor), so that its card stays valid and the welcome keeps its privileges
// (x/jobs/keeper/stake.go::welcomeAdmitted). None in owner mode, whose machine does not hold the Creator's key, and
// none without a Registrar.
func cardAttestTasks(owner string, r cardRenewer, period time.Duration) []supervise.Task {
	if owner != "" || r == nil {
		return nil
	}
	return []supervise.Task{{Name: "cardattest", Run: func(ctx context.Context, beat func()) error {
		return every(ctx, beat, period, func() { r.RenewCard() })
	}}}
}
