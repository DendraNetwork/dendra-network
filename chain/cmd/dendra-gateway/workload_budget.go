package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// Each job retains its allowance and last signed timeout across process restarts.
type signerReservation struct {
	Address, Job, Day                   string
	Fee, Gas, Head, Spent, Today, Until int64
	SettlementOnly                      bool `json:",omitempty"`
	Calls                               int
}

func (c *chainClient) budgetSnapshot(address, job string) (workloadbudget.History, error) {
	return c.budgetSnapshotWithHash(address, job, "")
}

func (c *chainClient) budgetSnapshotWithHash(address, job, hash string) (workloadbudget.History, error) {
	network, err := c.chainID()
	if err != nil {
		return workloadbudget.History{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	get := func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, c.http, c.restBase(), path, height, out)
	}
	day := time.Now().UTC().Format(time.DateOnly)
	h, err := c.historyReader.ReadWithHash(ctx, get, address, network, day, job, hash)
	if err != nil {
		return h, err
	}
	life := c.stopping
	if life == nil {
		life = context.Background()
	}
	c.historyReader.CheckDaily(life, get)
	if time.Now().UTC().Format(time.DateOnly) != day {
		return h, errors.New("UTC day changed during signer admission")
	}
	return h, nil
}

func (r *signerReservation) UnmarshalJSON(raw []byte) error {
	type fieldsOnly signerReservation
	var err error
	// The writer always emits every field, including zero expenditures.
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, field := range []string{"Address", "Job", "Day", "Fee", "Gas", "Head", "Spent", "Today", "Until", "Calls"} {
		if v := fields[field]; len(v) == 0 || string(v) == "null" {
			return errors.New("incomplete signer reservation")
		}
	}
	if err = json.Unmarshal(raw, (*fieldsOnly)(r)); err != nil {
		return err
	}
	_, dateErr := time.Parse(time.DateOnly, r.Day)
	if r.Fee < 1 || r.Gas < 1 || r.Gas > (math.MaxInt64-r.Fee)/(1+workloadbudget.PricedSettlements) {
		return errors.New("invalid signer amounts")
	}
	if dateErr != nil || !workloadID.MatchString(r.Job) || !reAddress.MatchString(r.Address) || r.Head < 1 || r.Today < 0 || r.Spent < r.Today || r.Until < r.Head || r.Calls < 0 || r.Calls > 1+workloadbudget.PricedSettlements {
		return errors.New("invalid signer reservation")
	}
	return nil
}

// On upgrade, the old journal may contain a CLI call whose inclusion is still possible.
func checkPriorReceipts(root, current string, head int64) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == current || !workloadID.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if err := declarationWindow(dir, head); err != nil {
			return err
		}
		intent, err := readAcknowledgedSettlement(dir)
		if err != nil || head <= intent.Until {
			return errors.New("previous workload debit still unresolved")
		}
		raw, err := os.ReadFile(filepath.Join(dir, "reply"))
		if err != nil {
			return err
		}
		var saved privateJournalEntry
		var doc struct {
			Workload *workloadReceipt
			Status   string
		}
		if json.Unmarshal(raw, &saved) != nil || json.Unmarshal(saved.Body, &doc) != nil {
			return errors.New("unreadable prior workload receipt")
		}
		if saved.Pending != nil && saved.pendingWindowEnded(entry.Name(), head) || saved.Pending == nil && saved.Status == 410 && doc.Status == "acknowledged" {
			continue
		}
		if r := doc.Workload; r != nil && r.JobID == entry.Name() && (r.Unsent || r.NoDebit || r.OpenUntil > 1 && r.DebitUntil >= r.OpenUntil && head > r.DebitUntil) {
			continue
		}
		return errors.New("previous workload debit still unresolved")
	}
	return nil
}

func (r signerReservation) checkHistory(h workloadbudget.History) error {
	day := h.Time.UTC().Format(time.DateOnly)
	if r.SettlementOnly && (r.Calls < 1 || h.OpenFees[r.Job] != r.Fee) {
		return errors.New("missing indexed opening for the gas reservation")
	}
	if day < r.Day || h.Head < r.Head || h.Total < r.Spent || day == r.Day && h.Today < r.Today {
		return errors.New("signer debit history went backwards")
	}
	return nil
}

