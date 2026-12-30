package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

var errPrivateOutput = errors.New("private output refused before settlement")

var errWaitingForAnswer = errors.New("waiting for primary answer")

// Only this mode-0600 journal entry contains the symmetric read key. It is
// replaced atomically by the accepted answer before any settlement is signed.
type pendingResult struct {
	NonceRequired                bool
	fromV105                     bool
	Job, Model, Primary, Beacon  string
	Committee                    []string
	Key                          []byte
	PromptNonce                  []byte // the prompt's nonce, to tell the answer from the prompt handed back
	Fee, Input, Limit, OpenUntil int64
	DrawTime                     *time.Time
	Opening                      workloadReceipt
}

// A v1.0.5 journal has neither nonce field. Later writers always include
// PromptNonce, even when it is null. NonceRequired also identifies new entries
// if their PromptNonce field is lost.
func (p *pendingResult) UnmarshalJSON(data []byte) error {
	type fields pendingResult
	var record fields
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	*p = pendingResult(record)
	if p.PromptNonce != nil || p.NonceRequired {
		return nil
	}
	var format struct{ PromptNonce, NonceRequired json.RawMessage }
	if err := json.Unmarshal(data, &format); err != nil {
		return err
	}
	p.fromV105 = format.PromptNonce == nil && format.NonceRequired == nil
	return nil
}

type privateJournalEntry struct {
	workloadReply
	Pending *pendingResult `json:"pending,omitempty"`
}

func (e privateJournalEntry) pendingWindowEnded(id string, head int64) bool {
	p := e.Pending
	return p != nil && e.Status == http.StatusAccepted && p.Job == id && p.OpenUntil > 1 &&
		head > max(p.OpenUntil, p.Opening.DebitUntil)
}

func waitingReply() workloadReply {
	return workloadReply{202, json.RawMessage(`{"status":"waiting for primary answer"}`)}
}
func (p pendingResult) save(home string) error {
	p.NonceRequired = true
	return storeJournalJSON(filepath.Join(home, "workload-receipts", p.Job), "reply", privateJournalEntry{waitingReply(), &p})
}
func (p *pendingResult) submission() *submission {
	return &submission{
		jid: p.Job, committee: []string{p.Primary}, keys: map[string][]byte{p.Primary: p.Key},
		promptNonce: map[string][]byte{p.Primary: p.PromptNonce}, fromV105: p.fromV105,
	}
}

type privateDelivery struct {
	Model, Answer string
	Opening       workloadReceipt
}

func (d *privateDelivery) reply(m *txMeter, receipt workloadReceipt) (workloadReply, error) {
	receipt.Model = d.Model
	receipt.RequestedModel = d.Opening.RequestedModel
	receipt.Reopenings = d.Opening.Reopenings
	receipt.UnknownBroadcast = receipt.UnknownBroadcast || d.Opening.UnknownBroadcast
	m.updateReceipt(&receipt)
	if receipt.Interrupted {
		receipt.Retries = nil
	}
	for _, hash := range d.Opening.Hashes {
		if !slices.Contains(receipt.Hashes, hash) {
			receipt.Hashes = append([]string{hash}, receipt.Hashes...)
		}
	}
	if receipt.ChainCode == nil {
		receipt.ChainCode = d.Opening.ChainCode
	}
	meta := map[string]string{"job_id": m.workloadID}
	if receipt.RequestedModel != "" {
		meta["requested_model"] = receipt.RequestedModel
	}
	body, err := json.Marshal(map[string]any{
		"model":    d.Model,
		"choices":  []completionChoice{{Message: choiceMessage{Role: "assistant", Content: d.Answer}}},
		"dendra":   meta,
		"workload": receipt,
	})
	if err != nil {
		return workloadReply{}, err
	}
	if len(body) >= 1<<20 {
		return workloadReply{}, errors.New("private answer exceeds receipt limit")
	}
	return workloadReply{200, body}, nil
}

func (g *gateway) workloadScreen(r *http.Request) func(string) bool {
	return func(answer string) bool {
		if g.filter != nil {
			v := g.filter.screenOutput(answer)
			if v.blocked {
				g.filter.logRefusal(g.acct(r), v, answer)
				return false
			}
		}
		return true
	}
}

// The private relay delivers a single sealed answer. Decryption is the first
// instant a token is observable at the gateway. Counts and speed come from the primary.
func (m *txMeter) observePrimary(row map[string]any) {
	now := time.Now().UTC()
	m.firstTokenAt = &now
	m.saysSearch, _ = row["web_search"].(bool)
	if n, ok := uintField(row["in_tok"]); ok {
		m.inputTokens = &n
	}
	if n, ok := uintField(row["out_tok"]); ok {
		m.outputTokens = &n
	}
	raw, _ := row["tokens_per_second"].(json.Number)
	if speed, err := raw.Float64(); err == nil && speed >= 0 {
		m.tokensPerSecond = &speed
	}
}

