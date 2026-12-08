package main

import (
	"context"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The driver can release its checkpoint lock while waiting for the gateway.
var detachedDispatch sync.Mutex

func (w *workload) declareUnserved(ctx context.Context, s *state, h history, balance int64, path string) error {
	job := s.Active
	if job == nil || s.Journal == "" || w.cfg.rpc == "" || w.cfg.gas <= 0 ||
		h.head <= 0 || h.head > math.MaxInt64-workloadbudget.DeclarationWindow {
		return nil
	}
	opening := h.indexed.Openings[job.JobID]
	if opening.State != "open" || opening.Hash == "" || opening.Fee != job.Fee || h.head <= job.DebitUntil || h.indexed.Declared() {
		return nil
	}
	// A slow miner may still answer after the chain allows the declaration, which would take its pay.
	if h.head-opening.Height < w.cfg.declareBlocks {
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
	if ready, _ := workloadbudget.DeclarationEligibility(read, w.getAt, rpc, h.head, job.JobID, max(early, uint64(w.cfg.declareBlocks))); !ready {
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
	req, err := w.newDeclarationRequest(send, job.JobID, s.Journal, h.head)
	if err != nil {
		return err
	}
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
		attempt.Done = true
		return saveState(path, *s)
	default:
		return nil
	}
	attempt.Final = false
	s.DeclarationGas = 0
	return saveState(path, *s)
}

func (w *workload) newDeclarationRequest(ctx context.Context, id, journal string, head int64) (*http.Request, error) {
	req, err := w.newReceiptRequest(ctx, "declare", id, journal)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Dendra-Gas", strconv.FormatInt(w.cfg.gas, 10))
	req.Header.Set("X-Dendra-Height", strconv.FormatInt(head, 10))
	return req, nil
}

// An idle turn can spend one signing window on the oldest eligible detached job.
func (w *workload) declareDetached(ctx context.Context, s *state, h history, balance int64, path string) error {
	if len(s.Detached) == 0 || w.cfg.rpc == "" || w.cfg.gas <= 0 || w.cfg.gas > workloadbudget.LifetimeLimit ||
		h.head <= s.DetachedHeight || h.head <= 0 || h.head > math.MaxInt64-workloadbudget.DeclarationWindow || s.detachedGasHeld(h.head) > 0 {
		return nil
	}
	if !detachedDispatch.TryLock() {
		return nil
	}
	defer detachedDispatch.Unlock()
	withWorker := *s
	withWorker.Slots = maps.Clone(s.Slots)
	withWorker.Slots[s.worker] = s.jobSlot
	for _, slot := range withWorker.Slots {
		if slot.declarationInFlight(h.head) || slot.Declaration != nil && slot.Declaration.Height == h.head {
			return nil
		}
	}
	if w.fundsAvailable(&withWorker, balance, w.cfg.gas) != "" {
		return nil
	}

	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	early, known := workloadbudget.EarlyExpiry(read, w.getAt, h.head)
	if !known || early == 0 {
		return nil
	}
	rpc := func(ctx context.Context, target string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, w.http, w.cfg.rpc, target, height, out)
	}
	if s.DetachedDeclarations == nil {
		s.DetachedDeclarations = map[string]workloadbudget.DeclarationAttempt{}
	}
	order := detachedOrder(s)
	start := slices.Index(order, s.DetachedAfter) + 1
	checked := 0
	for _, id := range order[start:] {
		j, previous := s.Detached[id], s.DetachedDeclarations[id]
		o := h.indexed.Openings[id]
		if !previous.CanTry(h.head) || j.Journal == "" || o.Hash == "" || o.Fee != j.Fee ||
			o.Height != j.Stages["open"].Height || h.head-o.Height < w.cfg.declareBlocks || h.head <= max(j.DebitUntil, s.Late[id].Until) || h.head <= j.Stages["unserved_observed"].Height || s.Refunds[o.Hash] > 0 {
			continue
		}
		if checked == detachedBatch || read.Err() != nil {
			return saveState(path, *s)
		}
		checked++
		s.DetachedAfter = id
		jobState := o.State
		if jobState == "" {
			jobState = workloadbudget.DeclarationJob(read, w.getAt, h.head, id, s.Address, j.Fee)
		}
		if jobState == "" {
			continue
		}
		if jobState != "open" {
			s.DetachedDeclarations[id] = workloadbudget.DeclarationAttempt{Height: h.head, Final: true, Done: true}
			continue
		}
		ready, served := workloadbudget.DeclarationEligibility(read, w.getAt, rpc, h.head, id, max(early, uint64(w.cfg.declareBlocks)))
		if served {
			s.DetachedDeclarations[id] = workloadbudget.DeclarationAttempt{Height: h.head, Final: true, Done: true}
		}
		if ready {
			return w.sendDetachedDeclaration(ctx, s, h.head, path, id, j.Journal, previous)
		}
	}
	if s.DetachedAfter != "" {
		s.DetachedAfter = ""
		return saveState(path, *s)
	}
	return nil
}

func (w *workload) sendDetachedDeclaration(ctx context.Context, s *state, head int64, path, id, journal string, previous workloadbudget.DeclarationAttempt) error {
	if err := w.cfg.checkApproval(); err != nil {
		return err
	}
	if w.now().UTC().Format(time.DateOnly) != s.Day {
		return nil
	}
	send, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	req, err := w.newDeclarationRequest(send, id, journal, head)
	if err != nil {
		return err
	}
	attempt := previous.Start(head)
	s.DetachedDeclarations[id] = attempt
	s.DetachedHeight, s.DetachedGas = head, w.cfg.gas
	if err := saveState(path, *s); err != nil {
		return err
	}
	res, err := func() (*http.Response, error) {
		w.mu.Unlock()
		defer w.mu.Lock()
		return w.http.Do(req)
	}()
	// Other workers may have written the checkpoint while the request was in flight.
	latest, loadErr := loadWorker(path, s.worker)
	if loadErr != nil {
		return loadErr
	}
	*s = latest
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if s.Detached[id] == nil || s.DetachedDeclarations[id].Height != head {
		return nil
	}
	switch res.StatusCode {
	case http.StatusAccepted:
		attempt.Attempts = previous.Attempts
	case http.StatusServiceUnavailable, http.StatusPreconditionFailed, http.StatusConflict:
		// The signer returned before dispatch.
	case http.StatusUnprocessableEntity:
		w.logf("job %s: chain refused the detached declaration at height %d", id, head)
		attempt.Done = true
		s.DetachedDeclarations[id] = attempt
		return saveState(path, *s)
	default:
		return nil
	}
	attempt.Final = false
	s.DetachedDeclarations[id] = attempt
	s.DetachedGas = 0
	return saveState(path, *s)
}
