package main

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func (w *workload) ackDetached(ctx context.Context, s *state, path string) error {
	if len(s.DetachedAcks) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	generation, err := w.journalID(ctx)
	if err != nil {
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(s.DetachedAcks)) {
		if s.DetachedAcks[id] != generation {
			continue
		}
		res, err := w.receiptRequest(ctx, "ack", id, generation)
		if err != nil {
			return nil
		}
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			delete(s.DetachedAcks, id)
			return saveState(path, *s)
		}
		break
	}
	return nil
}

const (
	maxLateReads  = 12
	detachedBatch = 8
)

type lateAttempt struct {
	Attempts int
	Until    int64
	Next     int64
	Gas      int64
	Legacy   bool
}

// A detached opening has already been charged. Hold just one new gas allowance
// per request, and keep the opening in the detached ledger until the index closes it.
func (w *workload) payDetached(ctx context.Context, s *state, h history, balance int64, path string) (bool, error) {
	if s.Active != nil || len(s.Detached) == 0 || s.LateCutoff < 1 || h.head < s.LateCutoff ||
		h.head > math.MaxInt64-1440 || w.cfg.gas < 1 || w.cfg.gas > workloadbudget.LifetimeLimit {
		return false, nil
	}
	limit := max(1, w.cfg.concurrency/4)
	held, legacyHeld := len(w.lateRunning), false
	for id, a := range s.Late {
		if h.head <= a.Until {
			if !w.lateRunning[id] {
				held++
			}
			legacyHeld = legacyHeld || a.Legacy
		}
	}
	budget := *s
	budget.Slots = maps.Clone(s.Slots)
	budget.Slots[s.worker] = s.jobSlot
	if held >= limit || w.fundsAvailable(&budget, balance, w.cfg.gas) != "" {
		return false, nil
	}
	order := detachedOrder(s)
	start := slices.Index(order, s.LateAfter) + 1
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	checked := 0
	for i := range order {
		id := order[(start+i)%len(order)]
		j, a := s.Detached[id], s.Late[id]
		o, declared := h.indexed.Openings[id], s.DetachedDeclarations[id]
		if w.lateRunning[id] || a.Attempts >= maxLateReads || a.Next > h.head || j.Journal == "" ||
			a.Legacy && (legacyHeld || w.legacyRunning || o.Height > s.LateCutoff) ||
			o.Hash == "" || o.Fee != j.Fee || o.Height != j.Stages["open"].Height ||
			h.head <= max(j.DebitUntil, j.Stages["unserved_observed"].Height, a.Until, declared.Height+workloadbudget.DeclarationWindow) ||
			s.Refunds[o.Hash] > 0 || detachedDeclared(s, id, h.head) {
			continue
		}
		if checked == detachedBatch || read.Err() != nil {
			return false, saveState(path, *s)
		}
		checked++
		s.LateAfter = id
		state := o.State
		if state == "" {
			state = workloadbudget.DeclarationJob(read, w.getAt, h.head, id, s.Address, j.Fee)
		}
		if state != "open" {
			continue
		}
		primary, err := w.assignedPrimaryAt(read, id, h.head)
		if err != nil {
			continue
		}
		key := id + "__" + primary
		if first, known := w.firstCommitAtOrAfter(read, key, h.head); !known || first != key {
			continue
		}
		// Obtain the short authorization after the draw and commit reads.
		fresh, err := w.debits(read, s.Day, id)
		if err != nil || fresh.head < h.head || fresh.total != h.total || fresh.today != h.today ||
			fresh.head > math.MaxInt64-1440 || fresh.indexed.Openings[id].Hash != o.Hash || fresh.indexed.Declared() {
			continue
		}
		j.Stages["primary_commit_observed"] = workloadobs.Stage{Height: h.head, Time: &h.indexed.Time}
		return true, w.sendDetachedSettlement(ctx, s, fresh, path, j, o, a)
	}
	if s.LateAfter != "" {
		s.LateAfter = ""
		return false, saveState(path, *s)
	}
	return false, nil
}

func detachedOrder(s *state) []string {
	return slices.SortedFunc(maps.Keys(s.Detached), func(a, b string) int {
		return cmp.Or(cmp.Compare(s.Detached[a].Stages["open"].Height, s.Detached[b].Stages["open"].Height), cmp.Compare(a, b))
	})
}

func detachedDeclared(s *state, id string, head int64) bool {
	for _, slot := range s.Slots {
		if slot.Pending == id && slot.declarationInFlight(head) {
			return true
		}
	}
	return s.Pending == id && s.jobSlot.declarationInFlight(head)
}

