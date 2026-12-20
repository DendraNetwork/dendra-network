package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The host calls this mode without a keyring, database or API credentials.
// fundsDeadline bounds the lifetime funding check; it must stay below the host step that runs it.
const fundsDeadline = 150 * time.Second

func checkFunds(args []string, rest string) error {
	if len(args) != 3 || rest == "" {
		return errors.New("expected a signer, lifetime budget, balance floor and node REST endpoint")
	}
	address := args[0]
	total, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || total < 1 || total > workloadbudget.LifetimeLimit {
		return errors.New("invalid lifetime budget")
	}
	floor, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || floor < workloadbudget.MinimumFloor {
		return errors.New("invalid balance floor")
	}
	// The lifetime scan reads every debit since the first job: it took 29 s on mainnet on 2026-12-09.
	// dendra_host.sh::update_service gives the whole start preflight 180 s.
	ctx, cancel := context.WithTimeout(context.Background(), fundsDeadline)
	defer cancel()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, client, rest, path, height, out)
	}
	day := time.Now().UTC().Format(time.DateOnly)
	history, err := workloadbudget.Read(ctx, get, address, "dendra", day, "")
	if err != nil {
		return fmt.Errorf("cannot verify lifetime workload debits: %w", err)
	}
	if err := history.InspectOpenings(ctx, get, address, workloadbudget.Refunds{}, "", nil); err != nil {
		return err
	}
	netSpent := history.Total - history.Refunded
	fundedSpend := netSpent
	for _, o := range history.Openings {
		// An unavailable job may already have returned its fee. Require sufficient
		// funding even in that case, since a refund increases the remaining allowance.
		if o.State == "" {
			fundedSpend -= o.Fee
		}
	}
	balance, err := workloadbudget.BalanceAt(ctx, get, address, history.Head)
	if err != nil {
		return fmt.Errorf("cannot read the workload balance: %w", err)
	}
	fmt.Printf("Block %d: balance %d udndr, indexed debits %d udndr, verified refunds %d udndr, floor %d udndr, proposed total %d udndr.\n", history.Head, balance, history.Total, history.Refunded, floor, total)
	if max(int64(0), total-fundedSpend) > balance-floor {
		return errors.New("remaining lifetime allowance exceeds the balance minus the floor")
	}
	return nil
}
