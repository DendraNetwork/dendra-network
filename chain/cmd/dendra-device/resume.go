package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

var deviceJobID = regexp.MustCompile("^dev[0-9a-f]{20}$")

func cmdSettle(args []string, e *env) error {
	var q questionFlags
	fs := flag.NewFlagSet("settle", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	q.common.bind(fs, true)
	fs.StringVar(&q.gasPrice, "gas-price", "", "gas price override in udndr")
	wait := defaultOptions()
	fs.DurationVar(&q.timeout, "timeout", wait.AnswerWait+wait.CommitWait+2*openTxWait, "overall time allowed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !deviceJobID.MatchString(fs.Arg(0)) {
		return errors.New("give one device job id to settle")
	}
	jid := fs.Arg(0)
	ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
	defer cancel()
	d, err := q.openKey(e)
	if err != nil {
		return err
	}
	defer clearKey(d.key)
	unlock, err := e.lockAccount(d.addr, d.journal.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := q.connect(ctx, e, d); err != nil {
		return err
	}
	if err := d.resumeSettlement(ctx, jid, q.gasPrice, e.stdout); err != nil {
		return fmt.Errorf("job %s: %s", jid, strings.Join(strings.Fields(err.Error()), " "))
	}
	return nil
}

const reportedPayment = "payment reported by the node, settlement block bytes unchecked"

type settlementHistory struct {
	chain, model, client        string
	prepared, delivered         string
	opened                      bool
	escrow, left                uint64
	opening                     *signedEntry
	attempts                    []signedEntry
	verified, settled, reported bool
	saved, shownOnTerminal      bool
	otherWords                  string // the miners of the saved answer, when they committed to another one
}

type signedEntry struct {
	hash     string
	seq, fee uint64
}

func (h settlementHistory) feeLimit(sequence uint64) (uint64, error) {
	fees := make(map[uint64]uint64)
	for _, st := range h.attempts {
		fees[st.seq] = max(fees[st.seq], st.fee)
	}
	left := h.left
	for _, fee := range fees {
		if fee > left {
			return 0, errors.New("signed fees exceed the recorded budget")
		}
		left -= fee
	}
	// Only one transaction can land at the pinned sequence, including the one about to be signed.
	return left + fees[sequence], nil
}

func journalFields(detail string) (map[string]string, error) {
	out := map[string]string{}
	for _, field := range strings.Fields(detail) {
		name, value, ok := strings.Cut(field, "=")
		if _, duplicate := out[name]; !ok || duplicate {
			return nil, errors.New("ambiguous fields in the journal")
		}
		out[name] = value
	}
	return out, nil
}

func readSigned(fields map[string]string) (signedEntry, error) {
	s := signedEntry{hash: fields["tx"]}
	var err error
	if !reTxHash.MatchString(s.hash) {
		return s, errors.New("invalid signed transaction hash")
	}
	if s.seq, err = strconv.ParseUint(fields["seq"], 10, 64); err != nil {
		return s, errors.New("invalid signed sequence")
	}
	s.fee, err = strconv.ParseUint(fields["fee_udndr"], 10, 64)
	return s, err
}

func (j *journal) lines() ([]string, error) {
	f, err := os.Open(j.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxJournalBytes {
		return nil, errors.New("the journal is too large")
	}
	if raw[len(raw)-1] != '\n' {
		return nil, fmt.Errorf("the journal %q has an incomplete last line. If you edited the journal and verified the last entry is intact, restore the final newline and retry. Otherwise restore the intact journal from backup", j.path)
	}
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n"), nil
}

func (j *journal) settlement(jid string) (settlementHistory, error) {
	var h settlementHistory
	var savedVerification string
	lines, err := j.lines()
	if err != nil {
		return h, err
	}
	for _, line := range lines {
		if line == "" {
			continue
		}
		p := strings.SplitN(line, " ", 4)
		if len(p) != 4 {
			return h, errors.New("incomplete journal entry")
		}
		if p[1] != jid {
			continue
		}
		switch p[2] {
		case "opening":
			if h.chain != "" {
				return h, errors.New("duplicate opening in journal")
			}
			fields, err := journalFields(p[3])
			if err != nil {
				return h, err
			}
			h.chain = fields["chain"]
			if client, present := fields["client"]; present {
				if !reAddress.MatchString(client) {
					return h, errors.New("invalid opening client in journal")
				}
				h.client = client
			}
			model, present := fields["model"]
			h.model = model
			bound, err := strconv.ParseUint(fields["max_udndr"], 10, 64)
			if err != nil || bound > maxCostUdndr || !reChainID.MatchString(h.chain) || !present {
				return h, errors.New("invalid opening terms in journal")
			}
			h.escrow, err = strconv.ParseUint(fields["escrow_udndr"], 10, 64)
			if err != nil || h.escrow == 0 || h.escrow > bound {
				return h, errors.New("invalid escrow in journal")
			}
			h.left = bound - h.escrow
		case "open-signed", "settle-signed":
			fields, err := journalFields(p[3])
			if err != nil {
				return h, err
			}
			st, err := readSigned(fields)
			if err != nil {
				return h, err
			}
			if h.chain == "" || st.fee > h.left {
				return h, errors.New("signed fees exceed the recorded budget")
			}
			if p[2] == "open-signed" {
				if h.opening != nil {
					return h, errors.New("duplicate signed opening")
				}
				h.opening = &st
				h.left -= st.fee
			} else {
				if !h.opened {
					return h, errors.New("settlement signed before a confirmed opening")
				}
				h.attempts = append(h.attempts, st)
				h.verified = true // ask signs settlement only after authenticating the answer.
			}
		case "opened":
			if h.opening == nil {
				return h, errors.New("opening confirmed without a signed transaction")
			}
			h.opened = true
		case "delivered":
			if h.opened {
				h.delivered = p[3]
			}
		case "delivery-prepared":
			if !h.opened || h.prepared != "" || strings.TrimSpace(p[3]) == "" {
				return h, fmt.Errorf("read delivery preparation %q with opened=%t and previous preparation %q. Expected one nonempty preparation after a confirmed opening", p[3], h.opened, h.prepared)
			}
			h.prepared = p[3]
		case otherWordsStep:
			h.otherWords = p[3]
		case savedVerificationStep, "verified", "verified-terminal", "settle-pending", "settled":
			if !h.opened || strings.TrimSpace(p[3]) == "" {
				return h, errors.New("incomplete settlement evidence")
			}
			if p[2] == savedVerificationStep {
				savedVerification = p[3]
				continue
			}
			h.verified = true
			// Older clients recorded recovered saved answers without the preceding saved step.
			if p[2] == "verified" && (p[3] == savedVerification || p[3] == recoveredSavedAnswer) {
				h.saved = true
			}
			if p[2] == "verified-terminal" {
				h.shownOnTerminal = true
			}
			if p[2] == "settled" {
				// The receipt-only report is accepted under its current and its legacy label.
				if p[3] == reportedPayment || p[3] == "payment confirmed" {
					if len(h.attempts) == 0 {
						return h, errors.New("payment report without a signed settlement")
					}
					h.reported = true
				} else {
					h.settled = true
				}
			}
		}
	}
	if h.opening == nil {
		return h, errors.New("no signed opening for this job in the journal")
	}
	return h, nil
}

func (d *device) resumeSettlement(ctx context.Context, jid, gasPrice string, out io.Writer) (err error) {
	r := settlementReview{device: d, jid: jid, out: out, action: "nothing sent"}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w. %s", err, r.action)
			if r.retry {
				err = fmt.Errorf("%w. Check the journal and node before retrying settle %s", err, jid)
			}
		}
	}()
	h, err := d.journal.settlement(jid)
	if err != nil {
		return fmt.Errorf("%w. Find the job's original journal and check the recorded opening", err)
	}
	if h.client != "" && h.client != d.addr {
		return fmt.Errorf("journal client %s, expected %s. Use the key that opened this job", h.client, d.addr)
	}
	if !h.opened {
		return errors.New("the journal has no confirmed opening. To resolve it, run ask with the same key and journal")
	}

	r.history = h
	defer func() { clear(r.savedAnswer) }()
	if err := r.readAnswer(); err != nil {
		return err
	}
	if err := r.checkOpening(ctx); err != nil {
		return err
	}
	if r.job.paid() {
		return r.checkPayment(ctx)
	}
	if !r.job.open() || h.settled {
		r.retry = false
		return fmt.Errorf("read state %q and settled=%t in the journal. Check the job with `dendrad query jobs get-job %s` and compare it with the recorded settlement", r.job.State, h.settled, jid)
	}
	if !r.verified {
		r.retry = false
		if err := r.restoreAnswer(ctx); err != nil {
			return err
		}
	}
	r.retry = true
	if err := r.checkAttempts(ctx); err != nil {
		return err
	}
	return r.send(ctx, gasPrice)
}

// The review belongs to one settle command. Its action and retry advice
// describe the last step reached even when a later read fails.
type settlementReview struct {
	device         *device
	jid            string
	out            io.Writer
	history        settlementHistory
	deliveryMiners string
	savedAnswer    []byte
	verified       bool
	delivery       keptDelivery
	job            jobRecord
	account        account
	openedHeight   uint64
	retry          bool
	action         string
}

func (r *settlementReview) showSavedAnswer() error {
	d, jid, h := r.device, r.jid, r.history
	if h.otherWords != "" {
		d.warnOfOtherWords(jid, h.otherWords)
	}
	if err := printAnswer(r.out, string(r.savedAnswer), false); err != nil {
		return fmt.Errorf("print saved answer: %w. Read the answer in %q", err, d.journal.jobFile(jid, ".answer"))
	}
	d.removeDelivery(jid)
	return nil
}

func (r *settlementReview) readAnswer() error {
	d, jid, h := r.device, r.jid, r.history
	var err error
	// Older deliveries only recorded the miners acknowledged by the relay.
	deliveryMiners := h.prepared
	if deliveryMiners == "" {
		deliveryMiners = h.delivered
	}

	r.deliveryMiners = deliveryMiners
	if deliveryMiners != "" {
		r.savedAnswer, err = d.journal.readJobFile(jid, ".answer")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read saved answer at %q: %w. Expected a readable private answer file or no file. Move the obstruction aside or restore private read access, then run settle %s",
				d.journal.jobFile(jid, ".answer"), err, jid)
		}

		if r.savedAnswer != nil && h.client != "" {
			if err := r.showSavedAnswer(); err != nil {
				return err
			}
		}
	}

	r.verified = h.saved || h.shownOnTerminal || len(h.attempts) != 0 || (h.verified && deliveryMiners == "")

	if !r.verified && r.savedAnswer == nil {
		if h.client != d.addr || deliveryMiners == "" {
			why := fmt.Sprintf("read journal client %q and delivery miners %q without a usable answer", h.client, deliveryMiners)
			return d.noAnswerToSettle(jid, why, h.escrow, 0)
		}
		r.delivery, err = d.journal.readDelivery(jid, deliveryMiners)
		if err != nil {
			var modeErr *privateFileModeError
			if errors.As(err, &modeErr) {
				return fmt.Errorf("%w, then retry settle %s", modeErr, jid)
			}
			if errors.Is(err, os.ErrNotExist) {
				return d.noAnswerToSettle(jid, err.Error(), h.escrow, 0)
			}
			why := fmt.Sprintf("read delivery at %q: %v. Expected a private file matching the journal with a usable session for every delivered miner",
				d.journal.jobFile(jid, ".delivery.json"), err)
			return d.noAnswerToSettle(jid, why, h.escrow, 0)
		}
	}

	return nil
}

