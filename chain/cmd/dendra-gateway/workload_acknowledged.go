package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

type acknowledgedSettlement struct {
	Hash        string
	Fee, Cutoff int64
	Until       int64
	Attempts    int
}

func readAcknowledgedSettlement(dir string) (acknowledgedSettlement, error) {
	var intent acknowledgedSettlement
	raw, err := os.ReadFile(filepath.Join(dir, "acknowledged-settlement"))
	if os.IsNotExist(err) {
		return intent, nil
	}
	if err != nil {
		return intent, err
	}
	if json.Unmarshal(raw, &intent) != nil || !reTxHash.MatchString(intent.Hash) ||
		intent.Fee < 1 || intent.Fee > workloadbudget.LifetimeLimit || intent.Cutoff < 1 ||
		intent.Until <= intent.Cutoff || intent.Attempts < 1 || intent.Attempts > workloadbudget.PricedSettlements {
		return intent, errors.New("invalid acknowledged settlement intent")
	}
	return intent, nil
}

func (a acknowledgedSettlement) matches(h workloadbudget.History, id string) bool {
	o := h.Openings[id]
	if h.Settled || h.FailedOpen || h.Declared() || o.Height < 1 || o.Height > a.Cutoff ||
		o.Fee != a.Fee || !strings.EqualFold(o.Hash, a.Hash) || len(h.Receipts) == 0 {
		return false
	}
	first := h.Receipts[0]
	if !strings.EqualFold(first.Hash, a.Hash) || first.Code == nil || *first.Code != 0 ||
		len(first.Tx.Body.Messages) != 1 || first.Tx.Body.Messages[0].Type != "/dendra.jobs.v1.MsgOpenJob" {
		return false
	}
	for _, r := range h.Receipts[1:] {
		if r.Code == nil || *r.Code == 0 || !r.IsDeclaration() && !r.IsSettlementBetween(o.Height, h.Head) {
			return false
		}
	}
	return true
}

// Only the old acknowledged envelope can enter this path. Keep the intent
// beside that tombstone, without creating an answer envelope.
func (g *gateway) settleAcknowledged(r *http.Request, dir, id string, prior privateJournalEntry, until int64) (workloadReply, error) {
	deferred := workloadReply{http.StatusAccepted, json.RawMessage(`{"status":"acknowledged settlement deferred"}`)}
	notSent := workloadReply{http.StatusAccepted, json.RawMessage(`{"status":"` + workloadbudget.AcknowledgedSettlementNotSent + `"}`)}
	var doc struct {
		Status string
		Closed json.RawMessage
	}
	if prior.Pending != nil || prior.Status != http.StatusGone ||
		json.Unmarshal(prior.Body, &doc) != nil || doc.Status != "acknowledged" || len(doc.Closed) != 0 {
		return deferred, nil
	}
	hash := strings.ToUpper(r.Header.Get("X-Dendra-Opening-Hash"))
	fee, feeErr := strconv.ParseInt(r.Header.Get("X-Dendra-Fee"), 10, 64)
	cutoff, cutErr := strconv.ParseInt(r.Header.Get("X-Dendra-Legacy-Cutoff"), 10, 64)
	previous, previousErr := strconv.ParseInt(r.Header.Get("X-Dendra-Prior-Until"), 10, 64)
	if !reTxHash.MatchString(hash) || feeErr != nil || fee < 1 || fee > workloadbudget.LifetimeLimit ||
		cutErr != nil || cutoff < 1 || previousErr != nil || previous < 1 || previous >= until {
		return deferred, nil
	}
	c := g.payer
	address, err := c.fromAddress(c.cfg.paidClient)
	if err != nil {
		return deferred, err
	}
	h, err := c.budgetSnapshot(address, id)
	if err != nil {
		return deferred, err
	}
	saved, err := readAcknowledgedSettlement(dir)
	if err != nil {
		return deferred, err
	}
	intent := saved
	if intent.Until == 0 {
		intent.Hash, intent.Fee, intent.Cutoff = hash, fee, cutoff
		for i, receipt := range h.Receipts {
			if i > 0 && !receipt.IsDeclaration() {
				intent.Attempts++
			}
		}
	}
	if intent.Hash != hash || intent.Fee != fee || intent.Cutoff != cutoff ||
		previous < h.Openings[id].Height || h.Head <= max(previous, intent.Until) || h.Head < cutoff || h.Head > math.MaxInt64-workloadbudget.SettlementBlocks ||
		until-h.Head > workloadbudget.SettlementBlocks ||
		intent.Attempts >= workloadbudget.PricedSettlements || !intent.matches(h, id) {
		return deferred, nil
	}
	if until <= h.Head {
		return notSent, nil
	}
	get, _ := c.declarationReads()
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var draw struct{ Members []string }
	if err := get(ctx, jobsPath+"assigned_committee/"+id, h.Head, &draw); err != nil || len(draw.Members) == 0 {
		return deferred, nil
	}
	opening := workloadReceipt{JobID: id, Miner: draw.Members[0], OpenUntil: max(2, h.Openings[id].Height), DebitUntil: max(previous, intent.Until)}
	reservation, err := c.reserveSettlement(filepath.Dir(dir), opening, until, &intent)
	if err != nil {
		return deferred, err
	}
	intent.Attempts++
	intent.Until = until
	meter := &txMeter{workloadID: id, openUntil: opening.OpenUntil, debitUntil: opening.DebitUntil,
		retryUntil: until, reservation: &reservation, primary: opening.Miner, legacy: &intent}
	out, err := c.settleMetered(id, fee, c.cfg.paidClient, settleThreshBps, meter)
	if records := meter.records(); err == nil && len(records) == 1 && records[0].class == txNotSent {
		// The signer may have saved the intent before its last height check.
		// The journal lock still excludes any other request for this job.
		current, err := readAcknowledgedSettlement(dir)
		if err != nil {
			return deferred, err
		}
		if current == intent {
			if saved.Until == 0 {
				err = os.Remove(filepath.Join(dir, "acknowledged-settlement"))
				if err == nil {
					err = syncDirectory(dir)
				}
			} else {
				err = storeJournalJSON(dir, "acknowledged-settlement", saved)
			}
			if err != nil {
				return deferred, err
			}
		}
		return notSent, nil
	}
	if err != nil || !out.Settled {
		return deferred, err
	}
	return workloadReply{http.StatusOK, json.RawMessage(`{"status":"acknowledged settlement included"}`)}, nil
}
