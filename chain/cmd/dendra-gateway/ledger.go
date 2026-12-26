package main

import (
	"encoding/json"
	"math/big"
	"strings"
	"time"
)

// The free budget's ledger: what the free questions of the day cost the gateway's key, kept with
// the token counters in the quota file (quota.go::save, one atomic write) so that a restart
// resumes the day's tally. A question is admitted against four limits, all before anything is
// broadcast: the paid tokens of its bucket, the questions in flight, the day's budget, and the
// key's balance less every reservation in flight. Its reservation is on disk before its first
// transaction; it is replaced by what the broadcasts proved (questionSpend), and a reservation
// a crash left in flight is spent at the next start. The ledger over-counts, never under: what
// comes back to the key later (an unserved escrow refunded at expiry, a hold returned by an
// audit) is never credited back.

// inflightRec is one reservation in flight: the day it counts in, and its amount in udndr.
type inflightRec struct {
	Day   string `json:"day"`
	Udndr int64  `json:"udndr"`
}

// ledgerFieldsValid checks the ledger's fields of a quota file: absent is the zero of each,
// present must be a whole non-negative number (spent), reservations with a real day and an
// amount above zero (inflight), and whole non-negative counters (issued).
func ledgerFieldsValid(fields map[string]json.RawMessage, doc *quotaFileDoc) bool {
	if raw, has := fields["spent_udndr"]; has {
		if !reDigits.Match(raw) || doc.Spent == nil || *doc.Spent < 0 {
			return false
		}
	}
	if raw, has := fields["issued"]; has {
		if !validCounterJSON(raw) || !nonnegative(doc.Issued) {
			return false
		}
	}
	if raw, has := fields["inflight"]; has {
		var rows map[string]map[string]json.RawMessage
		if json.Unmarshal(raw, &rows) != nil || rows == nil {
			return false
		}
		for _, row := range rows {
			if !reDigits.Match(row["udndr"]) {
				return false
			}
		}
		for _, rec := range doc.Inflight {
			date, err := time.Parse("2006-01-02", rec.Day)
			if err != nil || date.Format("2006-01-02") != rec.Day || rec.Udndr <= 0 {
				return false
			}
		}
	}
	return true
}

// loadLedger takes the ledger of a valid file. A reservation still in flight is spent: the
// question it covered may have broadcast before the process stopped.
func (q *quotaState) loadLedger(doc *quotaFileDoc) {
	q.spent = 0
	if doc.Spent != nil {
		q.spent = *doc.Spent
	}
	q.issued = map[string]int64{}
	for k, v := range doc.Issued {
		q.issued[k] = v
	}
	q.inflight = doc.Inflight
	if q.resumeAt.IsZero() {
		q.chargeInterrupted()
	}
}

// During a migration hold the persisted reservations keep their own UTC dates.
// Charge them once the day on which admissions resume is known.
func (q *quotaState) chargeInterrupted() {
	for id, rec := range q.inflight {
		if rec.Day == q.day {
			q.spent = satAdd(q.spent, rec.Udndr)
		}
		q.logf("ledger: question %s was in flight when the gateway stopped -> its reservation (%d udndr) is spent", id, rec.Udndr)
	}
	q.inflight = map[string]inflightRec{}
}

// satAdd adds two non-negative amounts, saturating instead of wrapping.
func satAdd(a, b int64) int64 {
	if b > 0 && a > (1<<63-1)-b {
		return 1<<63 - 1
	}
	return a + b
}

// questionAsk is what a free question asks of the ledger.
type questionAsk struct {
	id            string   // the question's own id, the key of its reservation
	buckets       []string // the address and credential to which the limits apply
	tokens        int64    // the input estimate plus the whole output allowance
	udndr         int64    // the escrow plus the gas of every transaction the attempt may send
	tokensCharged bool     // an earlier attempt already used the question's token allowance
}

func (a questionAsk) tokenBuckets() []string {
	if a.tokensCharged {
		return nil
	}
	return a.buckets
}

// freeLimits are the caps of the free budget, from the configuration.
type freeLimits struct {
	maxInflight   int
	maxInflightIP int
}