func (r *settlementReview) readJob(ctx context.Context) (jobRecord, error) {
	d, jid, h := r.device, r.jid, r.history
	r.retry = true
	job, err := d.node.job(ctx, jid)
	if err != nil {
		return job, err
	}
	if job.Client != d.addr || job.ModelID != h.model || job.Fee != h.escrow {
		r.retry = false
		return job, fmt.Errorf("read client %q, model %q and escrow %d udndr, expected %q, %q and %d udndr. Compare the opening with the job on a trusted node and use its opening key and journal",
			job.Client, job.ModelID, job.Fee, d.addr, h.model, h.escrow)
	}
	return job, nil
}

func (r *settlementReview) checkOpening(ctx context.Context) error {
	d, h := r.device, r.history
	r.retry = true
	id, err := d.node.chainID(ctx)
	if err != nil {
		return err
	}
	if id != h.chain || id != d.net.ChainID {
		r.retry = false
		return fmt.Errorf("node chain %q, expected journal chain %q and network chain %q. Select the chain recorded in the journal", id, h.chain, d.net.ChainID)
	}
	first, err := r.readJob(ctx)
	if err != nil {
		return err
	}
	open, err := d.node.txByHash(ctx, h.opening.hash)
	if err != nil {
		return err
	}
	acct, err := d.node.account(ctx, d.addr)
	if err != nil {
		return err
	}
	if open.Code != 0 || acct.Sequence <= h.opening.seq {
		r.retry = open.Code == 0
		return fmt.Errorf("opening code %d and account sequence %d, expected code 0 and sequence past %d. Check the opening on a trusted node and use ask to resolve any pending opening", open.Code, acct.Sequence, h.opening.seq)
	}
	if h.client == "" {
		// Older journals identify the signed opening by hash but do not name its owner.
		if open.Height == 0 {
			return errors.New("the opening receipt has no block height. Expected a positive height to check the signed opening. Use a node that serves the opening receipt and block")
		}
		raw, err := d.node.indexedTx(ctx, open.Height, h.opening.hash)
		if err != nil {
			return err
		}
		if err := d.verifySequenceTx(raw, id, acct.Number, h.opening.seq); err != nil {
			r.retry = false
			return fmt.Errorf("cannot verify the journal opening under this key: %w. Check the signed opening and use its key", err)
		}
		if r.savedAnswer != nil {
			if err := r.showSavedAnswer(); err != nil {
				return err
			}
		}
	}
	rec, err := r.readJob(ctx)
	if err != nil {
		return err
	}
	if first.State != rec.State {
		return fmt.Errorf("job state changed from %q to %q between reads, expected a consistent record", first.State, rec.State)
	}

	r.job, r.account, r.openedHeight = rec, acct, uint64(open.Height)
	return nil
}

