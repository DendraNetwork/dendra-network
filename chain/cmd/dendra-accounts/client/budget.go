package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"time"
)

type jobSlot struct {
	DeclarationGas    int64                              `json:"declaration_gas_udndr,omitempty"`
	Declaration       *workloadbudget.DeclarationAttempt `json:"declaration,omitempty"`
	AwaitingReply     bool                               `json:"awaiting_reply,omitempty"`
	PendingOccurrence string                             `json:"pending_occurrence,omitempty"`
	Unarchived        *answerLine                        `json:"unarchived_answer,omitempty"`
	SettlementHold    string                             `json:"settlement_hold,omitempty"`
	SettlementGas     int64                              `json:"settlement_gas_udndr,omitempty"`
	QuotaHeld         bool                               `json:"quota_held,omitempty"`
	Journal           string                             `json:"gateway_journal,omitempty"`
	Ack               string                             `json:"ack,omitempty"`
	Pending           string                             `json:"pending"`
	Active            *workloadobs.Job                   `json:"active,omitempty"`
	Reservation       int64                              `json:"reserved_udndr,omitempty"`
}

type state struct {
	jobSlot       // The selected worker. Version 2 and 3 kept this slot at the top level.
	openFees      map[string]int64
	worker        int
	debitHead     int64
	PaymentHeight int64                       `json:"payment_observed_height,omitempty"`
	PaidElsewhere map[string]int64            `json:"paid_opening_heights,omitempty"`
	Refunds       workloadbudget.Refunds      `json:"refund_heights,omitempty"`
	Gross         int64                       `json:"gross_udndr,omitempty"`
	DayGross      int64                       `json:"day_gross_udndr,omitempty"`
	Detached      map[string]*workloadobs.Job `json:"unserved,omitempty"`

	Slots       map[int]jobSlot  `json:"workers"`
	DayBudget   int64            `json:"day_cap,omitempty"`
	TotalBudget int64            `json:"total_cap,omitempty"`
	Use         map[string]usage `json:"usage"`
	Version     int              `json:"version"`
	Address     string           `json:"address"`
	Day         string           `json:"day"`
	Spent       int64            `json:"spent_udndr"`
	DaySpent    int64            `json:"day_spent_udndr"`
	LastRefused string           `json:"last_refused,omitempty"`
	Questions   int              `json:"questions"`
	Next        int              `json:"next"`
}

func approvalStamp(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Nlink != 1 {
		return "", errors.New("the owner budget file was withdrawn or replaced")
	}
	return fmt.Sprintf("%d:%d:%d", st.Ino, st.Ctim.Sec, st.Ctim.Nsec), nil
}
func (c config) checkApproval() error {
	stamp, err := approvalStamp(c.approvalPath)
	if err != nil {
		return err
	}
	if stamp != c.approval {
		return errors.New("the owner budget changed; confirm the new limit before restarting")
	}
	return nil
}

func lockData(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot lock workload data: %w", err)
	}
	return f, nil
}

func loadState(path string) (state, error) {
	return loadWorker(path, 0)
}

func loadWorker(path string, worker int) (state, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return state{}, err
	}
	return decodeWorker(raw, worker)
}

func decodeState(raw []byte) (state, error) {
	return decodeWorker(raw, 0)
}