// admit reserves a question, or refuses it with the status and code the page reads. balance reads
// the key's balance; it
// runs under admitMu and outside q.mu. Nothing of the question is reserved when it is refused.
func (q *quotaState) admit(a questionAsk, lim freeLimits, balance func() (int64, error)) (*failureMark, string) {
	return q.reserveFunds(a, &lim, balance)
}

// admitExpense reserves the gas of a settlement or of a declaration, which comes from the same ledger as the free questions.
// It takes no seat and needs none: a miner is paid while the visitors have them all. book ends it, never release.
func (q *quotaState) admitExpense(a questionAsk, balance func() (int64, error)) (*failureMark, string) {
	return q.reserveFunds(a, nil, balance)
}

// reserveFunds is admit, and admitExpense when lim is nil.
func (q *quotaState) reserveFunds(a questionAsk, lim *freeLimits, balance func() (int64, error)) (*failureMark, string) {
	if a.udndr <= 0 || (lim != nil && (a.tokens <= 0 || len(a.buckets) == 0)) || q.budgetDay <= 0 {
		return &failureMark{http: 503, code: "free_budget_empty"}, "[Free tier] the free tier is not available now."
	}
	q.admitMu.Lock()
	defer q.admitMu.Unlock()
	if fail, msg := q.check(a, lim, nil); fail != nil {
		return fail, msg
	}
	bal, err := balance()
	if err != nil || bal < 0 {
		return &failureMark{http: 503, code: "free_budget_empty"},
			"[Free tier] the balance of the free tier could not be read, so it serves no free question now (please retry later)."
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if fail, msg := q.checkLocked(a, lim, &bal); fail != nil {
		return fail, msg
	}
	for _, b := range a.tokenBuckets() {
		if _, exists := q.ip[b]; !exists && strings.HasPrefix(b, freeKeyUsagePrefix) {
			q.keyUsage++
		}
		q.ip[b] = satAdd(q.ip[b], a.tokens)
	}
	q.inflight[a.id] = inflightRec{Day: q.day, Udndr: a.udndr}
	if !q.save() {
		for _, b := range a.tokenBuckets() {
			q.refundFreeTokens(b, a.tokens)
		}
		delete(q.inflight, a.id)
		return &failureMark{http: 503, code: "quota_unavailable"},
			"[Free tier] the gateway could not record the question, so it serves no free request now (please retry later)."
	}
	if lim != nil {
		for _, b := range a.buckets {
			q.busy[b]++
		}
		q.busyAll++
	}
	return nil, ""
}

func (q *quotaState) check(a questionAsk, lim *freeLimits, bal *int64) (*failureMark, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.checkLocked(a, lim, bal)
}

// checkLocked runs the limits in the order of the design: the bucket's paid tokens, the
// questions in flight (not for an expense, whose lim is nil), the day's budget, then (when bal is given) the balance.
func (q *quotaState) checkLocked(a questionAsk, lim *freeLimits, bal *int64) (*failureMark, string) {
	q.roll()
	if until := q.budgetHoldUntil(); !until.IsZero() {
		return &failureMark{http: 429, code: "quota_exhausted"},
			"[Free tier] the saved quota cannot be verified for this budget. The free tier reopens at " + until.Format(time.RFC3339) + "."
	}
	for _, b := range a.tokenBuckets() {
		used, exists := q.ip[b]
		isKey := strings.HasPrefix(b, freeKeyUsagePrefix)
		if isKey && !exists && q.keyUsage >= maxFreeKeyUsage {
			return &failureMark{http: 429, code: "quota_exhausted"},
				"[Free tier] today's API key allowance table is full. It resets at 00:00 UTC."
		}
		if quotaSumExceeds(used, a.tokens, q.freeIP) {
			if isKey {
				return &failureMark{http: 429, code: "quota_exhausted"},
					"[Free tier] this API key has reached its daily token allowance. It resets at 00:00 UTC."
			}
			return &failureMark{http: 429, code: "quota_exhausted"},
				"[Free tier] the free-tier token quota of this address is reached for today; it reopens at 00:00 UTC."
		}
	}
	if lim != nil {
		if q.busyAll >= lim.maxInflight {
			return &failureMark{http: 503, code: "free_busy"}, "[Free tier] too many free questions are running now (please retry in a moment)."
		}
		for _, b := range a.buckets {
			if q.busy[b] >= lim.maxInflightIP {
				return &failureMark{http: 503, code: "free_busy"}, "[Free tier] this address already has questions running (please retry in a moment)."
			}
		}
	}
	today := new(big.Int).SetInt64(q.spent)
	held := new(big.Int)
	for _, rec := range q.inflight {
		held.Add(held, big.NewInt(rec.Udndr))
		if rec.Day == q.day {
			today.Add(today, big.NewInt(rec.Udndr))
		}
	}
	today.Add(today, big.NewInt(a.udndr))
	if today.Cmp(big.NewInt(q.budgetDay)) > 0 {
		return &failureMark{http: 429, code: "free_budget_daily"},
			"[Free tier] the free budget of the day is spent; it reopens at 00:00 UTC."
	}
	if bal != nil {
		need := new(big.Int).Add(held, big.NewInt(a.udndr))
		if need.Cmp(big.NewInt(*bal)) > 0 {
			return &failureMark{http: 503, code: "free_budget_empty"},
				"[Free tier] the free tier is paused until its budget is topped up."
		}
	}
	return nil, ""
}

// refundFreeTokens releases unused counters so they do not fill the API key table.
// The caller holds q.mu and has already checked the reservation's day.
func (q *quotaState) refundFreeTokens(bucket string, tokens int64) {
	if used := q.ip[bucket]; used > tokens {
		q.ip[bucket] = used - tokens
	} else if _, exists := q.ip[bucket]; exists {
		delete(q.ip, bucket)
		if strings.HasPrefix(bucket, freeKeyUsagePrefix) {
			q.keyUsage--
		}
	}
}

// release ends an attempt: its slot is free and its cost replaces its reservation.
func (q *quotaState) release(a questionAsk, spent int64, refund bool) {
	q.freeSlot(a)
	q.book(a, spent, refund)
}

// freeSlot lets the next question of these buckets in. The money of this one stays held until book.
func (q *quotaState) freeSlot(a questionAsk) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, b := range a.buckets {
		if q.busy[b]--; q.busy[b] <= 0 {
			delete(q.busy, b)
		}
	}
	if q.busyAll > 0 {
		q.busyAll--
	}
}

