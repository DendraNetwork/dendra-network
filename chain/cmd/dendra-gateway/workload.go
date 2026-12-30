package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// The private driver supplies its durable job ID and the maximum amounts it reserved.
// The gateway independently reads the floor. A different gateway version has no such route.
const workloadPath = "/internal/workload/chat/completions"
const privateOpeningBlocks = 2 // Leave one inclusion block if signing crosses a block boundary.

var workloadID = regexp.MustCompile("^w[0-9a-f]{32}$")

type workloadReceipt struct {
	Reopenings []workloadobs.SettlementReopening `json:"settlement_reopenings,omitempty"`

	RequestedModel   string   `json:"requested_model,omitempty"`
	Model            string   `json:"model,omitempty"`
	DebitUntil       int64    `json:"debit_until_height,omitempty"`
	OpenUntil        int64    `json:"open_until_height,omitempty"`
	OpeningUnknown   bool     `json:"opening_unknown,omitempty"`
	Interrupted      bool     `json:"interrupted,omitempty"`
	Hashes           []string `json:"debit_hashes,omitempty"`
	UnknownBroadcast bool     `json:"unidentified_broadcast,omitempty"`

	ChainCode       *int64     `json:"chain_code,omitempty"`
	FirstTokenAt    *time.Time `json:"first_token_at,omitempty"`
	InputTokens     *int64     `json:"input_tokens,omitempty"`
	OutputTokens    *int64     `json:"output_tokens,omitempty"`
	TokensPerSecond *float64   `json:"tokens_per_second,omitempty"`

	NoDebit  bool       `json:"no_debit,omitempty"`
	JobID    string     `json:"job_id"`
	Refused  bool       `json:"opening_refused,omitempty"`
	Unsent   bool       `json:"not_broadcast,omitempty"`
	Message  string     `json:"message,omitempty"`
	DrawTime *time.Time `json:"draw_observed_at,omitempty"`
	Miner    string     `json:"miner_id,omitempty"`
	Retries  *int       `json:"settlement_retries,omitempty"`
}

func (g *gateway) runWorkload(r *http.Request, msgs []chatMessage, model string, limit int64) (string, outcome, workloadReceipt) {
	id := r.Header.Get("X-Dendra-Job")
	receipt := workloadReceipt{JobID: id}
	refuse := func(message string) (string, outcome, workloadReceipt) {
		receipt.Refused, receipt.Unsent, receipt.Message = true, true, message
		return "Opening refused", outcome{fail: &failureMark{http: 409, code: "opening_refused"}}, receipt
	}
	if limit < workloadbudget.MinOutputTokens || limit > workloadbudget.MaxOutputTokens {
		return refuse("unsupported workload output limit")
	}
	fee, err := strconv.ParseInt(r.Header.Get("X-Dendra-Fee"), 10, 64)
	if err != nil || fee <= 0 || fee > g.cfg.fee || r.Header.Get("X-Dendra-Gas") != strconv.FormatInt(g.cfg.gasReserve, 10) || !workloadID.MatchString(id) {
		return refuse("invalid job ID, escrow or gas reservation")
	}
	engine, ok := g.jobs.(pricedRunner)
	if !ok {
		return refuse("workload engine unavailable")
	}
	enforced, err := engine.registryEnforced()
	if err != nil || !enforced {
		return refuse("the model registry is unavailable or disabled")
	}
	prompt := messagesToPrompt(msgs)
	// The driver may pay a miner more than the quote; the escrow ceiling above bounds it.
	requested := model
	quote := func() (int64, error) {
		models, err := engine.workModelInfo()
		if err != nil {
			return 0, errors.New("the registry floor is unavailable")
		}
		for _, m := range models {
			if !m.accepts(requested) {
				continue
			}
			quoted, priced := questionFee(promptTokens(prompt), limit, m)
			if receipt.Model != "" && receipt.Model != m.id {
				return 0, fmt.Errorf("the registry now selects %q instead of the quoted %q, request a fresh quote", m.id, receipt.Model)
			}
			if priced && quoted > fee {
				return 0, fmt.Errorf("reserved %d udndr for %q, the quote is %d udndr, request a fresh reservation", fee, m.id, quoted)
			}
			if priced && m.quoteHeight > 0 && m.quoteHeight <= math.MaxInt64-privateOpeningBlocks {
				model = m.id
				return m.quoteHeight + privateOpeningBlocks, nil
			}
		}
		if retiredUnread(models) && !slices.ContainsFunc(models, func(m modelInfo) bool { return m.accepts(requested) }) {
			return 0, errors.New(retiredUnreadMsg(requested, models))
		}
		return 0, errors.New("the reserved escrow is below the active text model quote")
	}
	if _, err := quote(); err != nil {
		return refuse(err.Error())
	}
	receipt.Model = model
	if model != requested {
		receipt.RequestedModel = requested
	}
	meter := &txMeter{workloadID: id, openingQuote: quote, requestedModel: receipt.RequestedModel}
	meter.screen = g.workloadScreen(r)
	if err := g.payer.reserveWorkload(meter, fee); err != nil {
		return refuse(err.Error())
	}
	result, err := engine.quickPriced(prompt, fee, limit, g.cfg.paidClient, model, g.cfg.timeout, meter)
	meter.updateReceipt(&receipt)
	if errors.Is(err, errPrivateOutput) {
		receipt.Message = err.Error()
		return "Content refused", outcome{fail: &failureMark{http: 403, code: "illegal_content"}}, receipt
	}
	if errors.Is(err, errWaitingForAnswer) {
		return "Waiting for primary answer", outcome{fail: &failureMark{http: 202, code: "waiting_result"}}, receipt
	}
	if err != nil {
		var before *beforeEscrowError
		if len(meter.records()) == 0 && errors.As(err, &before) {
			return refuse(err.Error())
		}
		receipt.Message = err.Error()
	} else if result != nil {
		receipt.Message = result.Err
		if receipt.Message == "" && result.Settle != nil && !result.Settle.Settled {
			receipt.Message = result.Settle.Reason
		}
	}
	if receipt.Refused {
		return "Opening refused", outcome{fail: &failureMark{http: 409, code: "opening_refused"}}, receipt
	}
	if err != nil || result == nil || result.Answer == nil || result.Err != "" {
		return "No workload answer", outcome{fail: &failureMark{http: 502, code: "no_result"}, res: result}, receipt
	}
	return *result.Answer, outcome{res: result}, receipt
}