func (r signerReservation) covers(h workloadbudget.History, cfg *config, maximum int64) error {
	if err := r.checkHistory(h); err != nil {
		return err
	}
	if maximum <= 0 || maximum > cfg.dayBudget-(h.Today-h.RefundedToday) || maximum > cfg.totalBudget-(h.Total-h.Refunded) {
		return errors.New("signer budget cannot cover the reserved escrow and gas")
	}
	return nil
}

// The whole set is replaced atomically. Older signers reject this format.
type reservationBook struct {
	Refunds      workloadbudget.Refunds      `json:",omitempty"`
	AuditRefunds workloadbudget.AuditRefunds `json:",omitempty"`
	Version      int
	Jobs         map[string]signerReservation
}

func readBook(root string) (reservationBook, error) {
	book := reservationBook{Refunds: workloadbudget.Refunds{}}
	raw, err := os.ReadFile(filepath.Join(root, "budget"))
	if err != nil {
		return book, err
	}
	if err = json.Unmarshal(raw, &book); err != nil {
		return book, err
	}
	if book.Version == 0 {
		var r signerReservation
		err := json.Unmarshal(raw, &r)
		if err != nil {
			return book, err
		}
		return reservationBook{Refunds: workloadbudget.Refunds{}, Version: 4, Jobs: map[string]signerReservation{r.Job: r}}, nil
	}
	if (book.Version != 4 && book.Version != 5) || book.Jobs == nil || book.Version == 4 && len(book.Jobs) == 0 || len(book.Jobs) > workloadbudget.MaxConcurrency {
		return book, errors.New("invalid signer budget")
	}
	return book, nil
}

func readJobReservation(root, id string) (signerReservation, error) {
	book, err := readBook(root)
	if err != nil {
		return signerReservation{}, err
	}
	r, ok := book.Jobs[id]
	if !ok || r.Job != id {
		return r, errors.New("missing private signer reservation")
	}
	return r, nil
}

func (b reservationBook) save(root string, r signerReservation) error {
	b.Version = 5
	b.Jobs[r.Job] = r
	return storeJournalJSON(root, "budget", b)
}