// book replaces a reservation with what the attempt cost. The cost counts in the day the
// reservation was made, and only while that day is the ledger's. refund returns the tokens
// reserved by this attempt when its broadcasts paid nothing.
func (q *quotaState) book(a questionAsk, spent int64, refund bool) {
	q.admitMu.Lock()
	defer q.admitMu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	rec, held := q.inflight[a.id]
	delete(q.inflight, a.id)
	q.roll()
	if held && rec.Day == q.day && spent > 0 {
		q.spent = satAdd(q.spent, spent)
	} else if held && spent > rec.Udndr {
		// Reserved on a day that is gone: that day counted the reservation; what the question
		// cost beyond it counts today, never in no day (money review A1 ter).
		q.spent = satAdd(q.spent, spent-rec.Udndr)
	}
	if refund && held && rec.Day == q.day {
		for _, b := range a.tokenBuckets() {
			q.refundFreeTokens(b, a.tokens)
		}
	}
	if !q.save() {
		q.logf("ledger: the settlement of question %s could not be saved; the file still holds its reservation, "+
			"which a restart would count as spent", a.id)
	}
}

// canIssue says, without counting anything, whether issue would hand a token to these keys now:
// a proof is only redeemed (its challenge spent) for an address that may still get a token
// (security review S1). issue checks again.
func (q *quotaState) canIssue(keys []string, caps []int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	if !q.resumeAt.IsZero() {
		return false
	}
	for i, k := range keys {
		if q.issued[k] >= caps[i] {
			return false
		}
	}
	return true
}

