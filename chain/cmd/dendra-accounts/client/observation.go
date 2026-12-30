package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/modelname"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/revealmark"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

type textAdapter struct{}

var chainCode = regexp.MustCompile(`(?i)\bcode[: =]+([0-9]+)\b`)

func (textAdapter) send(ctx context.Context, w *workload, j *workloadobs.Job) *int64 {
	body, _ := json.Marshal(map[string]any{"model": j.Model, "max_tokens": j.MaxTokens, "messages": []map[string]string{{"role": "user", "content": j.Prompt}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.gateway+"/internal/workload/chat/completions", bytes.NewReader(body))
	if err != nil {
		j.Error = err.Error()
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+w.cfg.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dendra-Job", j.JobID)
	req.Header.Set("X-Dendra-Journal", j.Journal)
	req.Header.Set("X-Dendra-Fee", strconv.FormatInt(j.Fee, 10))
	req.Header.Set("X-Dendra-Gas", strconv.FormatInt(w.cfg.gas, 10))
	j.Time = w.now().UTC()
	stage := j.Stages["send"]
	stage.Time = &j.Time
	j.Stages["send"] = stage
	start := time.Now()
	defer func() { v := float64(time.Since(start)) / float64(time.Millisecond); j.GatewayMS = &v }()
	resp, err := w.http.Do(req)
	if err != nil {
		j.Error = "gateway request: " + strings.ReplaceAll(err.Error(), w.cfg.apiKey, "<key>")
		return nil
	}
	defer resp.Body.Close()
	return w.decodeReply(j, resp)
}

func waitingStatus(status string) string {
	switch status {
	case "signer active", "job active", "opening receipt unavailable", "waiting for primary answer":
		return "HTTP 202: " + status
	default:
		return "HTTP 202: missing or unknown waiting status; check the gateway receipt"
	}
}

type gatewayReply struct {
	Status  string
	Model   string
	Choices []struct{ Message struct{ Content *string } }
	Code    string
	Error   json.RawMessage
	Dendra  *struct {
		RequestedModel string   `json:"requested_model"`
		JobID          string   `json:"job_id"`
		Cost           *int64   `json:"cost_udndr"`
		TPS            *float64 `json:"tokens_per_second"`
		Miner          *string  `json:"miner_id"`
	}
	Workload *struct {
		Model      string                            `json:"model"`
		Reopenings []workloadobs.SettlementReopening `json:"settlement_reopenings"`

		FirstTokenAt     *time.Time `json:"first_token_at"`
		InputTokens      *int64     `json:"input_tokens"`
		OutputTokens     *int64     `json:"output_tokens"`
		DebitUntil       int64      `json:"debit_until_height"`
		OpenUntil        int64      `json:"open_until_height"`
		OpeningUnknown   bool       `json:"opening_unknown"`
		Interrupted      bool       `json:"interrupted"`
		Hashes           []string   `json:"debit_hashes"`
		UnknownBroadcast bool       `json:"unidentified_broadcast"`
		JobID            string     `json:"job_id"`
		Refused          bool       `json:"opening_refused"`
		ChainCode        *uint32    `json:"chain_code"`
		TPS              *float64   `json:"tokens_per_second"`
		NoDebit          bool       `json:"no_debit"`
		Unsent           bool       `json:"not_broadcast"`
		Message          string
		DrawTime         *time.Time `json:"draw_observed_at"`
		Miner            string     `json:"miner_id"`
		Retries          *int       `json:"settlement_retries"`
	}
}

// The gateway's reported price belongs in the reply archive. The budget reads indexed debits.
func (w *workload) decodeReply(j *workloadobs.Job, resp *http.Response) *int64 {
	j.HTTPStatus = resp.StatusCode
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil || len(raw) > maxAnswerBytes {
		j.Error = "incomplete gateway response"
		return nil
	}

	var doc gatewayReply
	if err = json.Unmarshal(raw, &doc); err != nil {
		j.Error = fmt.Sprintf("HTTP %d: invalid gateway JSON", resp.StatusCode)
		return nil
	}
	if resp.StatusCode == http.StatusAccepted && doc.Workload == nil && len(doc.Error) == 0 {
		j.GatewayReceipt = false
		j.Error = waitingStatus(doc.Status)
		return nil
	}
	if doc.Workload != nil {
		if doc.Workload.JobID != j.JobID {
			j.Error = "private receipt has a different job ID"
			return nil
		}
		w.applyGatewayReceipt(j, &doc)
	}
	if resp.StatusCode != http.StatusOK {
		w.recordGatewayError(j, &doc)
		return nil
	}
	// The reservation stays under the ID that held it. A replacement must
	// identify that request and agree with the opening receipt on the served ID.
	replaced := doc.Dendra != nil && j.Model != "" && doc.Dendra.RequestedModel == j.Model &&
		doc.Workload != nil && doc.Workload.Model == doc.Model && modelname.ValidID(doc.Model)
	if doc.Workload == nil || (doc.Model != j.Model && !replaced) || doc.Dendra == nil ||
		doc.Dendra.JobID != j.JobID || len(doc.Choices) == 0 || doc.Choices[0].Message.Content == nil {
		j.Error = "incomplete or mismatched workload answer"
		return nil
	}
	j.Answer = doc.Choices[0].Message.Content
	if t := doc.Dendra.TPS; t != nil && *t >= 0 {
		j.TokensPerSecond = t
	}
	if j.MinerID == "" && doc.Dendra.Miner != nil {
		j.MinerID = *doc.Dendra.Miner
	}
	n := utf8.RuneCountInString(*j.Answer)
	j.AnswerChars = &n
	match := answerGiven(*j.Answer)
	j.Match = &match
	return doc.Dendra.Cost
}

func (w *workload) applyGatewayReceipt(j *workloadobs.Job, doc *gatewayReply) {
	r := doc.Workload
	j.DebitUntil, j.OpenUntil, j.OpeningUnknown = max(j.DebitUntil, r.DebitUntil), r.OpenUntil, r.OpeningUnknown
	j.ChainCode = r.ChainCode
	j.FirstTokenAt, j.InputTokens, j.OutputTokens = r.FirstTokenAt, r.InputTokens, r.OutputTokens
	if j.FinishedAt == nil && j.HTTPStatus != 202 {
		end := w.now().UTC()
		j.FinishedAt = &end
	}
	if r.TPS != nil && *r.TPS >= 0 {
		j.TokensPerSecond = r.TPS
	}
	var lastProof int64
	if n := len(j.Reopenings); n > 0 {
		lastProof = j.Reopenings[n-1].Head
	}
	for _, event := range r.Reopenings {
		if event.Head <= lastProof {
			continue
		}
		w.logf("job %s settlement reopened at height %d after timeout %d (hash %s)", j.JobID, event.Head, event.Until, event.Hash)
	}
	j.Reopenings = r.Reopenings
	j.Hashes = r.Hashes
	j.UnknownBroadcast = r.UnknownBroadcast
	j.Interrupted = r.Interrupted
	j.GatewayReceipt = j.HTTPStatus != http.StatusAccepted
	j.MinerID, j.Retries = r.Miner, r.Retries
	if r.Refused || j.HTTPStatus == 200 {
		j.OpeningRefused = &r.Refused
	}
	j.NoDebit = r.Refused && r.NoDebit && j.HTTPStatus == 409
	j.NotBroadcast = r.Refused && r.Unsent && j.HTTPStatus == 409
	if r.DrawTime != nil {
		j.Stages["draw_observed"] = workloadobs.Stage{Time: r.DrawTime}
	}
	j.Error = strings.ReplaceAll(r.Message, w.cfg.apiKey, "<key>")
}

func (w *workload) recordGatewayError(j *workloadobs.Job, doc *gatewayReply) {
	var detail struct{ Code, Message string }
	_ = json.Unmarshal(doc.Error, &detail)
	j.ErrorCode = detail.Code
	if j.ErrorCode == "" {
		j.ErrorCode = doc.Code
	}
	if detail.Message == "" {
		_ = json.Unmarshal(doc.Error, &detail.Message)
	}
	if j.Error == "" {
		j.Error = strings.ReplaceAll(detail.Message, w.cfg.apiKey, "<key>")
	}
	j.Error = fmt.Sprintf("HTTP %d: %s", j.HTTPStatus, j.Error)
	if match := chainCode.FindStringSubmatch(j.Error); j.ChainCode == nil && len(match) == 2 {
		if n, err := strconv.ParseUint(match[1], 10, 32); err == nil {
			code := uint32(n)
			j.ChainCode = &code
		}
	}
}

func hasAnswer(j *workloadobs.Job) bool {
	return j.Answer != nil && *j.Answer != ""
}

func (w *workload) measureRPC(ctx context.Context, j *workloadobs.Job) {
	ctx, done := context.WithTimeout(ctx, 3*time.Second)
	defer done()
	req, err := http.NewRequestWithContext(ctx, "GET", w.cfg.rpc+"/status", nil)
	if err != nil {
		return
	}
	at := time.Now()
	res, err := w.http.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	var doc struct {
		Result struct {
			Sync struct {
				Height json.Number `json:"latest_block_height"`
			} `json:"sync_info"`
		}
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&doc) != nil {
		return
	}
	h, err := doc.Result.Sync.Height.Int64()
	if err != nil || h < 1 {
		return
	}
	ms := float64(time.Since(at)) / float64(time.Millisecond)
	j.RPCMS = &ms
	j.Stages["send"] = workloadobs.Stage{Height: h}
}

func observedStage(r receipt, height int64) workloadobs.Stage {
	stage := workloadobs.Stage{Time: &r.Time, Height: height}
	if r.revealMiner != "" {
		stage.Evidence = "epoch_marker"
	}
	return stage
}

func mark(j *workloadobs.Job, name string, r receipt) {
	h, _ := r.Height.Int64()
	if r.Time.IsZero() || h < 1 {
		return
	}
	if old, ok := j.Stages[name]; !ok || old.Height > h {
		j.Stages[name] = observedStage(r, h)
	}
}

func appendDebit(j *workloadobs.Job, r receipt, message, address string) error {
	amount, err := r.Debit(address)
	if err != nil {
		return err
	}
	height, _ := r.Height.Int64()
	debit := workloadobs.Debit{Hash: r.Hash, Code: *r.Code, Height: height, Time: r.Time, Message: message, Amount: amount}
	if *r.Code != 0 {
		debit.Error = r.RawLog
	}
	j.Debits = append(j.Debits, debit)
	return nil
}

func admissionDay(j *workloadobs.Job) string {
	if j.BudgetDay != "" {
		return j.BudgetDay
	}
	return j.Time.UTC().Format(time.DateOnly) // Checkpoints written before the admission day was recorded.
}

// An in-flight request holds quota until its outcome is checkpointed.
func (s *state) countQuestion() {
	if !s.QuotaHeld {
		return
	}
	if s.Day == admissionDay(s.Active) {
		s.Questions++
		u := s.Use[s.Active.Model]
		u.Turns++
		s.Use[s.Active.Model] = u
	}
	s.QuotaHeld = false
}

// Replace the maximum held for this admission with its observed cost.
func (s *state) finishSlot(cost int64, refused bool) {
	j := s.Active
	if s.Day == admissionDay(j) {
		u := s.Use[j.Model]
		u.Reserved += cost - s.Reservation
		if refused && !s.QuotaHeld {
			s.Questions--
			u.Turns--
		}
		if refused {
			s.LastRefused = j.Model
			u.Refused++
		}
		s.Use[j.Model] = u
	}
	if !refused {
		s.countQuestion()
	}
	s.QuotaHeld = false
	s.Ack = j.JobID
	s.Active = nil
	s.Pending = ""
	s.Reservation = 0
	s.Declaration = nil
	s.DeclarationGas = 0
	s.SeenBlocks, s.SeenHeight = 0, 0
	s.SettlementGas = 0
	s.SettlementHold = ""
}

// The pinned spender index supplies the signer, inclusion height and actual debit.
// A failed single-message opening rolls back escrow. Its only spend is the ante fee.
func confirmedGasOnlyOpening(j *workloadobs.Job, h history) bool {
	// The gateway can also lose the inclusion result while retaining its hash.
	if j.HTTPStatus != http.StatusConflict && !(j.OpeningUnknown && j.HTTPStatus == http.StatusBadGateway) {
		return false
	}
	if !j.GatewayReceipt || j.UnknownBroadcast || j.Interrupted || j.NotBroadcast || j.NoDebit ||
		len(j.Hashes) != 1 || len(h.receipts) != 1 || len(j.Debits) != 1 ||
		j.OpenUntil <= 1 || j.DebitUntil < j.OpenUntil || h.head <= j.DebitUntil {
		return false
	}
	r, d := h.receipts[0], j.Debits[0]
	if len(r.Tx.Body.Messages) != 1 || d.Message != "/dendra.jobs.v1.MsgOpenJob" ||
		!strings.EqualFold(d.Hash, j.Hashes[0]) || d.Code == 0 || (j.ChainCode != nil && *j.ChainCode != d.Code) {
		return false
	}
	spends := 0
	for _, e := range r.Events {
		if e.Type == "" {
			return false
		}
		if e.Type == "coin_spent" {
			spends++
		}
	}
	return spends == 1
}

// A timeout can be included before the ante handler deducts fees. Such a failure
// has a hash but never enters the spender index. Read the actual inclusion.
func (w *workload) confirmedUnpaidOpening(ctx context.Context, address string, j *workloadobs.Job, head int64) bool {
	if !j.GatewayReceipt || j.HTTPStatus != http.StatusConflict || j.UnknownBroadcast || j.Interrupted || j.OpeningUnknown || j.NotBroadcast || j.NoDebit ||
		len(j.Hashes) != 1 || !hashPattern.MatchString(j.Hashes[0]) || j.OpenUntil <= 1 || j.DebitUntil < j.OpenUntil || head <= j.DebitUntil {
		return false
	}
	var tx struct {
		Result receipt `json:"tx_response"`
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := w.getAt(ctx, "/cosmos/tx/v1beta1/txs/"+j.Hashes[0], head, &tx); err != nil {
		return false
	}
	r := tx.Result
	height, err := r.Height.Int64()
	if err != nil || height < 1 || height > head || !strings.EqualFold(r.Hash, j.Hashes[0]) || r.Code == nil || *r.Code == 0 ||
		(j.ChainCode != nil && *r.Code != *j.ChainCode) || len(r.Tx.Body.Messages) != 1 || r.Events == nil {
		return false
	}
	m := r.Tx.Body.Messages[0]
	if m.Type != "/dendra.jobs.v1.MsgOpenJob" || m.Creator != address || m.JobID != j.JobID {
		return false
	}
	for _, event := range r.Events {
		if event.Type == "" || event.Type == "coin_spent" {
			return false
		}
	}
	j.ChainCode = r.Code
	return true
}

// A pending answer can take a whole settlement to return. Leave the slot
// reserved on disk while other workers use the checkpoint. Read their changes
// before taking the next budget snapshot, and discard a reply for a changed slot.
func (w *workload) pendingReceipt(ctx context.Context, s *state, path string) (*http.Response, error) {
	j := s.Active
	if j == nil || j.GatewayReceipt || j.HTTPStatus != http.StatusAccepted || s.Unarchived != nil || s.SettlementHold != "" {
		return nil, nil
	}
	if err := saveState(path, *s); err != nil {
		return nil, err
	}
	w.mu.Unlock()
	resp, err := w.receiptRequest(ctx, "reconcile", j.JobID, s.Journal)
	if err == nil {
		var raw []byte
		raw, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	w.mu.Lock()
	if err != nil {
		return nil, fmt.Errorf("job %s has no complete gateway receipt: %w; retry reconciliation", j.JobID, err)
	}
	current, err := loadWorker(path, s.worker)
	if err != nil {
		return nil, err
	}
	if current.Address != s.Address || !reflect.DeepEqual(current.jobSlot, s.jobSlot) {
		return nil, fmt.Errorf("worker %d now holds job %q with %d udndr, expected unchanged job %q with %d udndr; reload the checkpoint", s.worker, current.Pending, current.Reservation, s.Pending, s.Reservation)
	}
	*s = current
	return resp, nil
}

func (w *workload) reconcile(ctx context.Context, s *state, h history) error {
	j := s.Active
	expiredSettlement := j.HTTPStatus == http.StatusOK && h.head > j.DebitUntil && (j.Interrupted || workloadbudget.SettlementRefusedAtCheckTx(j.Error) || workloadbudget.SettlementBroadcast(j.Error) || j.Error == workloadbudget.LegacySettlementLimit)
	if !j.GatewayReceipt || expiredSettlement {
		resp, err := w.receiptRequest(ctx, "reconcile", j.JobID, s.Journal)
		if err == nil {
			defer resp.Body.Close()
			return w.applyReconciliation(ctx, s, h, resp)
		}
	}
	return w.applyReconciliation(ctx, s, h, nil)
}

func (w *workload) applyReconciliation(ctx context.Context, s *state, h history, resp *http.Response) error {
	j := s.Active
	hadAnswer := hasAnswer(j) || j.Stages["settle"].Height > 0

	waiting, err := w.readRecoveryReply(s, resp)
	if err != nil {
		return err
	}
	// A terminal payment must also account for every earlier included failure.
	if len(j.Reopenings) > 0 {
		if len(j.Hashes) == 0 {
			return errors.New("missing opening hash after settlement recovery")
		}
		if _, ok := h.indexed.SettlementTail(j.JobID, j.Hashes[0], j.OpenUntil, j.Reopenings); !ok {
			return errors.New("signer history does not confirm the settlement reopening")
		}
	}
	opening := h.indexed.Openings[j.JobID]
	refunded := opening.Hash != "" && s.Refunds[opening.Hash] > 0
	paidElsewhere := opening.Paid()
	closedAfterDeadline := j.GatewayReceipt && (h.settled || refunded || paidElsewhere) && j.OpenUntil > 1 && j.DebitUntil >= j.OpenUntil && h.head > j.DebitUntil

	if err := applyIndexedDebits(s, h, closedAfterDeadline); err != nil {
		return err
	}
	// An indexed opening proves escrow even if the gateway lost the delivery acknowledgement.
	if j.GatewayReceipt && j.HTTPStatus == http.StatusGone && j.Interrupted && j.ErrorCode == "dispatch_interrupted" &&
		opening.Hash != "" && !h.settled && !paidElsewhere {
		j.ErrorCode = "opened_delivery_unknown"
		w.logf("job %s recorded as %s after the gateway interrupted dispatch", j.JobID, j.ErrorCode)
	}

	terminal, refusedHash := w.canReleaseJob(ctx, s, h, refunded, closedAfterDeadline)
	if terminal {
		if refunded {
			h.cost -= opening.Fee
			j.Stages["refund_observed"] = workloadobs.Stage{Height: s.Refunds[opening.Hash]}
		}
		if paidElsewhere {
			s.rememberPayment(j, opening, h)
		}
		j.Cost = &h.cost
		if j.FinishedAt == nil {
			end := w.now().UTC()
			j.FinishedAt = &end
		}
	}
	if start := j.Stages["open"].Height; start > 0 {
		stop := h.head
		if settle := j.Stages["settle"].Height; settle > stop {
			stop = settle
		}
		if err := w.readStages(ctx, j, start, stop); err != nil {
			j.ScanError = err.Error()
		} else {
			j.ScanError = ""
		}
	}
	w.seeAge(&s.jobSlot, opening.Height, h.head)
	detached := !terminal && !refusedHash && opening.State == "open" && opening.Height > 0 &&
		opening.Height == j.Stages["open"].Height && w.cfg.unservedBlocks > 0 &&
		!s.jobSlot.declarationInFlight(h.head) && w.unservedAt(ctx, j, h.head, s.SeenBlocks, waiting)

	if detached {
		w.detachJob(s, h)
	}
	if err := w.put(ctx, j); err != nil {
		return err
	}
	answered := hasAnswer(j) || h.settled || paidElsewhere
	refused := j.OpeningRefused != nil && *j.OpeningRefused
	if !hadAnswer {
		if answered {
			s.clearSilentQuestion(j)
		} else if !refused && (detached || terminal && refunded) {
			s.recordSilentQuestion(j)
		}
	}
	if terminal || detached {
		s.finishSlot(h.cost, refused)
		if detached {
			s.Ack = ""
		}
	}
	return nil
}

func (w *workload) readRecoveryReply(s *state, resp *http.Response) (bool, error) {
	j := s.Active
	var reportedCost *int64
	waiting := false
	if resp != nil {
		j.RecoveryReads++
		switch resp.StatusCode {
		case http.StatusPreconditionFailed:
			s.SettlementHold = "private journal generation differs from checkpoint"
		case http.StatusAccepted:
			var doc struct{ Status string }
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
			if err != nil || len(raw) > 1024 || len(raw) != 0 && json.Unmarshal(raw, &doc) != nil {
				return false, fmt.Errorf("job %s received an invalid HTTP 202 reply, expected a waiting status in at most 1024 bytes; retry reconciliation", j.JobID)
			}
			waiting = doc.Status == "waiting for primary answer"
			if j.HTTPStatus == http.StatusAccepted {
				j.Error = waitingStatus(doc.Status)
			}
		case http.StatusNotFound, http.StatusServiceUnavailable:
			// Neither status supplies a receipt.
		default:
			if j.TransportError == "" {
				j.TransportError = j.Error
			}
			reportedCost = w.decodeReply(j, resp)
			if s.SettlementHold == workloadbudget.LegacySettlementLimit && strings.HasPrefix(j.Error, workloadbudget.DeferredSettlement) {
				s.SettlementHold = ""
			}
		}
	}
	if s.AwaitingReply && j.GatewayReceipt {
		s.Unarchived = archivedJob(j, j.Time, reportedCost)
		s.AwaitingReply = false
	}
	if j.Error == workloadbudget.SettlementLimitReached {
		s.SettlementHold = j.Error
	}

	return waiting, nil
}

func applyIndexedDebits(s *state, h history, closedAfterDeadline bool) error {
	j := s.Active
	j.Debits = nil
	for _, r := range h.receipts {
		for _, m := range r.Tx.Body.Messages {
			if m.JobID != j.JobID || m.Creator != s.Address {
				continue
			}
			if err := appendDebit(j, r, m.Type, s.Address); err != nil {
				return err
			}
			switch m.Type {
			case "/dendra.jobs.v1.MsgOpenJob":
				refused := *r.Code != 0
				// A conflicting refusal holds the slot until the funded job closes and its debit window ends.
				if j.OpeningRefused == nil || refused || closedAfterDeadline {
					j.OpeningRefused = &refused
				}
				if refused {
					if j.ChainCode == nil {
						j.ChainCode = r.Code
					}
					j.Error = r.RawLog
					j.ErrorCode = "opening_refused"
				} else {
					s.countQuestion()
					mark(j, "open", r)
					var fee json.Number
					_ = json.Unmarshal(m.Fee, &fee)
					if n, err := fee.Int64(); err == nil && n > 0 {
						j.Escrow = &n
					}
				}
			case "/dendra.jobs.v1.MsgSettleSemantic":
				if *r.Code == 0 {
					mark(j, "settle", r)
				}
			}
		}
	}
	return nil
}

func (w *workload) canReleaseJob(ctx context.Context, s *state, h history, refunded, closedAfterDeadline bool) (terminal, refusedHash bool) {
	j := s.Active
	opening := h.indexed.Openings[j.JobID]
	terminal = h.settled || ((j.NotBroadcast || j.NoDebit) && len(h.receipts) == 0)
	seen := map[string]bool{}
	for _, d := range j.Debits {
		seen[strings.ToUpper(d.Hash)] = true
	}
	for _, hash := range j.Hashes {
		if !seen[strings.ToUpper(hash)] {
			terminal = false
		}
	}
	terminal = terminal && j.GatewayReceipt && !j.UnknownBroadcast
	// A refused opening with a reported hash needs affirmative chain evidence.
	// Confirm either the indexed gas charge or an inclusion without a debit.
	refusedHash = j.OpeningRefused != nil && *j.OpeningRefused && len(j.Hashes) > 0
	if refusedHash {
		terminal = opening.Hash == "" && j.Stages["open"].Height == 0 &&
			(confirmedGasOnlyOpening(j, h) || len(h.receipts) == 0 && w.confirmedUnpaidOpening(ctx, s.Address, j, h.head))
	} else if j.GatewayReceipt && (j.OpeningUnknown || j.Interrupted) && j.OpenUntil > 1 &&
		h.head > j.OpenUntil && len(h.receipts) == 0 && j.Stages["open"].Height == 0 {
		// No transaction bearing this signed timeout can still open the job. The complete
		// signer sequence has no debit for it. Settlement requires a successful opening.
		terminal = true
		refused := true
		j.OpeningRefused = &refused
		if j.Error == "" {
			j.Error = "opening expired without an indexed debit"
		}
	} else if closedAfterDeadline {
		// A signed timeout ends exposure to a late debit. An indexed opening still
		// occupies a worker until its settlement or refund becomes visible.
		terminal = true
	}
	// The expiry marker proves the escrow can never be settled. Wait out any
	// authorized declaration fee and any known signed debit using the complete signer index.
	if refunded && h.head > j.DebitUntil && !h.settled {
		terminal = true
	}
	if s.jobSlot.declarationInFlight(h.head) {
		included := slices.ContainsFunc(h.receipts, func(r receipt) bool {
			at, _ := r.Height.Int64()
			return at > s.Declaration.Height && r.Code != nil && *r.Code == 0 && r.IsDeclaration()
		})
		terminal = terminal && included
	}

	return terminal, refusedHash
}

func (w *workload) detachJob(s *state, h history) {
	j := s.Active
	opening := h.indexed.Openings[j.JobID]
	j.Stages["unserved_observed"] = workloadobs.Stage{Height: h.head, Time: &h.indexed.Time}
	if s.Detached == nil {
		s.Detached = map[string]*workloadobs.Job{}
	}
	if j.Journal == "" {
		j.Journal = s.Journal
	}
	s.Detached[j.JobID] = j
	if s.Declaration != nil {
		if s.DetachedDeclarations == nil {
			s.DetachedDeclarations = map[string]workloadbudget.DeclarationAttempt{}
		}
		s.DetachedDeclarations[j.JobID] = *s.Declaration
	}
	w.logf("job %s left its worker at height %d: no primary commit after %d blocks", j.JobID, h.head, h.head-opening.Height)
}

// seeAge adds the blocks since the last turn to the age of the open job. One turn adds at most its
// share of unservedBlocks, so that after a long stop the turns go to declareUnserved before the job leaves.
func (w *workload) seeAge(slot *jobSlot, opened, head int64) {
	last := max(opened, slot.SeenHeight)
	if opened <= 0 || head <= last {
		return
	}
	slot.SeenBlocks += min(head-last, max(1, w.cfg.unservedBlocks/workloadbudget.MaxDeclarationAttempts))
	slot.SeenHeight = head
}

// A job may leave its worker once the signer can spend nothing more on it and its primary has no
// commit. An equal declaration and detachment age preserves the active declaration turns.
// After detachment, spare turns can pay or declare the job, and reconcileRefunds tracks its escrow.
func (w *workload) unservedAt(ctx context.Context, j *workloadobs.Job, head, seen int64, waiting bool) bool {
	if head-j.Stages["open"].Height < w.cfg.unservedBlocks {
		return false
	}
	closed := j.GatewayReceipt && !j.UnknownBroadcast && j.OpenUntil > 1 && j.DebitUntil >= j.OpenUntil && head > j.DebitUntil
	if !closed && !waiting {
		return false
	}
	early, known := workloadbudget.EarlyExpiry(ctx, w.getAt, head)
	if !known || early > math.MaxInt64 || w.cfg.declareBlocks == w.cfg.unservedBlocks && early != 0 && (seen < w.cfg.unservedBlocks || early > uint64(seen-w.cfg.unservedBlocks)) {
		return false
	}
	primary, err := w.assignedPrimaryAt(ctx, j.JobID, head)
	if err != nil {
		return false
	}
	key := j.JobID + "__" + primary
	first, ok := w.firstCommitAtOrAfter(ctx, key, head)
	if !ok || first == key {
		return false
	}
	if j.MinerID == "" && !hasAnswer(j) {
		j.MinerID = primary
	}
	return true
}

// AssignedCommittee exposes the keeper's ordered work draw. Settlement uses its first seat.
func (w *workload) assignedPrimaryAt(ctx context.Context, id string, height int64) (string, error) {
	var committee struct{ Members []string }
	if err := w.getAt(ctx, "/dendra/jobs/v1/assigned_committee/"+url.PathEscape(id), height, &committee); err != nil {
		return "", err
	}
	if len(committee.Members) == 0 {
		return "", fmt.Errorf("draw unavailable")
	}
	primary := committee.Members[0]
	if primary == "" || primary != strings.TrimSpace(primary) || strings.Contains(primary, "__") {
		return "", fmt.Errorf("invalid primary in work committee")
	}
	return primary, nil
}

// ListCommit seeks inclusively. An empty, complete page proves the end of the store.
func (w *workload) firstCommitAtOrAfter(ctx context.Context, key string, height int64) (string, bool) {
	return workloadbudget.FirstCommitAtOrAfter(ctx, w.getAt, key, height)
}

// Read actual indexed messages, including miner transactions signed by other keys.
func (w *workload) readStages(parent context.Context, j *workloadobs.Job, start, stop int64) error {
	ctx, done := context.WithTimeout(parent, 12*time.Second)
	defer done()
	if stop < start {
		return fmt.Errorf("unavailable block range")
	}
	var markers []receipt
	defer func() {
		for _, marker := range markers {
			if marker.revealMiner == j.MinerID {
				mark(j, "reveal", marker)
			}
		}
	}()
	if err := w.scanMessages(ctx, start, stop, func(id, name string, r receipt) error {
		if id == j.JobID {
			if r.revealMiner != "" {
				markers = append(markers, r)
			} else {
				mark(j, name, r)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// The first historical block with a revealed beacon makes the work draw readable.
	lo, hi := start, stop
	for lo <= hi {
		mid := lo + (hi-lo)/2
		var doc struct {
			Beacon *struct {
				ID   string `json:"job_id"`
				Seed string
			}
		}
		if err := w.getAt(ctx, "/dendra/jobs/v1/beacon/"+url.PathEscape(j.JobID), mid, &doc); err != nil {
			return err
		}
		if doc.Beacon == nil || doc.Beacon.ID != j.JobID {
			return fmt.Errorf("incomplete historical beacon")
		}
		if doc.Beacon.Seed == "" {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if lo <= stop {
		primary, err := w.assignedPrimaryAt(ctx, j.JobID, lo)
		if err != nil {
			return err
		}
		if j.MinerID == "" && j.Answer == nil {
			j.MinerID = primary
		}
		var block struct {
			Block struct {
				Header struct {
					Time   time.Time
					Height json.Number
				}
			}
		}
		if err := w.getJSON(ctx, "/cosmos/base/tendermint/v1beta1/blocks/"+strconv.FormatInt(lo, 10), &block); err != nil {
			return err
		}
		h, _ := block.Block.Header.Height.Int64()
		if h != lo || block.Block.Header.Time.IsZero() {
			return fmt.Errorf("missing draw block")
		}
		j.Stages["draw"] = workloadobs.Stage{Height: lo, Time: &block.Block.Header.Time}
	}
	return nil
}

func (w *workload) receiptRequest(ctx context.Context, verb, id, generation string) (*http.Response, error) {
	req, err := w.newReceiptRequest(ctx, verb, id, generation)
	if err != nil {
		return nil, err
	}
	return w.http.Do(req)
}

func (w *workload) newReceiptRequest(ctx context.Context, verb, id, generation string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", w.cfg.gateway+"/internal/workload/"+verb, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+w.cfg.apiKey)
	req.Header.Set("X-Dendra-Job", id)
	req.Header.Set("X-Dendra-Journal", generation)
	return req, nil
}

// stageActions are the messages that date a stage. A type missing here is read by neither form of the scan.
var stageActions = []string{"/dendra.jobs.v1.MsgCreateCommit", "/dendra.jobs.v1.MsgRevealVerdict", "/dendra.jobs.v1.MsgVerifySemantic"}

// exactScanBlocks is the longest scan read block by block: a regular turn covers about 3 blocks, a missed one 6.
const exactScanBlocks = 8

// With a height range the node walks its whole action index, which grows with the chain. With an exact height it
// reads that block only. The query names an action because a bare height also returns the vote extensions, which
// the node cannot decode.
func (w *workload) scanMessages(ctx context.Context, start, stop int64, visit func(string, string, receipt) error) error {
	if stop-start >= exactScanBlocks {
		return w.scanPages(ctx, fmt.Sprintf("tx.height >= %d AND tx.height <= %d AND message.action EXISTS", start, stop), stageActions, visit)
	}
	for height := start; height <= stop; height++ {
		for i, action := range stageActions {
			// Visit only the queried action: a transaction with two actions comes back from both queries.
			err := w.scanPages(ctx, fmt.Sprintf("message.action='%s' AND tx.height = %d", action, height), stageActions[i:i+1], func(id, name string, r receipt) error {
				if r.Height.String() != strconv.FormatInt(height, 10) {
					return fmt.Errorf("stage index returned block %s for block %d", r.Height, height)
				}
				return visit(id, name, r)
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *workload) scanPages(ctx context.Context, search string, actions []string, visit func(string, string, receipt) error) error {
	query := url.Values{"query": {search}, "order_by": {"ORDER_BY_ASC"}, "limit": {"100"}}
	count := 0
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		var rows struct {
			Total    json.Number
			Receipts []receipt `json:"tx_responses"`
		}
		if err := w.getJSON(ctx, "/cosmos/tx/v1beta1/txs?"+query.Encode(), &rows); err != nil {
			return err
		}
		total, err := rows.Total.Int64()
		if err != nil || total < 0 || rows.Receipts == nil {
			return fmt.Errorf("incomplete stage index")
		}
		for _, r := range rows.Receipts {
			if r.Code == nil || *r.Code != 0 {
				continue
			}
			for _, m := range r.Tx.Body.Messages {
				if !slices.Contains(actions, m.Type) {
					continue
				}
				id, role, _ := strings.Cut(m.JobID, "__")
				name := ""
				switch m.Type {
				case "/dendra.jobs.v1.MsgCreateCommit":
					switch {
					case strings.HasPrefix(role, "reveals__"):
						epoch, err := strconv.ParseUint(strings.TrimPrefix(id, "e"), 10, 64)
						miner := strings.TrimPrefix(role, "reveals__")
						if err != nil || id != fmt.Sprintf("e%d", epoch) || miner == "" || strings.Contains(miner, "__") {
							continue
						}
						jobs, err := w.markerJobs(ctx, epoch, miner, m.PromptCommit)
						if err != nil {
							w.logf("reveal marker %s unavailable: %v", m.JobID, err)
							continue
						}
						marker := r
						marker.revealMiner = miner
						for _, job := range jobs {
							if err := visit(job, "reveal", marker); err != nil {
								return err
							}
						}
					case strings.HasPrefix(role, "verdict__"):
						name = "verdict"
					case role != "" && !strings.Contains(role, "__"):
						name = "commit"
					case strings.HasPrefix(role, "redo__"):
						name = "redo"
					}
				case "/dendra.jobs.v1.MsgRevealVerdict", "/dendra.jobs.v1.MsgVerifySemantic":
					name = "verdict"
					if m.Jury == "JURY_KIND_REDO" {
						name = "redo"
					}
				}
				if name != "" {
					if err := visit(id, name, r); err != nil {
						return err
					}
				}
			}
		}
		count += len(rows.Receipts)
		if int64(count) == total {
			break
		}
		if len(rows.Receipts) != 100 || int64(count) > total {
			return fmt.Errorf("incomplete stage page")
		}
	}
	return nil
}

// A reveal is private to the jury. Its public epoch marker dates the proof of delivery.
func (w *workload) markerJobs(ctx context.Context, epoch uint64, miner, root string) ([]string, error) {
	if w.cfg.relay == "" || !hashPattern.MatchString(strings.ToUpper(root)) {
		return nil, fmt.Errorf("missing relay or marker commitment")
	}
	key := fmt.Sprintf("markerlist__e%d__%s", epoch, miner)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.cfg.relay+"/reveal/"+url.PathEscape(key), nil)
	if err != nil {
		return nil, err
	}
	res, err := w.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var list struct {
		Epoch       *uint64
		Miner, Root string
		Jobs        []string
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || res.StatusCode != 200 || json.Unmarshal(data, &list) != nil ||
		list.Epoch == nil || *list.Epoch != epoch || list.Miner != miner ||
		!strings.EqualFold(list.Root, root) || !strings.EqualFold(revealmark.MerkleRoot(list.Jobs), root) {
		return nil, fmt.Errorf("relay list does not prove the on-chain root")
	}
	return list.Jobs, nil
}

func (w *workload) journalID(ctx context.Context) (string, error) {
	res, err := w.receiptRequest(ctx, "identity", "", "")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var doc struct{ Generation string }
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&doc) != nil || len(doc.Generation) != 32 || strings.Trim(doc.Generation, "0123456789abcdef") != "" {
		return "", fmt.Errorf("private gateway journal is unavailable")
	}
	return doc.Generation, nil
}

// Replace the opening allowance with the indexed cost and one new gas reservation.
// Other workers must see that reservation even if the request loses its reply.
func (w *workload) retryPrimary(ctx context.Context, s *state, h history, bal int64, path string) (bool, error) {
	j := s.Active
	if j == nil {
		return false, nil
	}
	_, eligible := workloadbudget.SettlementAttempts(j.Error, j.Retries)
	// Only a job the late path can still settle says why it waits; other jobs stay silent.
	candidate := eligible || j.HTTPStatus == http.StatusAccepted || j.Interrupted || j.UnknownBroadcast || workloadbudget.SettlementBroadcast(j.Error)
	wait := func(gate, format string, args ...any) (bool, error) {
		if candidate {
			w.noteLateSettlement(j.JobID, gate, fmt.Sprintf(format, args...))
		}
		return false, nil
	}
	switch {
	case s.jobSlot.declarationInFlight(h.head) || h.indexed.Declared():
		return wait("declaration", "an unserved declaration is in flight or indexed at head %d; no settlement while it can land", h.head)
	case j.HTTPStatus != 200 || j.Answer == nil || *j.Answer == "":
		return wait("answer", "gateway reply HTTP %d without the primary answer, required HTTP 200 with an answer; reconcile reads the relay each turn", j.HTTPStatus)
	case !j.GatewayReceipt || j.UnknownBroadcast || j.Interrupted || j.OpeningUnknown:
		return wait("receipt", "gateway receipt %t, interrupted %t, unidentified broadcast %t, opening unknown %t, required a receipt with none of them; reconcile reads the gateway journal (debit_until %d)",
			j.GatewayReceipt, j.Interrupted, j.UnknownBroadcast, j.OpeningUnknown, j.DebitUntil)
	case !eligible:
		return wait("outcome", "settlement outcome %q waits for reconcile after block %d", j.Error, j.DebitUntil)
	case j.OpenUntil <= 1 || j.DebitUntil < j.OpenUntil:
		return wait("checkpoint", "checkpoint open_until %d and debit_until %d, required 1 < open_until <= debit_until; reconcile the checkpoint", j.OpenUntil, j.DebitUntil)
	case h.head <= j.DebitUntil:
		return wait("authorization", "head %d <= debit_until %d; retry after block %d", h.head, j.DebitUntil, j.DebitUntil)
	case h.head < j.Stages["commit"].Height:
		return wait("commit stage", "head %d is below the commit stage height %d; retry once the index reaches it", h.head, j.Stages["commit"].Height)
	case h.head > math.MaxInt64-workloadbudget.LateSettlementBlocks:
		return wait("head", "head %d leaves no room for a late window of %d blocks", h.head, workloadbudget.LateSettlementBlocks)
	}

	if j.OpeningRefused == nil || *j.OpeningRefused {
		s.SettlementHold = "checkpoint opening refusal must be explicitly false"
		return false, nil
	}
	if s.Journal == "" || j.Journal != "" && s.Journal != j.Journal {
		s.SettlementHold = "private journal generation differs from checkpoint"
		return false, nil
	}
	o := h.indexed.Openings[j.JobID]
	if o.State != "open" || o.Fee != j.Fee || o.Height > j.OpenUntil || !h.indexed.MatchesUnpaid(j.JobID, j.Hashes, j.OpenUntil, j.Reopenings) {
		return wait("opening", "indexed opening state %q, fee %d, height %d, required open, fee %d, height <= %d and one unpaid opening hash (%d hashes, %d reopenings); retried next turn",
			o.State, o.Fee, o.Height, j.Fee, j.OpenUntil, len(j.Hashes), len(j.Reopenings))
	}
	primary, err := w.assignedPrimaryAt(ctx, j.JobID, h.head)
	if err != nil {
		return wait("committee", "work committee unreadable at head %d: %v; retried next turn", h.head, err)
	}
	if primary != j.MinerID {
		s.SettlementHold = fmt.Sprintf("checkpoint miner %q differs from first committee seat %q", j.MinerID, primary)
		return false, nil
	}
	key := j.JobID + "__" + primary
	first, ok := w.firstCommitAtOrAfter(ctx, key, h.head)
	if !ok || first != key {
		return wait("primary commit", "primary commit %s not confirmed at head %d (first indexed %q); retried next turn", key, h.head, first)
	}
	budget := *s
	if err = budget.observe(h.indexed.Time.UTC().Format(time.DateOnly), h); err != nil {
		return false, err
	}
	why := "the gas reservation is not above zero"
	if w.cfg.gas > 0 {
		why = w.fundsAvailable(&budget, bal, w.cfg.gas)
	}
	if why != "" {
		return wait("funds", "%s: balance %d, day spent %d of %d, total spent %d of %d, gas %d; retried next turn",
			why, bal, budget.DaySpent, w.cfg.dayBudget, budget.Spent, w.cfg.total, w.cfg.gas)
	}
	// Start the late window after the refund, draw and commit reads. Carry the
	// budget decision forward only while the same opening and spend are proven.
	fresh, err := w.debits(ctx, h.indexed.Time.UTC().Format(time.DateOnly), j.JobID)
	if err != nil {
		return false, err
	}
	if fresh.head < h.head || fresh.head > math.MaxInt64-workloadbudget.LateSettlementBlocks ||
		fresh.total != h.total || fresh.today != h.today || fresh.cost != h.cost || !fresh.indexed.MatchesUnpaid(j.JobID, j.Hashes, j.OpenUntil, j.Reopenings) ||
		fresh.indexed.Openings[j.JobID].Hash != o.Hash {
		return wait("debits", "debits moved during the turn: head %d -> %d, total %d -> %d, today %d -> %d, cost %d -> %d, opening hash %q -> %q, unpaid match %t; retried next turn",
			h.head, fresh.head, h.total, fresh.total, h.today, fresh.today, h.cost, fresh.cost, o.Hash, fresh.indexed.Openings[j.JobID].Hash,
			fresh.indexed.MatchesUnpaid(j.JobID, j.Hashes, j.OpenUntil, j.Reopenings))
	}
	if err = w.cfg.checkApproval(); err != nil {
		return false, err
	}

	if err := w.reserveRetry(s, h.cost, fresh.head, path); err != nil {
		return false, err
	}
	return w.sendRetry(ctx, s, path)
}

func (w *workload) reserveRetry(s *state, cost, head int64, path string) error {
	j := s.Active
	// Losing the HTTP response now requires a fresh journal read before release.
	j.GatewayReceipt = false
	maximum := cost + w.cfg.gas
	if admissionDay(j) == s.Day {
		u := s.Use[j.Model]
		if u.Reserved < s.Reservation {
			return errors.New("incomplete model reservation for late settlement")
		}
		u.Reserved += maximum - s.Reservation
		s.Use[j.Model] = u
	}
	s.SettlementGas, s.Reservation = w.cfg.gas, maximum
	j.DebitUntil = head + workloadbudget.LateSettlementBlocks

	return saveState(path, *s)
}

// The caller holds the checkpoint lock. Release it only while awaiting the gateway.
func (w *workload) sendRetry(ctx context.Context, s *state, path string) (bool, error) {
	j := s.Active
	retryCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := w.newReceiptRequest(retryCtx, "settle", j.JobID, s.Journal)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-Dendra-Gas", strconv.FormatInt(w.cfg.gas, 10))
	until := j.DebitUntil
	req.Header.Set("X-Dendra-Settlement-Until", strconv.FormatInt(until, 10))
	w.mu.Unlock()
	status, refused := 0, ""
	res, sendErr := w.http.Do(req)
	if sendErr == nil {
		status = res.StatusCode
		switch status {
		case http.StatusOK:
			w.decodeReply(j, res)
		case http.StatusPreconditionFailed, http.StatusUnprocessableEntity:
		default:
			refused = gatewayRefusal(res)
		}
		res.Body.Close()
	}
	w.mu.Lock()
	current, err := loadWorker(path, s.worker)
	if err != nil {
		return false, err
	}
	if current.Active == nil || current.Pending != j.JobID || current.Journal != s.Journal ||
		current.Active.DebitUntil != until || current.SettlementGas != w.cfg.gas {
		return false, errors.New("worker reservation changed during settlement")
	}
	*s = current
	// The reply replaces any earlier wait: a hold or a new refusal says why from here on.
	delete(w.lateWhy, j.JobID)
	if sendErr != nil {
		w.noteLateSettlement(j.JobID, "gateway", fmt.Sprintf("gateway unreachable: %v; retry after block %d", sendErr, until))
		return true, sendErr
	}
	switch status {
	case http.StatusPreconditionFailed:
		s.SettlementHold = "private journal generation differs from checkpoint"
	case http.StatusUnprocessableEntity:
		s.SettlementHold = "journal miner differs from the first committee seat"
	case http.StatusOK:
		s.SettlementHold = ""
		s.Active = j
	default:
		// Each refused request is logged, even when the previous one stopped at the gateway too.
		w.noteLateSettlement(j.JobID, "gateway", fmt.Sprintf("gateway HTTP %d: %s; retry after block %d", status, refused, until))
	}
	return true, nil
}

// lateWait is why a late settlement was not sent. The gate names the check that
// stopped it, so a head that moves each turn does not repeat the same line.
type lateWait struct{ gate, why string }

// noteLateSettlement keeps the latest reason for the status file and logs a line
// when the gate that stops the job changes. The caller holds w.mu.
func (w *workload) noteLateSettlement(job, gate, why string) {
	if w.lateWhy == nil {
		w.lateWhy = map[string]lateWait{}
	}
	if w.lateWhy[job].gate != gate {
		w.logf("job %s: late settlement not sent: %s", job, why)
	}
	w.lateWhy[job] = lateWait{gate, why}
}

// gatewayRefusal reads the error and reason of a refused settlement, at most 4 KiB.
func gatewayRefusal(res *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	var reply struct{ Error, Status, Reason string }
	if json.Unmarshal(raw, &reply) != nil || reply.Error+reply.Status+reply.Reason == "" {
		return fmt.Sprintf("unreadable reply %q", raw)
	}
	parts := slices.DeleteFunc([]string{reply.Error, reply.Status, reply.Reason}, func(part string) bool { return part == "" })
	return strings.Join(parts, ": ")
}