func (r *settlementReview) confirm(state, action string) error {
	d, jid, h := r.device, r.jid, r.history
	if r.verified && r.savedAnswer == nil && h.client == d.addr && r.deliveryMiners != "" {
		d.removeDelivery(jid)
	}
	if !h.settled && !h.reported {
		if err := d.record(jid, "settled", reportedPayment); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(r.out, "job %s: the node reports payment in state %q. %s. The settlement block bytes were not checked\n", jid, state, action)
	return err
}

func (r *settlementReview) checkPayment(ctx context.Context) error {
	d, h := r.device, r.history
	for _, st := range h.attempts {
		res, err := d.node.txByHash(ctx, st.hash)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if err == nil && res.Code == 0 && r.account.Sequence > st.seq {
			return r.confirm(r.job.State, "nothing sent")
		}
	}
	if len(h.attempts) == 0 {
		r.retry = false
		return errors.New("the job is marked paid without a confirmed local settlement. Check the payment on a trusted node")
	}
	return errors.New("the job is marked paid without a confirmed local settlement")
}

func (r *settlementReview) restoreAnswer(ctx context.Context) error {
	d, jid, h := r.device, r.jid, r.history
	if r.savedAnswer != nil {
		return d.recordSavedAnswer(jid, recoveredSavedAnswer)
	}
	v, err := d.recoverAnswer(ctx, jid, h.model, r.delivery)
	if err != nil {
		return d.noAnswerToSettle(jid, err.Error(), r.job.Fee, r.openedHeight)
	}
	if saved, err := d.keepAnswer(jid, v); err != nil {
		if !saved {
			return fmt.Errorf("%w. To recover the answer, restore write access to the private answer file and retry with the original relay", err)
		}
		return err
	}
	if err := printAnswer(r.out, v.answer, false); err != nil {
		return fmt.Errorf("print saved answer: %w. Read the answer in %q", err, d.journal.jobFile(jid, ".answer"))
	}

	return nil
}

func (r *settlementReview) checkAttempts(ctx context.Context) error {
	d, jid, h, acct := r.device, r.jid, r.history, r.account
	proved := false
	for _, st := range h.attempts {
		res, err := d.node.txByHash(ctx, st.hash)
		if errors.Is(err, errNotFound) {
			if acct.Sequence == st.seq {
				continue
			}
			if acct.Sequence > st.seq {
				occupant, err := d.sequenceOccupant(ctx, h.chain, st.seq, acct.Number)
				if err != nil {
					return fmt.Errorf("a signed settlement remains unresolved: %w", err)
				}
				if strings.EqualFold(occupant.Hash, st.hash) {
					return errors.New("the sequence index found the signed settlement but its receipt is unresolved")
				}
				// The occupant shows this attempt can no longer land, but the node that serves the
				// proof is not checked against the validators: a lying node could hide an attempt
				// that did land. Its fee stays reserved under its sequence (settlementHistory.feeLimit).
				proved = true
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("a signed settlement remains unresolved: %w", err)
		}
		if res.Code == 0 || acct.Sequence <= st.seq {
			return errors.New("a signed settlement conflicts with the open record or account sequence")
		}
	}
	if proved {
		rec, err := r.readJob(ctx)
		if err != nil {
			return err
		}
		if !rec.open() {
			r.retry = false
			return fmt.Errorf("the escrow is no longer open (read %q). Check the job with `dendrad query jobs get-job %s`", rec.State, jid)
		}
	}

	return nil
}

func (r *settlementReview) send(ctx context.Context, gasPrice string) error {
	d, jid, h, acct := r.device, r.jid, r.history, r.account
	limit, err := h.feeLimit(acct.Sequence)
	if err != nil {
		r.retry = false
		return fmt.Errorf("%w. Check the recorded budget and signed fees in the journal", err)
	}
	price, err := d.gasPrice(ctx, gasPrice)
	if err != nil {
		if gasPrice != "" {
			r.retry = false
			return fmt.Errorf("%w. Supply a valid --gas-price", err)
		}
		return err
	}
	st, err := d.signAndSend(ctx, jid, "settle", []sdk.Msg{settleMsg(d.addr, jid, h.escrow, settleThresholdBps)}, price, limit, &acct.Sequence, false)
	if st.Attempted {
		r.action = fmt.Sprintf("settlement %s may have been sent", st.Hash)
	}
	if d.jerr != nil {
		r.retry = false
		return fmt.Errorf("%w. Restore write access to the journal", err)
	}
	if err != nil {
		return err
	}
	r.action = "sent settlement " + st.Hash
	res, err := d.node.included(ctx, st.Hash, openTxWait, time.Second)
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return fmt.Errorf("settlement failed in its block (code %d)", res.Code)
	}
	rec, err := r.readJob(ctx)
	if err != nil {
		return err
	}
	acct, err = d.node.account(ctx, d.addr)
	if err != nil {
		return err
	}
	if !rec.paid() || acct.Sequence <= st.Sequence {
		return fmt.Errorf("read state %q and sequence %d, expected a paid job and sequence past %d", rec.State, acct.Sequence, st.Sequence)
	}
	return r.confirm(rec.State, "sent settlement")
}

func (d *device) noAnswerToSettle(jid, why string, escrow, openedHeight uint64) error {
	opening := "the opening block"
	if openedHeight > 0 {
		opening = fmt.Sprintf("opening block %d", openedHeight)
	}
	return fmt.Errorf("%s. Expected a saved or displayed verified answer, or a delivery that can still recover it. "+
		"Restore a backup of the private answer at %q with its matching journal, then run settle %s. You can also restore the original delivery at %q if the journal names the opening client and the original relay still has the answer. "+
		"Check the job with `dendrad query jobs get-job %s`. Under the chain's expiry rule, an open escrow with no payable commitment can be refunded at %s plus the effective job_expiry_blocks at opening. The refund returns the full %d udndr escrow, while transaction fees stay spent. "+
		"A payable commitment can keep the escrow held even after expiry. If you cannot recover the answer, ask the miner to settle the job on chain with `dendrad tx jobs settle-semantic`",
		why, d.journal.jobFile(jid, ".answer"), jid, d.journal.jobFile(jid, ".delivery.json"), jid, opening, escrow)
}