func decodeWorker(raw []byte, worker int) (state, error) {
	var s state
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return s, err
	}
	for _, key := range []string{"version", "address", "day", "spent_udndr", "day_spent_udndr", "questions", "next", "pending"} {
		if v := fields[key]; v == nil || string(v) == "null" {
			return s, fmt.Errorf("budget state is missing %s", key)
		}
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, err
	}
	if s.PendingOccurrence != "" && s.Pending != "unresolved" {
		return s, errors.New("budget occurrence has no unresolved reservation")
	}
	if _, err := time.Parse(time.DateOnly, s.Day); err != nil || (s.Version < 2 || s.Version > 5) || s.Address == "" || s.Spent < 0 || s.DaySpent < 0 || s.DaySpent > s.Spent || s.Questions < 0 || s.Questions > hardQuestionsPerDay || s.Next < 0 {
		return s, errors.New("invalid budget checkpoint")
	}
	if s.Version == 5 {
		if s.Gross < s.Spent || s.DayGross < s.DaySpent || s.DayGross > s.Gross {
			return s, errors.New("invalid gross debit checkpoint")
		}
		for id, j := range s.Detached {
			if j == nil || id != j.JobID || j.Fee <= 0 || j.Stages["open"].Height < 1 {
				return s, errors.New("invalid unserved job checkpoint")
			}
		}
	}
	if s.Version >= 3 {
		if _, ok := fields["usage"]; !ok {
			return s, errors.New("missing class usage")
		}
		valid := func(slot jobSlot) bool {
			if slot.Declaration != nil {
				a := slot.Declaration
				if slot.Active == nil || a.Height <= 0 || a.Height > math.MaxInt64-workloadbudget.DeclarationWindow ||
					a.Attempts < 0 || a.Attempts > workloadbudget.MaxDeclarationAttempts ||
					slot.DeclarationGas < 0 || a.Final && slot.DeclarationGas == 0 || slot.DeclarationGas > 0 && a.Attempts == 0 {
					return false
				}
			} else if slot.DeclarationGas != 0 {
				return false
			}
			if slot.SettlementGas < 0 || slot.SettlementGas > 0 && (slot.Active == nil || slot.SettlementGas > slot.Reservation-slot.Active.Fee) {
				return false
			}
			return (slot.Active == nil && slot.Pending == "" && slot.Reservation == 0 && !slot.QuotaHeld) ||
				(slot.Active != nil && slot.Pending != "" && slot.Active.JobID == slot.Pending && slot.Active.Stages != nil && slot.Reservation >= slot.Active.Fee && slot.Active.Fee > 0 && slot.Reservation <= workloadbudget.LifetimeLimit)
		}
		if !valid(s.jobSlot) {
			return s, errors.New("incomplete workload reservation")
		}
		if s.Version >= 4 {
			if s.Slots == nil || s.jobSlot != (jobSlot{}) {
				return s, errors.New("missing or ambiguous worker reservations")
			}
			seen := map[string]bool{}
			for i, slot := range s.Slots {
				if i < 0 || i >= workloadbudget.MaxConcurrency || !valid(slot) || slot.PendingOccurrence != "" || slot.Pending == "" && slot.Ack == "" && slot.Unarchived == nil || (slot.Pending != "" && seen[slot.Pending]) {
					return s, errors.New("invalid worker reservation")
				}
				seen[slot.Pending] = true
			}
		}
		for _, u := range s.Use {
			if u.Reserved < 0 || u.Turns < 0 || u.Turns > hardQuestionsPerDay || u.Refused < 0 || u.Refused > hardQuestionsPerDay {
				return s, errors.New("invalid class reservation")
			}
		}
	}
	if s.Version < 4 {
		if len(s.Slots) > 0 {
			return s, errors.New("unexpected worker reservations in legacy checkpoint")
		}
		s.Slots = map[int]jobSlot{}
		if s.Pending != "" || s.Ack != "" || s.Unarchived != nil {
			s.Slots[0] = s.jobSlot
		}
	}
	s.worker = worker
	s.jobSlot = s.Slots[worker]
	delete(s.Slots, worker)
	return s, nil
}

func saveState(path string, s state) error {
	if s.Version >= 4 {
		slots := maps.Clone(s.Slots)
		if slots == nil {
			slots = map[int]jobSlot{}
		}
		if s.Pending != "" || s.Ack != "" || s.Unarchived != nil {
			slots[s.worker] = s.jobSlot
		}
		s.Slots = slots
		s.jobSlot = jobSlot{}
	} else if s.worker != 0 {
		s.jobSlot = s.Slots[0]
		s.Slots = nil
	}
	return writeJSON(path, s)
}
func writeJSON(path string, value any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".budget-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type history struct {
	indexed      workloadbudget.History
	total, today int64
	settled      bool
	head         int64
	cost         int64
	receipts     []receipt
}

func (s *state) observe(day string, h history) error {
	if h.total < max(s.Spent, s.Gross) || day == s.Day && h.today < max(s.DaySpent, s.DayGross) {
		return errors.New("indexed debit history went backwards")
	}
	if day > s.Day {
		s.Day = day
		s.Questions = 0
	}
	s.openFees = h.indexed.OpenFees
	s.debitHead = h.head
	s.Gross, s.DayGross = h.total, h.today
	s.Spent, s.DaySpent = h.total-h.indexed.Refunded, h.today-h.indexed.RefundedToday
	if h.settled && s.Active == nil {
		s.Pending = ""
	}
	return nil
}

