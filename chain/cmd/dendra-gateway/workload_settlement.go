package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

var errJournalMiner = errors.New("journal miner differs from the first committee seat")

func (c *chainClient) primaryCommitAt(ctx context.Context, job, primary, model string, height int64) error {
	get := func(path string, out any) error {
		return workloadbudget.GetAt(ctx, c.http, c.restBase(), path, height, out)
	}
	var draw struct{ Members []string }
	if height < 1 || get(jobsPath+"assigned_committee/"+job, &draw) != nil || len(draw.Members) == 0 {
		return errors.New("unconfirmed primary draw")
	}
	if primary == "" || strings.TrimSpace(primary) != primary || strings.Contains(primary, "__") || draw.Members[0] != primary {
		return errJournalMiner
	}
	key := job + "__" + primary
	var row struct {
		Commit struct {
			ID     string `json:"job_id"`
			Model  string `json:"model_id"`
			Result string `json:"result_commit"`
		}
	}
	if get(jobsPath+"commit/"+url.PathEscape(key), &row) != nil || row.Commit.ID != key || model != "" && row.Commit.Model != model || len(row.Commit.Result) != 64 || strings.Trim(row.Commit.Result, "0123456789abcdef") != "" {
		return errors.New("unconfirmed primary commit")
	}
	return nil
}

// Give a nearby commit time to land without holding the delivery request for a late miner.
func (c *chainClient) waitPrivateCommit(job, primary, model string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		height, err := c.latestHeight(ctx)
		if err == nil && c.primaryCommitAt(ctx, job, primary, model, height) == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

func (c *chainClient) latestHeight(ctx context.Context) (int64, error) {
	var head struct {
		Block struct {
			Header struct {
				Height json.Number
				Chain  string `json:"chain_id"`
			}
		}
	}
	err := workloadbudget.GetAt(ctx, c.http, c.restBase(), "/cosmos/base/tendermint/v1beta1/blocks/latest", 0, &head)
	if err != nil {
		return 0, err
	}
	if !c.onNetwork(head.Block.Header.Chain) {
		return 0, errors.New("unexpected block network")
	}
	return head.Block.Header.Height.Int64()
}

func (c *chainClient) unpaidPrimaryAt(id, primary, address, model string, fee, height int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var row struct {
		Job struct {
			ID            string `json:"job_id"`
			Model         string `json:"model_id"`
			State, Client string
			Fee           json.Number
		}
	}
	err := workloadbudget.GetAt(ctx, c.http, c.restBase(), jobsPath+"job/"+id, height, &row)
	amount, parseErr := row.Job.Fee.Int64()
	if err != nil || row.Job.ID != id || model != "" && row.Job.Model != model || row.Job.Client != address || row.Job.State != "open" || parseErr != nil || amount != fee {
		return errors.New("unconfirmed unpaid opening")
	}
	return c.primaryCommitAt(ctx, id, primary, row.Job.Model, height)
}

// A finished journal may have outlived its budget entry. Recover only the confirmed
// opening, and reserve one settlement fee under the same lock as all new admissions.
func (c *chainClient) reserveSettlement(root string, receipt workloadReceipt, until int64, legacy *acknowledgedSettlement) (signerReservation, error) {
	var r signerReservation
	address, err := c.fromAddress(c.cfg.paidClient)
	if err != nil {
		return r, err
	}
	lock, err := lockWorkloadBudget(root)
	if err != nil {
		return r, err
	}
	defer lock.Close()
	book, err := readBook(root)
	if err != nil {
		return r, err
	}
	h, err := c.budgetSnapshot(address, receipt.JobID)
	if err != nil {
		return r, err
	}
	if until <= h.Head || until-h.Head > workloadbudget.LateSettlementBlocks {
		return r, fmt.Errorf("late settlement authorization has expired or exceeds the signing window: until %d, indexed head %d, required %d < until <= %d; the driver re-authorizes after height %d",
			until, h.Head, h.Head, h.Head+workloadbudget.LateSettlementBlocks, until)
	}
	o := h.Openings[receipt.JobID]
	if h.Head <= receipt.DebitUntil || !settlementHistory(h, receipt, legacy) {
		return r, errors.New("late settlement needs a confirmed unpaid opening")
	}
	fee := o.Fee
	if err := declarationWindow(filepath.Join(root, receipt.JobID), h.Head); err != nil {
		return r, err
	}
	if err := c.unpaidPrimaryAt(receipt.JobID, receipt.Miner, address, receipt.Model, fee, h.Head); err != nil {
		return r, err
	}
	r, exists := book.Jobs[receipt.JobID]
	if exists {
		if r.Job != receipt.JobID || r.Address != address || r.Fee != fee || r.Calls < 1 || r.Calls > 1+workloadbudget.PricedSettlements || r.Until >= h.Head || r.checkHistory(h) != nil {
			return r, errors.New("inconsistent late settlement reservation")
		}
	} else {
		r = signerReservation{Address: address, Job: receipt.JobID, Fee: fee}
	}
	// Indexed failures already consumed gas. Expired, absent transactions did not.
	r.Calls = 0
	for _, receipt := range h.Receipts {
		if !receipt.IsDeclaration() {
			r.Calls++
		}
	}
	if r.Calls < 1 || r.Calls > workloadbudget.PricedSettlements || c.cfg.gasReserve < 1 ||
		c.cfg.gasReserve > workloadbudget.LifetimeLimit || fee < 1 || fee > workloadbudget.LifetimeLimit {
		return r, errors.New("invalid or exhausted settlement allowance")
	}
	r.Gas = c.cfg.gasReserve
	if err = c.available(root, book, h, address, r.Job, r.Gas); err != nil {
		return r, err
	}
	if !exists && len(book.Jobs) >= workloadbudget.MaxConcurrency {
		return r, errors.New("signer concurrency limit reached")
	}
	r.Head, r.Until, r.Day, r.Spent, r.Today = h.Head, h.Head, h.Time.UTC().Format(time.DateOnly), h.Total, h.Today
	r.SettlementOnly = true
	return r, book.save(root, r)
}

func settlementHistory(h workloadbudget.History, receipt workloadReceipt, legacy *acknowledgedSettlement) bool {
	if h.Declared() {
		return false
	}
	if legacy != nil {
		return legacy.matches(h, receipt.JobID)
	}
	return h.MatchesUnpaid(receipt.JobID, receipt.Hashes, receipt.OpenUntil, receipt.Reopenings)
}

func settlementWindow(dir string, head int64) error {
	intent, err := readAcknowledgedSettlement(dir)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "reply"))
	if err != nil {
		return err
	}
	var entry privateJournalEntry
	var doc struct{ Workload workloadReceipt }
	if json.Unmarshal(raw, &entry) != nil || json.Unmarshal(entry.Body, &doc) != nil {
		return errors.New("unreadable signing window")
	}
	until := max(intent.Until, doc.Workload.DebitUntil)
	if p := entry.Pending; p != nil {
		until = max(until, p.OpenUntil, p.Opening.DebitUntil)
	}
	if head <= until {
		return errors.New("previous signing window is still open")
	}
	return nil
}