func (w *workload) sendDetachedSettlement(ctx context.Context, s *state, h history, path string, j *workloadobs.Job, o workloadbudget.Opening, a lateAttempt) error {
	if err := w.cfg.checkApproval(); err != nil {
		return err
	}
	if w.now().UTC().Format(time.DateOnly) != s.Day {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	req, err := w.newReceiptRequest(ctx, "settle", j.JobID, j.Journal)
	if err != nil {
		return err
	}
	previous := max(j.DebitUntil, o.Height, j.Stages["unserved_observed"].Height, a.Until, s.DetachedDeclarations[j.JobID].Height+workloadbudget.DeclarationWindow)
	a.Attempts++
	a.Gas, a.Until = w.cfg.gas, h.head+workloadbudget.SettlementBlocks
	a.Next = a.Until + min(int64(720), int64(1)<<a.Attempts)
	req.Header.Set("X-Dendra-Gas", strconv.FormatInt(a.Gas, 10))
	req.Header.Set("X-Dendra-Settlement-Until", strconv.FormatInt(a.Until, 10))
	if a.Legacy {
		req.Header.Set("X-Dendra-Legacy-Cutoff", strconv.FormatInt(s.LateCutoff, 10))
		req.Header.Set("X-Dendra-Opening-Hash", o.Hash)
		req.Header.Set("X-Dendra-Fee", strconv.FormatInt(j.Fee, 10))
		req.Header.Set("X-Dendra-Prior-Until", strconv.FormatInt(previous, 10))
	}
	if s.Late == nil {
		s.Late = map[string]lateAttempt{}
	}
	s.Late[j.JobID] = a
	if err := saveState(path, *s); err != nil {
		return err
	}
	if w.lateRunning == nil {
		w.lateRunning = map[string]bool{}
	}
	w.lateRunning[j.JobID] = true
	wasLegacy := a.Legacy
	if wasLegacy {
		w.legacyRunning = true
	}
	cutoff := s.LateCutoff
	w.mu.Unlock()
	var reply *workloadobs.Job
	res, sendErr := w.http.Do(req)
	if sendErr != nil {
		a.Attempts = max(1, a.Attempts-1)
	} else {
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusServiceUnavailable:
			// An outage must not use up the job's attempts. Its window still delays the next one.
			a.Attempts = max(1, a.Attempts-1)
		case http.StatusAccepted:
			if wasLegacy {
				var body struct{ Status string }
				raw, err := io.ReadAll(io.LimitReader(res.Body, 1025))
				if err == nil && len(raw) <= 1024 && json.Unmarshal(raw, &body) == nil &&
					body.Status == workloadbudget.AcknowledgedSettlementNotSent {
					a.Attempts = max(1, a.Attempts-1)
				}
			}
		case http.StatusGone:
			var body struct {
				Status string
				Closed bool
			}
			a.Legacy = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&body) == nil &&
				body.Status == "acknowledged" && !body.Closed && o.Height <= cutoff
		case http.StatusOK:
			if !wasLegacy {
				copy := *j
				copy.Stages = maps.Clone(j.Stages)
				w.decodeReply(&copy, res)
				if hasAnswer(&copy) {
					reply = &copy
				}
			}
		}
	}
	w.mu.Lock()
	delete(w.lateRunning, j.JobID)
	if wasLegacy {
		w.legacyRunning = false
	}
	current, err := loadWorker(path, s.worker)
	if err != nil {
		return err
	}
	*s = current
	if s.Detached[j.JobID] == nil || s.Late[j.JobID].Until != a.Until {
		return nil
	}
	if reply != nil {
		s.Detached[j.JobID] = reply
	}
	s.Late[j.JobID] = a
	return saveState(path, *s)
}

func (w *workload) readDetachedAnswer(ctx context.Context, j *workloadobs.Job) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := w.newReceiptRequest(ctx, "reconcile", j.JobID, j.Journal)
	if err != nil {
		return false
	}
	req.Header.Set("X-Dendra-Read-Only", "1")
	res, err := w.http.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		w.decodeReply(j, res)
	case http.StatusGone, http.StatusPreconditionFailed:
		// The signer index can close the payment even when the answer is no longer
		// readable in this journal generation.
		return true
	}
	return hasAnswer(j)
}

func (w *workload) archiveDetached(j *workloadobs.Job) error {
	found, err := archivedReply(w.cfg.dataDir, j.JobID, j.JobID)
	if err != nil || found.reply != nil {
		return err
	}
	line := archivedJob(j, j.Time, nil)
	line.Error = ""
	return archiveAnswer(w.cfg.dataDir, *line)
}

func (w *workload) recentDetached(ctx context.Context, s *state, h history, weights map[string]int) map[string]int {
	const age = 720
	// Each admission holds the shared lock, so the scan runs at most every six blocks.
	if w.detachedLoad != nil && h.head >= w.detachedAt && h.head < w.detachedAt+6 {
		return w.detachedLoad
	}
	load := map[string]int{}
	w.detachedAt, w.detachedLoad = h.head, load
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rpc := func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, w.http, w.cfg.rpc, path, height, out)
	}
	for id, j := range s.Detached {
		draw := j.Stages["draw"].Height
		last := max(draw, j.Stages["unserved_observed"].Height)
		o := h.indexed.Openings[id]
		if weights[j.Class] == 0 || o.Hash == "" || s.Refunds[o.Hash] > 0 ||
			h.head-last >= age || draw > 0 && h.head-draw >= age ||
			o.State != "" && o.State != "open" || j.Stages["commit"].Height > 0 {
			continue
		}
		if draw == 0 {
			draw, _ = workloadbudget.AnswerStart(ctx, rpc, h.head, id)
			if draw > 0 && h.head-draw >= age {
				continue
			}
		}
		if o.State == "" {
			state := workloadbudget.DeclarationJob(ctx, w.getAt, h.head, id, s.Address, j.Fee)
			if state != "" && state != "open" {
				continue
			}
		}
		prefix := id + "__"
		if first, known := w.firstCommitAtOrAfter(ctx, prefix, h.head); known && strings.HasPrefix(first, prefix) {
			continue
		}
		// During a read failure preserve the place while the job could be recent.
		load[j.Class]++
	}
	return load
}