func (s *state) rememberPayment(j *workloadobs.Job, o workloadbudget.Opening, h history) {
	if s.PaidElsewhere == nil {
		s.PaidElsewhere = map[string]int64{}
	}
	s.PaidElsewhere[o.Hash] = h.head
	s.PaymentHeight = max(s.PaymentHeight, h.head)
	s.trimPayments()
	j.Stages["payment_observed"] = workloadobs.Stage{Height: h.head, Time: &h.indexed.Time}
}

// Evicted hashes re-enter pinned polling. The height guard survives eviction.
func (s *state) trimPayments() {
	const limit = 128
	if len(s.PaidElsewhere) <= limit {
		return
	}
	hashes := slices.SortedFunc(maps.Keys(s.PaidElsewhere), func(a, b string) int {
		return cmp.Or(cmp.Compare(s.PaidElsewhere[a], s.PaidElsewhere[b]), cmp.Compare(a, b))
	})
	for _, hash := range hashes[:len(hashes)-limit] {
		delete(s.PaidElsewhere, hash)
	}
}

func (w *workload) reconcileRefunds(ctx context.Context, s *state, h *history) error {
	if s.Refunds == nil {
		s.Refunds = workloadbudget.Refunds{}
	}
	// Import the high-water mark from checkpoints written before the cache was bounded.
	for _, height := range s.PaidElsewhere {
		s.PaymentHeight = max(s.PaymentHeight, height)
	}
	if h.head < s.PaymentHeight {
		return errors.New("payment outside indexed history")
	}
	// External settlement has no transaction in this signer's sequence. Remember
	// the pinned payment proof so it drops out of the rotation across restarts.
	for id, o := range h.indexed.Openings {
		if at, ok := s.PaidElsewhere[o.Hash]; ok {
			if at < o.Height || at > h.head {
				return errors.New("payment outside indexed history")
			}
			delete(h.indexed.Openings, id)
		}
	}
	s.trimPayments()
	if err := h.indexed.InspectOpenings(ctx, w.getAt, s.Address, s.Refunds, s.Pending, &w.refundCursor); err != nil {
		return err
	}
	for id, j := range s.Detached {
		opening, ok := h.indexed.Openings[id]
		paid := opening.Paid()
		// Read removes an opening only after this signer successfully settles it.
		ownSettlement := !ok && h.indexed.OpenFees[id] == j.Fee
		if paid || ownSettlement {
			indexed, err := w.debits(ctx, h.indexed.Time.UTC().Format(time.DateOnly), id)
			if err != nil {
				return err
			}
			if indexed.head < h.head || indexed.indexed.OpenFees[id] != j.Fee || ownSettlement && !indexed.settled {
				continue
			}
			var previouslyCharged int64
			for _, d := range j.Debits {
				previouslyCharged += d.Amount
			}
			if indexed.cost < previouslyCharged {
				continue
			}
			j.Cost = &indexed.cost
			j.Debits = nil
			if paid {
				s.rememberPayment(j, opening, *h)
			}
			for _, r := range indexed.receipts {
				for _, m := range r.Tx.Body.Messages {
					if m.JobID == id && m.Creator == s.Address {
						if err := appendDebit(j, r, m.Type, s.Address); err != nil {
							return err
						}
						break
					}
				}
				if *r.Code == 0 && len(r.Tx.Body.Messages) == 1 && r.Tx.Body.Messages[0].Type == "/dendra.jobs.v1.MsgSettleSemantic" {
					mark(j, "settle", r)
				}
			}
			if err := w.put(ctx, j); err != nil {
				return err
			}
			if s.Day == admissionDay(j) {
				u := s.Use[j.Model]
				u.Reserved += indexed.cost - previouslyCharged
				s.Use[j.Model] = u
			}
			delete(s.Detached, id)
			continue
		}
		if !ok || s.Refunds[opening.Hash] == 0 {
			continue
		}
		// Include any failed settlement gas already present at detachment.
		cost := -opening.Fee
		for _, d := range j.Debits {
			cost += d.Amount
		}
		j.Cost = &cost
		j.Stages["refund_observed"] = workloadobs.Stage{Height: s.Refunds[opening.Hash]}
		if err := w.put(ctx, j); err != nil {
			return err
		}
		if s.Day == admissionDay(j) {
			u := s.Use[j.Model]
			u.Reserved -= opening.Fee
			s.Use[j.Model] = u
		}
		delete(s.Detached, id)
	}
	return nil
}

