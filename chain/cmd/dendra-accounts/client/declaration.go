package main

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

func (w *workload) declareUnserved(ctx context.Context, s *state, h history, balance int64, path string) error {
	job := s.Active
	if job == nil || s.Journal == "" || w.cfg.rpc == "" || w.cfg.gas <= 0 ||
		h.head <= 0 || h.head > math.MaxInt64-workloadbudget.DeclarationWindow {
		return nil
	}
	opening := h.indexed.Openings[job.JobID]
	if opening.State != "open" || opening.Hash == "" || opening.Fee != job.Fee {
		return nil
	}
	var previous workloadbudget.DeclarationAttempt
	if s.Declaration != nil {
		previous = *s.Declaration
	}
	if !previous.CanTry(h.head) || s.jobSlot.declarationInFlight(h.head) || w.fundsAvailable(s, balance, w.cfg.gas) != "" {
		return nil
	}
	read, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	early, known := workloadbudget.EarlyExpiry(read, w.getAt, h.head)
	if !known || early == 0 {
		return nil
	}
	rpc := func(ctx context.Context, target string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, w.http, w.cfg.rpc, target, height, out)
	}
	if ready, _ := workloadbudget.DeclarationEligibility(read, w.getAt, rpc, h.head, job.JobID, early); !ready {
		return nil
	}
	if err := w.cfg.checkApproval(); err != nil {
		return err
	}
	if w.now().UTC().Format(time.DateOnly) != s.Day {
		return nil
	}
	send, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	req, err := w.newReceiptRequest(send, "declare", job.JobID, s.Journal)
	if err != nil {
		return err
	}
	req.Header.Set("X-Dendra-Gas", strconv.FormatInt(w.cfg.gas, 10))
	req.Header.Set("X-Dendra-Height", strconv.FormatInt(h.head, 10))
	attempt := previous.Start(h.head)
	s.Declaration = &attempt
	s.DeclarationGas = w.cfg.gas
	if err := saveState(path, *s); err != nil {
		return err
	}
	res, err := w.http.Do(req)
	if err != nil {
		// The signer may have broadcast. Hold the gas and delay retry until the signed timeout passes.
		attempt.Final = false
		return saveState(path, *s)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusAccepted:
		attempt.Attempts = previous.Attempts
	case http.StatusServiceUnavailable, http.StatusPreconditionFailed:
		// The signer returned before dispatch. Count the request and retry at a later height.
	case http.StatusConflict:
		w.logf("job %s: unserved declaration refused at height %d", job.JobID, h.head)
	case http.StatusUnprocessableEntity:
		w.logf("job %s: chain refused the unserved declaration at height %d", job.JobID, h.head)
		return nil
	default:
		return nil
	}
	attempt.Final = false
	s.DeclarationGas = 0
	return saveState(path, *s)
}