// issue counts one trial token against each of its keys (its bucket, and its /48 in IPv6), or
// refuses when one is at its cap. The counters are saved before the token is handed out.
func (q *quotaState) issue(keys []string, caps []int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	if !q.resumeAt.IsZero() {
		return false
	}
	for i, k := range keys {
		if q.issued[k] >= caps[i] {
			return false
		}
	}
	for _, k := range keys {
		q.issued[k]++
	}
	if !q.save() {
		for _, k := range keys {
			if q.issued[k]--; q.issued[k] <= 0 {
				delete(q.issued, k)
			}
		}
		return false
	}
	return true
}

// takeSearch takes one place in the day of a visitor, whose keys count together. The day it returns gives the place back; it
// comes without the place when the count cannot be saved, and is "" when the day is full.
func (q *quotaState) takeSearch(keys []string, limit int64) (day string, taken bool) {
	caps := make([]int64, len(keys))
	for i := range caps {
		caps[i] = limit
	}
	taken = q.issue(keys, caps)
	q.mu.Lock()
	day = q.day
	q.mu.Unlock()
	if !taken && !q.canIssue(keys, caps) {
		return "", false
	}
	return day, taken
}

// giveSearchBack returns a place of today. One of an earlier day went with it.
func (q *quotaState) giveSearchBack(keys []string, day string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.roll(); q.day != day {
		return
	}
	for _, k := range keys {
		if q.issued[k]--; q.issued[k] <= 0 {
			delete(q.issued, k)
		}
	}
	q.save()
}

// giveTokensBack returns a part of the tokens that a question used on that day. Those of an earlier day went with it.
func (q *quotaState) giveTokensBack(buckets []string, tokens int64, day string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.roll(); q.day != day {
		return
	}
	for _, b := range buckets {
		q.refundFreeTokens(b, tokens)
	}
	q.save()
}

func (q *quotaState) budgetHoldUntil() time.Time {
	if q.classicUsage && q.resumeAt.IsZero() {
		day, _ := time.Parse(time.DateOnly, q.day)
		return nextUTCMidnight(day)
	}
	return q.resumeAt
}

// budgetState reports the day's spending, reservations, and any migration hold.
func (q *quotaState) budgetState() (spent, todayHeld, held int64, holdUntil time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	for _, rec := range q.inflight {
		held = satAdd(held, rec.Udndr)
		if rec.Day == q.day {
			todayHeld = satAdd(todayHeld, rec.Udndr)
		}
	}
	return q.spent, todayHeld, held, q.budgetHoldUntil()
}

// questionSpend is what one question's broadcasts cost, from the meter's records
// (conception.md section 4, table of outcomes):
//
//	(a) not sent, (b) refused at CheckTx      nothing
//	(c) included with code != 0               its fee as read
//	(d) included with code 0                  its fee, and the escrow for an open-job
//	(e) unknown                               the whole reservation
//
// A fee that was not read counts as the gas reserve. An unknown broadcast counts as included
// with code 0 (its gas reserve, and the escrow for an open-job), and the question then spends at
// least its whole reservation; the escrow is counted once whatever the records. paid is false
// only when no broadcast can have cost anything.
func questionSpend(recs []txRecord, escrow, gasReserve, reservation int64) (spent int64, paid bool) {
	feeOf := func(r txRecord) int64 {
		if r.fee >= 0 {
			return r.fee
		}
		return gasReserve
	}
	unknown, escrowed := false, false
	for _, r := range recs {
		switch r.class {
		case txNotSent, txCheckRefused:
			continue
		case txIncludedFailed:
			spent = satAdd(spent, feeOf(r))
		case txIncludedOK, txUnknown:
			spent = satAdd(spent, feeOf(r))
			if r.sub == "open-job" && !escrowed {
				spent = satAdd(spent, escrow)
				escrowed = true
			}
			if r.class == txUnknown {
				unknown = true
			}
		default: // a class this function does not know costs the reservation
			unknown = true
		}
		paid = true
	}
	if unknown {
		spent = maxInt64(reservation, spent)
	}
	return spent, paid
}