func (meter *txMeter) updateReceipt(receipt *workloadReceipt) {
	if meter.requestedModel != "" {
		receipt.RequestedModel = meter.requestedModel
	}
	receipt.OpenUntil = meter.openUntil
	receipt.DebitUntil = meter.debitUntil
	receipt.FirstTokenAt, receipt.InputTokens, receipt.OutputTokens = meter.firstTokenAt, meter.inputTokens, meter.outputTokens
	receipt.TokensPerSecond = meter.tokensPerSecond
	receipt.DrawTime, receipt.Miner = meter.drawTime, meter.primary
	settlements := 0
	for _, rec := range meter.records() {
		switch rec.class {
		case txIncludedFailed, txIncludedOK, txUnknown:
			if reTxHash.MatchString(rec.hash) {
				if !slices.Contains(receipt.Hashes, rec.hash) {
					receipt.Hashes = append(receipt.Hashes, rec.hash)
				}
			} else {
				receipt.UnknownBroadcast = true
			}
		}
		if rec.sub == "settle-semantic" && rec.class != txNotSent && rec.class != txCheckRefused {
			settlements++
		}
		if rec.sub == "open-job" {
			receipt.OpeningUnknown = rec.class == txUnknown
			receipt.ChainCode = rec.code
			receipt.Refused = rec.class == txNotSent || rec.class == txCheckRefused || rec.class == txIncludedFailed
			receipt.Unsent = rec.class == txNotSent
			receipt.NoDebit = rec.class == txCheckRefused
		}
	}
	retries := max(0, settlements-1)
	if meter.retryUntil > 0 {
		retries = settlements
	}
	receipt.Retries = &retries
}

// A process that dies during a CLI call leaves the last possible debit height in
// its journal. The signer holds the journal lock until every call has returned.
func (m *txMeter) persistDeadline(home string) error {
	if m.legacy != nil {
		dir := filepath.Join(home, "workload-receipts", m.workloadID)
		return storeJournalJSON(dir, "acknowledged-settlement", m.legacy)
	}
	intent := workloadReceipt{JobID: m.workloadID, Interrupted: true, OpenUntil: m.openUntil, DebitUntil: m.debitUntil, Message: "private gateway interrupted during dispatch"}
	if m.delivery != nil {
		reply, err := m.delivery.reply(m, intent)
		if err != nil {
			return err
		}
		return storeReply(filepath.Join(home, "workload-receipts", m.workloadID), reply)
	}
	body, err := json.Marshal(map[string]any{"workload": intent, "error": map[string]string{"code": "dispatch_interrupted"}})
	if err != nil {
		return err
	}
	return storeReply(filepath.Join(home, "workload-receipts", m.workloadID), workloadReply{410, body})
}

// Read the authorization under the account lock after any wait for a committed block.
func (c *chainClient) privateSigningDeadline(op string, m *txMeter) (head, deadline int64, err error) {
	switch op {
	case "open-job":
		quote, err := m.openingQuote()
		if err != nil {
			return 0, 0, err
		}
		if quote <= privateOpeningBlocks {
			return 0, 0, fmt.Errorf("opening deadline %d must be above %d; refresh the registry quote", quote, privateOpeningBlocks)
		}
		return quote - privateOpeningBlocks, quote, nil
	case "settle-semantic":
		if m.openUntil <= 1 || m.legacy == nil && (m.delivery == nil || m.delivery.Answer == "") {
			return 0, 0, errors.New("missing private settlement reservation")
		}
		height := answerHeight(c.currentRegistry())
		window := int64(workloadbudget.SettlementBlocks)
		if m.retryUntil > 0 {
			window = workloadbudget.LateSettlementBlocks
		}
		if height <= 0 || height > math.MaxInt64-window {
			return 0, 0, errors.New(workloadbudget.DeferredSettlement + "missing private settlement height")
		}
		deadline = height + window
		if m.retryUntil > 0 {
			if height >= m.retryUntil {
				return 0, 0, fmt.Errorf("%slate settlement authorization has expired: registry height %d, authorized until %d; the driver re-authorizes after height %d",
					workloadbudget.DeferredSettlement, height, m.retryUntil, m.retryUntil)
			}
			deadline = min(deadline, m.retryUntil)
		}
		return height, deadline, nil
	}
	return 0, 0, errors.New("unsupported private transaction")
}

func (m *txMeter) persistSigningDeadline(op, home string, until int64) error {
	if op == "open-job" {
		m.openUntil = until
	}
	m.debitUntil = max(m.openUntil, m.debitUntil, until)
	return m.persistDeadline(home)
}