// An authenticated, terminal refusal rules out every debit for this opening.
func releaseRefusedReservation(root, id string, reply workloadReply) error {
	if reply.Status != 409 {
		return nil
	}
	var doc struct{ Workload workloadReceipt }
	if err := json.Unmarshal(reply.Body, &doc); err != nil {
		return err
	}
	r := doc.Workload
	if r.JobID != id || !r.Refused || !(r.Unsent || r.NoDebit) || r.UnknownBroadcast || len(r.Hashes) > 0 {
		return nil
	}
	lock, err := lockWorkloadBudget(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	book, err := readBook(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, exists := book.Jobs[id]; !exists {
		return nil
	}
	delete(book.Jobs, id)
	book.Version = 5
	return storeJournalJSON(root, "budget", book)
}

// The job lock proves that an expired opening has no live handler that could use it.
func quiescent(root, id string, head int64) (bool, error) {
	dir := filepath.Join(root, id)
	lock, busy, err := lockWorkloadJournal(dir)
	if err != nil || busy {
		return false, err
	}
	defer lock.Close()
	raw, err := os.ReadFile(filepath.Join(dir, "reply"))
	if err != nil {
		return false, err
	}
	var entry privateJournalEntry
	if json.Unmarshal(raw, &entry) != nil || entry.Status < 200 || entry.Status > 599 || len(entry.Body) == 0 {
		return false, errors.New("invalid prior receipt")
	}
	return entry.Pending == nil || entry.pendingWindowEnded(id, head), nil
}

func (c *chainClient) available(root string, b reservationBook, h workloadbudget.History, address, id string, maximum int64) error {
	balance, err := c.workloadBalance(address, h.Head)
	if err != nil {
		return err
	}
	r := b.Jobs[id]
	for key, r := range b.Jobs {
		if key != r.Job || r.Address != address {
			return errors.New("invalid prior signer reservation")
		}
		if key == id {
			continue
		}
		if err = r.checkHistory(h); err != nil {
			return err
		}
		if h.Head > r.Until {
			// A confirmed settlement closes the old allowances even if a
			// crash left a pending journal entry behind.
			if r.Calls > 0 && h.OpenFees[key] == r.Fee && h.Openings[key].Hash == "" {
				delete(b.Jobs, key)
				continue
			}
			done, err := quiescent(root, key, h.Head)
			if err != nil {
				return err
			}
			if done {
				delete(b.Jobs, key)
				continue
			}
		}
		// An indexed opening cannot spend its escrow or its opening gas a second time.
		held := r.Fee + r.Gas*(1+workloadbudget.PricedSettlements)
		if r.Calls > 0 && h.OpenFees[key] == r.Fee {
			held = r.Gas * workloadbudget.PricedSettlements
		}
		if r.SettlementOnly {
			if h.OpenFees[key] == r.Fee && h.Openings[key].Hash == "" {
				continue
			}
			held = r.Gas
		}
		if held > math.MaxInt64-maximum {
			return errors.New("active jobs exhaust signer allowance")
		}
		maximum += held
	}
	var get, rpc workloadbudget.ReadJSON
	refundCtx := context.Background()
	// Only a new admission polls for refunds. Signing reuses the proofs saved at
	// reservation time so additional job lookups cannot consume the price window.
	if _, reserved := b.Jobs[id]; !reserved {
		var cancel context.CancelFunc
		refundCtx, cancel = context.WithTimeout(refundCtx, 500*time.Millisecond)
		defer cancel()
		get = func(_ context.Context, path string, height int64, out any) error {
			return workloadbudget.GetAt(refundCtx, c.http, c.restBase(), path, height, out)
		}
		rpc = func(ctx context.Context, path string, height int64, out any) error {
			return workloadbudget.GetAt(ctx, c.http, c.rpcBase(), path, height, out)
		}
	}
	if b.Refunds == nil {
		b.Refunds = workloadbudget.Refunds{}
	}
	if b.AuditRefunds == nil {
		b.AuditRefunds = workloadbudget.AuditRefunds{}
	}
	before := len(b.Refunds) + len(b.AuditRefunds)
	if err = h.InspectOpenings(context.Background(), get, address, b.Refunds, "", &c.refundCursor); err != nil {
		return err
	}
	if err = c.auditRefundReader.Inspect(refundCtx, rpc, &h, b.Refunds, b.AuditRefunds); err != nil {
		return err
	}
	if len(b.Refunds)+len(b.AuditRefunds) > before {
		// Retain a proven refund even when the remaining budget refuses this admission.
		b.Version = 5
		if err := storeJournalJSON(root, "budget", b); err != nil {
			return err
		}
	}
	if err = r.covers(h, c.cfg, maximum); err != nil {
		return err
	}
	if maximum > balance-c.cfg.workloadFloor {
		return errors.New("insufficient signer allowance after active reservations")
	}
	return nil
}

func (c *chainClient) workloadBalance(address string, height int64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return workloadbudget.BalanceAt(ctx, func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, c.http, c.restBase(), path, height, out)
	}, address, height)
}

