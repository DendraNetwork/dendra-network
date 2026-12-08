package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

func (w *workload) reconcileBudget(ctx context.Context, s *state, h *history, poll bool) error {
	if err := w.reconcileRefunds(ctx, s, h); err != nil {
		return err
	}
	path := filepath.Join(w.cfg.dataDir, "audit-refunds.json")
	if w.auditRefunds == nil {
		proofs := workloadbudget.AuditRefunds{}
		raw, err := os.ReadFile(path)
		switch {
		case err == nil:
			if json.Unmarshal(raw, &proofs) != nil || proofs == nil {
				return errors.New("invalid audit refund checkpoint")
			}
		case !os.IsNotExist(err):
			return err
		}
		w.auditRefunds = proofs
	}
	var rpc workloadbudget.ReadJSON
	if poll && w.cfg.rpc != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		rpc = func(ctx context.Context, path string, height int64, out any) error {
			return workloadbudget.GetAt(ctx, w.http, w.cfg.rpc, path, height, out)
		}
	}
	before := len(w.auditRefunds)
	if err := w.auditRefundReader.Inspect(ctx, rpc, &h.indexed, s.Refunds, w.auditRefunds); err != nil {
		w.auditRefunds = nil
		return err
	}
	if len(w.auditRefunds) != before {
		if err := writeJSON(path, w.auditRefunds); err != nil {
			w.auditRefunds = nil
			return err
		}
	}
	return nil
}