type settlementDocument struct {
	Model   string
	Choices []completionChoice
	Dendra  struct {
		ID string `json:"job_id"`
	}
	Workload workloadReceipt
}

func (d *settlementDocument) validFor(id string) bool {
	r := &d.Workload
	return r.JobID == id && d.Dendra.ID == id && r.OpenUntil > 1 && r.DebitUntil >= r.OpenUntil &&
		!r.OpeningUnknown && !r.Refused && !r.NoDebit && !r.Unsent &&
		d.Model != "" && d.Model == r.Model && len(d.Choices) == 1 && d.Choices[0].Message.Content != ""
}

// An interrupted broadcast can have a signed window without a known hash.
func (r *workloadReceipt) recoveryHash(broadcast, legacyLimit bool) (string, bool) {
	if !broadcast && !legacyLimit && !r.Interrupted && !workloadbudget.SettlementRefusedAtCheckTx(r.Message) {
		return "", false
	}
	if legacyLimit && (len(r.Reopenings) != workloadbudget.PricedSettlements-1 || r.Interrupted || r.UnknownBroadcast || len(r.Hashes) == 1 && r.Retries != nil) {
		return "", false
	}
	if broadcast || legacyLimit && r.Retries != nil {
		if r.Retries == nil || *r.Retries < 0 || *r.Retries >= workloadbudget.PricedSettlements {
			return "", false
		}
	}
	hash := ""
	switch {
	case r.UnknownBroadcast:
		if !strings.HasPrefix(r.Message, workloadbudget.UnconfirmedSettlement) || len(r.Hashes) != 1 {
			return "", false
		}
	case broadcast || legacyLimit && len(r.Hashes) == 2:
		if len(r.Hashes) != 2 || !reTxHash.MatchString(r.Hashes[1]) {
			return "", false
		}
		hash = r.Hashes[1]
	case len(r.Hashes) != 1:
		return "", false
	}
	return hash, true
}