func (c *chainClient) reserveWorkload(m *txMeter, fee int64) error {
	addr, err := c.fromAddress(c.cfg.paidClient)
	if err != nil {
		return err
	}
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	lock, err := lockWorkloadBudget(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	h, err := c.budgetSnapshot(addr, "")
	if err != nil {
		return err
	}
	book, err := readBook(root)
	if os.IsNotExist(err) {
		if err = checkPriorReceipts(root, m.workloadID, h.Head); err != nil {
			return err
		}
		book = reservationBook{Refunds: workloadbudget.Refunds{}, Version: 4, Jobs: map[string]signerReservation{}}
	} else if err != nil {
		return err
	}
	if _, ok := book.Jobs[m.workloadID]; ok {
		return errors.New("signer reservation already exists")
	}
	gas := c.cfg.gasReserve
	if fee < 1 || gas < 1 || gas > (math.MaxInt64-fee)/(1+workloadbudget.PricedSettlements) || (m.openingQuote == nil && (h.Head < m.openUntil-1 || h.Head > m.openUntil)) {
		return errors.New("invalid or expired signer quote")
	}
	if err = c.available(root, book, h, addr, m.workloadID, fee+gas*(1+workloadbudget.PricedSettlements)); err != nil {
		return err
	}
	if len(book.Jobs) >= workloadbudget.MaxConcurrency {
		return errors.New("signer concurrency limit reached")
	}
	r := signerReservation{Address: addr, Job: m.workloadID, Day: h.Time.UTC().Format(time.DateOnly), Fee: fee, Gas: gas, Head: h.Head, Spent: h.Total, Today: h.Today, Until: max(h.Head, m.openUntil)}
	if err = book.save(root, r); err != nil {
		return err
	}
	m.reservation = &r
	return nil
}

var errExpiredSigningHeight = errors.New("expired or inconsistent private signing height")

// Consume a slot after simulation, before the CLI can sign. An ambiguous call
// keeps its slot until an indexed head is strictly past the signed timeout.
func (c *chainClient) consumeWorkload(m *txMeter, address, op, amount string, signedUntil int64) error {
	root := filepath.Join(c.cfg.homeDir, "workload-receipts")
	lock, err := lockWorkloadBudget(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	book, err := readBook(root)
	if err != nil {
		return err
	}
	r := book.Jobs[m.workloadID]
	if r != *m.reservation || r.Address != address || r.Job != m.workloadID || r.Gas != c.cfg.gasReserve {
		return errors.New("private signer reservation mismatch")
	}
	maximum := r.Gas
	switch op {
	case "open-job":
		if r.Calls != 0 || amount != strconv.FormatInt(r.Fee, 10) {
			return errors.New("opening reservation is spent or mismatched")
		}
		maximum = r.Fee + r.Gas*(1+workloadbudget.PricedSettlements)
	case "settle-semantic":
		if r.Calls < 1 || r.Calls > workloadbudget.PricedSettlements || m.legacy == nil && (m.delivery == nil || m.delivery.Answer == "") {
			return errors.New("settlement has no accepted answer or gas slot")
		}
	default:
		return fmt.Errorf("unsupported private transaction %s", op)
	}
	h, err := c.budgetSnapshot(address, m.workloadID)
	if err != nil {
		return err
	}
	window := int64(workloadbudget.SettlementBlocks)
	if m.retryUntil > 0 {
		window = workloadbudget.LateSettlementBlocks
	}
	if signedUntil <= h.Head || signedUntil > m.debitUntil || signedUntil-h.Head > window || m.debitUntil < r.Until {
		if signedUntil <= h.Head {
			return errExpiredSigningHeight
		}
		return fmt.Errorf("inconsistent private signing height: signed until %d, indexed head %d, required at most %d blocks ahead, within debit until %d and not below reserved until %d",
			signedUntil, h.Head, window, m.debitUntil, r.Until)
	}
	if op == "open-job" && r.Day != h.Time.UTC().Format(time.DateOnly) {
		return errors.New("opening reservation is from an earlier UTC day")
	}
	if op == "settle-semantic" && (len(h.Receipts) == 0 || h.FailedOpen || h.Settled || h.Declared()) {
		return errors.New("no indexed unpaid opening for this settlement")
	}
	if op == "settle-semantic" {
		if err := declarationWindow(filepath.Join(root, r.Job), h.Head); err != nil {
			return err
		}
	}
	if op == "settle-semantic" && m.primary != "" {
		model := m.quotedModel
		if m.delivery != nil {
			model = m.delivery.Model
		}
		if err := c.unpaidPrimaryAt(r.Job, m.primary, address, model, r.Fee, h.Head); err != nil {
			return err
		}
	}
	if err = c.available(root, book, h, address, r.Job, maximum); err != nil {
		return err
	}
	if m.retryUntil > 0 {
		// Budget, balance and commit reads may have crossed the signed height.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		latest, err := c.latestHeight(ctx)
		opening := workloadReceipt{JobID: r.Job}
		if m.delivery != nil {
			opening = m.delivery.Opening
		}
		if err != nil || latest < h.Head || latest >= signedUntil || !settlementHistory(h, opening, m.legacy) {
			why := "the indexed opening changed"
			switch {
			case err != nil:
				why = "the head is unreadable: " + err.Error()
			case latest < h.Head:
				why = "the head is below the indexed head"
			case latest >= signedUntil:
				why = "the head reached the signed timeout"
			}
			return fmt.Errorf("late settlement window or indexed opening changed before signing: %s (head %d, indexed head %d, signed until %d); nothing signed",
				why, latest, h.Head, signedUntil)
		}
	}
	// The signed timeout never passes the height the driver saved before asking.
	if m.retryUntil > 0 && signedUntil > m.retryUntil {
		return fmt.Errorf("signed timeout %d above driver authorization %d; nothing signed", signedUntil, m.retryUntil)
	}
	r.Calls++
	r.Until, r.Head, r.Day, r.Spent, r.Today = m.debitUntil, h.Head, h.Time.UTC().Format(time.DateOnly), h.Total, h.Today
	if err = book.save(root, r); err != nil {
		return err
	}
	*m.reservation = r
	if r.Day != time.Now().UTC().Format(time.DateOnly) {
		return errors.New("UTC day changed before private signing")
	}
	return nil
}