func (n *networkJobs) finishPrivate(p *pendingResult, answer *string, client string, m *txMeter) (*jobResult, error) {
	if answer == nil || *answer == "" {
		return nil, errWaitingForAnswer
	}
	if !utf8.ValidString(*answer) {
		return nil, errors.New("invalid UTF-8 in primary answer")
	}
	n.share.answered(p.Primary, m.saysSearch, noProof, p.Model)
	if m.screen == nil || !m.screen(*answer) {
		return nil, errPrivateOutput
	}
	d := &privateDelivery{Model: p.Model, Answer: *answer, Opening: p.Opening}
	m.delivery = d
	waiting := p.Opening
	waiting.JobID, waiting.Message = p.Job, workloadbudget.WaitingForPrimary
	reply, err := d.reply(m, waiting)
	if err != nil {
		return nil, err
	}
	if err := storeReply(filepath.Join(n.cfg.homeDir, "workload-receipts", p.Job), reply); err != nil {
		m.delivery = nil
		return nil, err
	}
	var repIn, repOut int64
	if m.inputTokens != nil {
		repIn = *m.inputTokens
	}
	if m.outputTokens != nil {
		repOut = *m.outputTokens
	}
	out := max(1, int64(runeLen(*answer))/4)
	result := &jobResult{
		screened: true, JID: p.Job, Committee: p.Committee, Beacon: p.Beacon, Answer: answer, InTok: p.Input,
		OutTok: min(p.Limit, out), Truncated: out >= p.Limit, RepInTok: repIn, RepOutTok: repOut, FeeEscrow: &p.Fee,
	}
	if m.reservation == nil {
		result.Settle = &settleOut{Reason: workloadbudget.DeferredSettlement + "a new signer reservation is needed"}
		return result, nil
	}
	settled := &settleOut{Reason: workloadbudget.WaitingForPrimary}
	reward := max(1, p.Fee/int64(len(p.Committee)))
	for attempt := 0; attempt < freeSettleTries; attempt++ {
		if attempt > 0 {
			time.Sleep(3 * time.Second)
		}
		if !n.chain.waitPrivateCommit(p.Job, p.Primary, p.Model) {
			if attempt > 0 {
				settled.Reason = workloadbudget.DeferredSettlement + "primary commit could not be confirmed again"
			}
			break
		}
		settled, err = n.chain.settleMetered(p.Job, reward, client, settleThreshBps, m)
		if err != nil {
			settled = &settleOut{Unknown: true, Reason: err.Error()}
			break
		}
		// Only a confirmed CheckTx sequence refusal can be tried again in this request.
		if !settled.sequenceRefused {
			break
		}
	}
	if settled.Settled {
		result.FeeActual = &p.Fee
	}
	result.Settle = settled
	return result, nil
}

// Replay can poll the relay and finish this opening. Replacing the pending entry
// before settlement makes every later replay a read of the accepted answer.
func (g *gateway) resumeWorkload(r *http.Request, dir, id string, p *pendingResult, until int64) (workloadReply, error) {
	n, ok := g.jobs.(*networkJobs)
	if !ok || p.Job != id || p.Model == "" || len(p.Key) != 32 || len(p.Committee) == 0 || p.Primary == "" || p.Primary != p.Committee[0] || p.OpenUntil < 2 || p.Fee < 1 || p.Fee > workloadbudget.LifetimeLimit || p.Limit < 1 {
		return workloadReply{}, errors.New("invalid pending private job")
	}
	sub := p.submission()
	m := &txMeter{workloadID: id, openUntil: p.OpenUntil, debitUntil: p.OpenUntil, primary: p.Primary, drawTime: p.DrawTime, screen: g.workloadScreen(r)}
	a := n.jobResults(sub, m)[p.Primary]
	receipt := p.Opening
	receipt.JobID, receipt.Model, receipt.OpenUntil, receipt.DebitUntil = id, p.Model, p.OpenUntil, max(p.OpenUntil, receipt.DebitUntil)
	m.debitUntil = receipt.DebitUntil
	var reply workloadReply
	failureStatus, failureCode := 502, "no_result"
	if a == nil || *a == "" {
		record := n.chain.restJSON(jobsPath+"job/"+id, 10)
		job, _ := record["job"].(map[string]any)
		if strField(job, "job_id") != id || !strings.HasSuffix(strField(job, "state"), "+expired+refunded") {
			return waitingReply(), nil
		}
		receipt.Message = "job expired without a readable primary answer"
	} else {

		if until == 0 {
			book, err := readBook(filepath.Dir(dir))
			if err != nil {
				return workloadReply{}, err
			}
			if reservation, exists := book.Jobs[id]; exists && reservation.Fee == p.Fee {
				m.reservation = &reservation
			}
		}
		result, err := n.finishPrivate(p, a, g.cfg.paidClient, m)
		if err == nil {
			receipt.DebitUntil = m.debitUntil
			if !result.Settle.Settled {
				receipt.Message = result.Settle.Reason
			}
			reply, err = m.delivery.reply(m, receipt)
			if err != nil {
				return workloadReply{}, err
			}
		} else {
			receipt.Message = err.Error()
			if errors.Is(err, errPrivateOutput) {
				failureStatus, failureCode = 403, "illegal_content"
			}
		}
	}
	if reply.Status == 0 {
		body, err := json.Marshal(map[string]any{"workload": receipt, "error": map[string]string{"code": failureCode}})
		if err != nil {
			return workloadReply{}, err
		}
		reply = workloadReply{failureStatus, body}
	}
	if err := storeReply(dir, reply); err != nil {
		return workloadReply{}, err
	}
	if until > 0 && reply.Status == http.StatusOK {
		return g.retrySettlement(dir, id, reply, until)
	}
	return reply, nil
}