// Reconcile a durable intent while the job lock excludes every signing request.
// A complete signer sequence beyond the signed timeout resolves both crash points.
func (g *gateway) recoverSettlement(dir, id string, prior workloadReply) (workloadReply, error) {
	if prior.Status != 200 {
		return prior, nil
	}
	var doc settlementDocument
	if err := json.Unmarshal(prior.Body, &doc); err != nil {
		return prior, err
	}
	r := &doc.Workload
	broadcast := workloadbudget.SettlementBroadcast(r.Message)
	legacyLimit := r.Message == workloadbudget.LegacySettlementLimit
	hash, ok := r.recoveryHash(broadcast, legacyLimit)
	if !ok || !doc.validFor(id) {
		return prior, nil
	}
	addr, err := g.payer.fromAddress(g.cfg.paidClient)
	if err != nil {
		return prior, nil
	}
	h, err := g.payer.budgetSnapshotWithHash(addr, id, hash)
	if err != nil || h.Head <= r.DebitUntil {
		return prior, nil
	}
	tail, ok := h.SettlementTail(id, r.Hashes[0], r.OpenUntil, r.Reopenings)
	if !ok || len(tail) > 1 {
		return prior, nil
	}
	event := workloadobs.SettlementReopening{Hash: hash, Until: r.DebitUntil, Head: h.Head}
	included := len(tail) == 1
	start, _ := h.Receipts[0].Height.Int64()
	if n := len(r.Reopenings); n > 0 {
		start = r.Reopenings[n-1].Head
	}
	if r.DebitUntil < start {
		return prior, nil
	}
	if included {
		tx := tail[0]
		if !tx.IsSettlementBetween(start, r.DebitUntil) || hash != "" && !strings.EqualFold(tx.Hash, hash) {
			return prior, nil
		}
		event.Hash, event.Code = strings.ToUpper(tx.Hash), tx.Code
	} else if legacyLimit && hash != "" && r.Retries == nil {
		// An interrupted legacy intent only acquired this hash from an indexed
		// failure. Its fee must still be visible before the receipt can change.
		return prior, nil
	} else if h.HashIndexed {
		// The hash exists elsewhere in the sequence and cannot prove this job.
		return prior, nil
	}
	r.recordSettlement(event, broadcast || included || r.Interrupted || legacyLimit)
	// Preserve the original answer envelope and any fields from older gateways.
	var body map[string]json.RawMessage
	if err = json.Unmarshal(prior.Body, &body); err != nil {
		return prior, err
	}
	body["workload"], err = json.Marshal(r)
	if err != nil {
		return prior, err
	}
	prior.Body, err = json.Marshal(body)
	if err != nil {
		return prior, err
	}
	return prior, storeReply(dir, prior)
}

func (r *workloadReceipt) recordSettlement(event workloadobs.SettlementReopening, recordReopening bool) {
	included := event.Code != nil
	r.UnknownBroadcast = false
	r.Interrupted = false
	attempts := 0
	if included {
		r.Hashes = append(r.Hashes[:1], event.Hash)
		attempts++
	}
	for _, earlier := range r.Reopenings {
		if earlier.Code != nil {
			attempts++
		}
	}
	switch {
	case included && *event.Code == 0:
		r.Retries = &attempts
		r.Message = "settlement broadcast confirmed by the signer index"
	case included && attempts >= workloadbudget.PricedSettlements:
		r.Retries = &attempts
		r.Message = workloadbudget.SettlementLimitReached
	default:
		if recordReopening {
			// A run of absent windows needs only its newest proof height. Keep
			// every indexed failure to verify its fee again before signing.
			for n := len(r.Reopenings); event.Code == nil && n > 0 && r.Reopenings[n-1].Code == nil; n-- {
				r.Reopenings = r.Reopenings[:n-1]
			}
			r.Reopenings = append(r.Reopenings, event)
		}
		r.Hashes = r.Hashes[:1]
		r.Retries = new(0)
		r.Message = workloadbudget.DeferredSettlement + "signed window expired without a successful settlement"
	}
}

func (g *gateway) retrySettlement(dir, id string, prior workloadReply, until int64) (workloadReply, error) {
	var doc settlementDocument
	if prior.Status != 200 {
		return prior, nil
	}
	if err := json.Unmarshal(prior.Body, &doc); err != nil {
		return workloadReply{}, err
	}
	r := doc.Workload
	_, canRetry := workloadbudget.SettlementAttempts(r.Message, r.Retries)
	if !canRetry || !doc.validFor(id) || r.Interrupted || r.UnknownBroadcast || len(r.Hashes) != 1 {
		return prior, nil
	}
	reservation, err := g.payer.reserveSettlement(filepath.Dir(dir), r, until, nil)
	if err != nil {
		return workloadReply{}, err
	}
	m := &txMeter{
		workloadID: id, openUntil: r.OpenUntil, debitUntil: r.DebitUntil,
		primary: r.Miner, drawTime: r.DrawTime, firstTokenAt: r.FirstTokenAt,
		inputTokens: r.InputTokens, outputTokens: r.OutputTokens, tokensPerSecond: r.TokensPerSecond,
		delivery:    &privateDelivery{Model: doc.Model, Answer: doc.Choices[0].Message.Content, Opening: r},
		reservation: &reservation, retryUntil: until,
	}
	out, err := g.payer.settleMetered(id, reservation.Fee, g.cfg.paidClient, settleThreshBps, m)
	if err != nil {
		return workloadReply{}, err
	}
	// The durable intent remains conservative until the completed reply replaces it.
	records := m.records()
	if len(records) == 1 && records[0].class == txNotSent {
		m.debitUntil = r.DebitUntil
	}
	r.Message = out.Reason
	reply, err := m.delivery.reply(m, r)
	if err != nil {
		return workloadReply{}, err
	}
	return reply, storeReply(dir, reply)
}
