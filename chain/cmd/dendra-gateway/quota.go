package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const quotaUnsaved = "quota state not saved"

type quotaState struct {
	mu      sync.Mutex
	file    string
	day     string
	glob    int64
	ip      map[string]int64
	open    map[string]int64
	freeDay int64
	freeIP  int64
	logf    func(string, ...any)

	// The free budget's ledger (ledger.go), in the same file and the same atomic write. spent is
	// what the questions reserved on `day` cost; inflight holds the reservations not yet
	// settled, each with the day it was made; issued counts the trial tokens of the day per
	// bucket and per IPv6 /48. budgetDay is the daily cap, 0 when the budget is off.
	spent     int64
	inflight  map[string]inflightRec
	issued    map[string]int64
	budgetDay int64

	// The questions in flight, per bucket and in all (memory only: they are HTTP requests).
	busy    map[string]int
	busyAll int
	// admitMu orders the admissions and the releases, so that no release lands between the read
	// of the balance and the reservation it is checked against (ledger.go::admit).
	admitMu sync.Mutex
	now     func() time.Time
}

func newQuotaState(file string, freeDay, freeIP int64, logf func(string, ...any)) *quotaState {
	return &quotaState{file: file, ip: map[string]int64{}, open: map[string]int64{}, freeDay: freeDay, freeIP: freeIP, logf: logf,
		inflight: map[string]inflightRec{}, issued: map[string]int64{}, busy: map[string]int{}, now: time.Now}
}

// today is the UTC day: the day a public page can name ("reopens at 00:00 UTC"), whatever the
// host's time zone.
func today() string { return time.Now().UTC().Format("2006-01-02") }

func (q *quotaState) today() string {
	if q.now == nil {
		return today()
	}
	return q.now().UTC().Format("2006-01-02")
}

// roll starts a new day: the counters of the day are reset; the reservations in flight are
// kept, each counting in the day it was made. The day only moves forward: a clock stepped back
// over midnight keeps the later day's counters instead of opening a second budget for it when the
// clock returns (money review A2); "2006-01-02" dates compare in order as strings, "" first.
func (q *quotaState) roll() {
	if d := q.today(); q.day < d {
		q.day, q.glob, q.ip, q.open = d, 0, map[string]int64{}, map[string]int64{}
		q.spent, q.issued = 0, map[string]int64{}
		q.save()
	}
}

type quotaFileDoc struct {
	Day      *string                `json:"day"`
	Glob     *int64                 `json:"glob"`
	IP       map[string]int64       `json:"ip"`
	Open     map[string]int64       `json:"open"`
	Spent    *int64                 `json:"spent_udndr,omitempty"`
	Inflight map[string]inflightRec `json:"inflight,omitempty"`
	Issued   map[string]int64       `json:"issued,omitempty"`
}

func nonnegative(values map[string]int64) bool {
	if values == nil {
		return false
	}
	for _, value := range values {
		if value < 0 {
			return false
		}
	}
	return true
}

func validCounterJSON(raw json.RawMessage) bool {
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return false
	}
	for _, value := range values {
		if !reDigits.Match(value) {
			return false
		}
	}
	return true
}

func (q *quotaState) load() {
	if q.file == "" {
		return
	}
	raw, err := os.ReadFile(q.file)
	if os.IsNotExist(err) {
		return
	}
	var doc quotaFileDoc
	var fields map[string]json.RawMessage
	valid := err == nil && json.Unmarshal(raw, &doc) == nil && json.Unmarshal(raw, &fields) == nil
	if valid {
		_, hasOpen := fields["open"]
		if !hasOpen {
			doc.Open = map[string]int64{}
		}
		valid = doc.Day != nil && doc.Glob != nil && *doc.Glob >= 0 && nonnegative(doc.IP) && nonnegative(doc.Open)
		valid = valid && validCounterJSON(fields["ip"]) && (!hasOpen || validCounterJSON(fields["open"]))
		if valid {
			date, e := time.Parse("2006-01-02", *doc.Day)
			valid = e == nil && date.Year() >= 1 && date.Format("2006-01-02") == *doc.Day
		}
		// The ledger's fields, absent from a file an older gateway wrote: absent is the zero of
		// each, present and unreadable closes the tap like the counters above.
		if valid {
			valid = ledgerFieldsValid(fields, &doc)
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !valid {
		q.day, q.glob = q.today(), q.freeDay
		q.spent = q.budgetDay // the free budget closes until the next day, like the token quota
		q.logf("quota unreadable -> fail-closed. Repair %s, never remove it: removing it reopens the free budget of the whole day.", q.file)
		return
	}
	q.day, q.glob, q.ip, q.open = *doc.Day, *doc.Glob, doc.IP, doc.Open
	q.loadLedger(&doc)
	if q.day == q.today() {
		for key, value := range q.open {
			if value > 0 {
				q.glob = maxInt64(q.glob, q.freeDay)
				q.ip[key] = maxInt64(q.ip[key], q.freeIP)
			}
		}
	}
	q.open = map[string]int64{}
}

// Save the counters and open records together before acknowledging a reservation.
func (q *quotaState) save() bool {
	if q.file == "" {
		return true
	}
	spent := q.spent
	raw, err := json.Marshal(quotaFileDoc{Day: &q.day, Glob: &q.glob, IP: q.ip, Open: q.open,
		Spent: &spent, Inflight: q.inflight, Issued: q.issued})
	if err != nil {
		return false
	}
	tmp := q.file + ".tmp"
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err == nil {
		_, err = file.Write(raw)
		if err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
	}
	if err == nil {
		err = os.Rename(tmp, q.file)
	}
	if err == nil {
		parent, openErr := os.Open(filepath.Dir(q.file))
		err = openErr
		if err == nil {
			err = parent.Sync()
			parent.Close()
		}
	}
	if err != nil {
		q.logf("quota save failed (%v)", err)
		return false
	}
	return true
}

func (q *quotaState) reserve(key string, est int64, ceiling ...bool) (bool, string) {
	capped := len(ceiling) == 0 || ceiling[0]
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	if quotaSumExceeds(q.glob, est, q.freeDay) {
		return false, "global daily free-tier token quota reached"
	}
	if quotaSumExceeds(q.ip[key], est, q.freeIP) {
		return false, fmt.Sprintf("free-tier token quota reached (%d/day)", q.freeIP)
	}
	q.glob += est
	q.ip[key] += est
	if !capped {
		q.open[key] += est
	}
	if !q.save() {
		q.glob -= est
		q.ip[key] -= est
		if q.ip[key] <= 0 {
			delete(q.ip, key)
		}
		if !capped {
			q.open[key] -= est
			if q.open[key] <= 0 {
				delete(q.open, key)
			}
		}
		return false, quotaUnsaved
	}
	return true, ""
}

// A large restored counter must not wrap below a quota cap during the check.
func quotaSumExceeds(current, estimate, cap int64) bool {
	sum := new(big.Int).Add(big.NewInt(current), big.NewInt(estimate))
	return sum.Cmp(big.NewInt(cap)) > 0
}

func (q *quotaState) settle(key string, est, real int64, ceiling ...bool) {
	capped := len(ceiling) > 0 && ceiling[0]
	if capped {
		real = min64(real, est)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	q.glob = maxInt64(0, q.glob+real-est)
	q.ip[key] = maxInt64(0, q.ip[key]+real-est)
	if !capped {
		q.open[key] -= est
		if q.open[key] <= 0 {
			delete(q.open, key)
		}
	}
	q.save()
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