func (w *workload) decide(s *state, bal, maximum int64) string {
	if s.Pending != "" {
		return "alert: the previous workload payment needs reconciliation"
	}
	if why := w.fundsAvailable(s, bal, maximum); why != "" {
		return why
	}
	questions := s.Questions
	for _, slot := range s.Slots {
		if slot.QuotaHeld && admissionDay(slot.Active) == s.Day {
			questions++
		}
	}
	if questions >= w.cfg.questionLimit {
		return "the day's question limit is reached"
	}
	return ""
}

func (slot jobSlot) declarationInFlight(head int64) bool {
	return slot.Declaration != nil && slot.DeclarationGas > 0 && head <= slot.Declaration.Height+workloadbudget.DeclarationWindow
}

func (w *workload) fundsAvailable(s *state, bal, maximum int64) string {
	for _, slot := range s.Slots {
		if slot.Unarchived != nil {
			return "a previous workload reply needs archiving"
		}
		if slot.Pending != "" && slot.Active == nil {
			return "legacy payment needs reconciliation"
		}
		held := slot.Reservation
		if slot.Active != nil && slot.Active.Fee > 0 && s.openFees[slot.Pending] == slot.Active.Fee {
			gas := (held - slot.Active.Fee) / (1 + workloadbudget.PricedSettlements)
			held = gas * workloadbudget.PricedSettlements
			if slot.SettlementGas > 0 {
				held = slot.SettlementGas
			}
		}
		if slot.declarationInFlight(s.debitHead) {
			if held > math.MaxInt64-slot.DeclarationGas {
				return "outstanding declarations exceed available funds"
			}
			held += slot.DeclarationGas
		}
		if maximum > math.MaxInt64-held {
			return "outstanding reservations exceed available funds"
		}
		maximum += held
	}
	switch {
	case bal < w.cfg.floor || maximum > bal-w.cfg.floor:
		return "alert: balance below the floor or the maximum job cost"
	case maximum > w.cfg.total-s.Spent:
		return "alert: the total budget cannot cover the escrow and gas"
	case maximum > w.cfg.dayBudget-s.DaySpent:
		return "the day's budget cannot cover the escrow and gas"
	}
	return ""
}

func (w *workload) initialize(ctx context.Context) error {
	lock, err := lockData(w.cfg.dataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	path := filepath.Join(w.cfg.dataDir, "state.json")
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("a workload checkpoint already exists or is inaccessible")
	}
	day := w.now().UTC().Format(time.DateOnly)
	h, err := w.debits(ctx, day, "")
	if err != nil {
		return err
	}
	if _, err = w.readBalance(ctx); err != nil {
		return err
	}
	return saveState(path, state{Version: 2, Address: w.cfg.address, Day: day, Spent: h.total, DaySpent: h.today})
}

func (w *workload) getJSON(ctx context.Context, path string, out any) error {
	return w.getAt(ctx, path, 0, out)
}
func (w *workload) getAt(ctx context.Context, path string, height int64, out any) error {
	return workloadbudget.GetAt(ctx, w.http, w.cfg.rest, path, height, out)
}

type receipt struct {
	workloadbudget.Receipt
	revealMiner string
}

var hashPattern = regexp.MustCompile("^[A-Fa-f0-9]{64}$")

func (w *workload) debits(ctx context.Context, day, pending string) (history, error) {
	if pending == "unresolved" {
		pending = ""
	}
	indexed, err := w.historyReader.Read(ctx, w.getAt, w.cfg.address, w.cfg.network, day, pending)
	if err != nil {
		return history{}, err
	}
	h := history{indexed: indexed, head: indexed.Head, total: indexed.Total, today: indexed.Today, cost: indexed.Cost, settled: indexed.Settled}
	for _, r := range indexed.Receipts {
		h.receipts = append(h.receipts, receipt{Receipt: r})
	}
	return h, nil
}

// A torn append can belong to a different worker from the one visited first.
// Retry blocked replies after their owners have completed matching fragments.
func finishWorkerArchives(path string, s state) error {
	var pending []int
	if s.Unarchived != nil {
		pending = append(pending, s.worker)
	}
	for worker, slot := range s.Slots {
		if slot.Unarchived != nil {
			pending = append(pending, worker)
		}
	}
	for len(pending) > 0 {
		var blocked []int
		var partial error
		for _, worker := range pending {
			s, err := loadWorker(path, worker)
			if err != nil {
				return err
			}
			if err := finishArchive(path, &s); err != nil {
				if !errors.Is(err, errPartialReply) {
					return err
				}
				blocked = append(blocked, worker)
				partial = err
			}
		}
		if len(blocked) == len(pending) {
			return partial
		}
		pending = blocked
	}
	return nil
}
