package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const quotaUnsaved = "quota state not saved"

var errQuotaUnreadable = errors.New("unreadable quota checkpoint")

var errQuotaUnverified = errors.New("migration of the active legacy quota is deferred")

type quotaState struct {
	mu      sync.Mutex
	file    string
	salt    []byte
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
	spent        int64
	inflight     map[string]inflightRec
	issued       map[string]int64
	budgetDay    int64
	resumeAt     time.Time // First UTC midnight clear of the unverified checkpoint's civil day.
	classicUsage bool      // Active classic counters cannot be assigned to the budget's network prefixes.
	keyUsage     int       // Number of free API key counters in ip for this day.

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

func (q *quotaState) currentTime() time.Time {
	if q.now == nil {
		return time.Now()
	}
	return q.now()
}

func (q *quotaState) today() string { return q.currentTime().UTC().Format(time.DateOnly) }

// roll starts a new day: the counters of the day are reset; the reservations in flight are
// kept, each counting in the day it was made. The day only moves forward: a clock stepped back
// over midnight keeps the later day's counters instead of opening a second budget for it when the
// clock returns (money review A2); "2006-01-02" dates compare in order as strings, "" first.
func (q *quotaState) roll() {
	now := q.currentTime()
	if d := now.UTC().Format(time.DateOnly); q.day < d && !now.Before(q.resumeAt) {
		q.day, q.glob, q.ip, q.open = d, 0, map[string]int64{}, map[string]int64{}
		q.spent, q.issued = 0, map[string]int64{}
		q.keyUsage = 0
		if !q.resumeAt.IsZero() {
			q.chargeInterrupted()
			q.resumeAt = time.Time{}
		}
		q.classicUsage = false
		q.save()
	}
}

type quotaFileDoc struct {
	KeyID    string                 `json:"key_id,omitempty"`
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

func (q *quotaState) privateKey(value string) string {
	mac := hmac.New(sha256.New, q.salt)
	mac.Write([]byte(value))
	return "ip-" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// The tag binds the counters to the same secret across restarts.
func (q *quotaState) keyID() string {
	if len(q.salt) == 0 {
		return ""
	}
	return q.privateKey("Dendra quota key v1")
}

var legacyAccountPrefix = regexp.MustCompile(`^acct:[a-f0-9]{12}\|`)

func (q *quotaState) migrateCounters(old map[string]int64, issued bool) map[string]int64 {
	keyed := make(map[string]int64, len(old))
	for key, count := range old {
		prefix := legacyAccountPrefix.FindString(key)
		if issued {
			if scope, _, hasScope := strings.Cut(key, ":"); hasScope && (scope == "b" || scope == "n" || scope == "kb" || scope == "kn") {
				prefix = scope + ":"
			}
		} else if strings.HasPrefix(key, "ip:") {
			prefix = "ip:"
		} else if strings.HasPrefix(key, freeKeyUsagePrefix) {
			prefix = freeKeyUsagePrefix
		} else if id, ok := strings.CutPrefix(key, "tok:"); ok && reHex32.MatchString(id) {
			keyed[key] = count
			continue
		}
		value := key[len(prefix):]
		// Python checkpoints may already contain the classic keyed address.
		if digest, keyedAlready := strings.CutPrefix(value, "ip-"); !keyedAlready || !reHex32.MatchString(digest) {
			value = q.privateKey(value)
		}
		keyed[prefix+value] = satAdd(keyed[prefix+value], count)
	}
	return keyed
}

// All historical keyed address forms end in this digest, after an optional namespace.
var storedDigest = regexp.MustCompile(`(^|[|:])ip-[a-f0-9]{32}$`)

func hasUnverifiedCounters(doc *quotaFileDoc) bool {
	// The Python writer had no spending ledger. Its older files could hold
	// clear addresses, or only a global count, under the same local date.
	if doc.Spent == nil && *doc.Glob > 0 {
		return true
	}
	for _, counters := range []map[string]int64{doc.IP, doc.Open, doc.Issued} {
		for key, count := range counters {
			if count > 0 && (doc.Spent == nil || storedDigest.MatchString(key)) {
				return true
			}
		}
	}
	return false
}

// A local date D west of UTC can include usage on D+1 UTC. That usage
// counts for the whole UTC budget day, so the first safe reset is D+2.
func (doc *quotaFileDoc) migrationTime() time.Time {
	day, _ := time.Parse(time.DateOnly, *doc.Day) // validated by readDoc
	return day.AddDate(0, 0, 2)
}

// readDoc validates the entire checkpoint before replacing any legacy keys.
// An unverified active file is returned untouched with errQuotaUnverified:
// offline migration stops, while the serving process can wait for rollover.
func (q *quotaState) readDoc() (*quotaFileDoc, error) {
	raw, err := os.ReadFile(q.file)
	if err != nil {
		return nil, err
	}
	var doc quotaFileDoc
	var fields map[string]json.RawMessage
	valid := json.Unmarshal(raw, &doc) == nil && json.Unmarshal(raw, &fields) == nil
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
	if !valid {
		return nil, errQuotaUnreadable
	}
	if _, tagged := fields["key_id"]; tagged && doc.KeyID != q.keyID() {
		return nil, errors.New("the quota secret differs from the checkpoint")
	}
	if doc.KeyID == "" && len(q.salt) > 0 {
		if hasUnverifiedCounters(&doc) {
			now := q.currentTime()
			if until := doc.migrationTime(); now.Before(until) {
				return &doc, fmt.Errorf("%w until %s", errQuotaUnverified, until.Format(time.RFC3339))
			}
			// Bind only the new day's empty counters. In-flight records retain their own dates.
			*doc.Day, *doc.Glob = now.UTC().Format(time.DateOnly), 0
			doc.IP, doc.Open, doc.Issued = map[string]int64{}, map[string]int64{}, nil
			doc.Spent = nil
		}
		doc.IP = q.migrateCounters(doc.IP, false)
		doc.Open = q.migrateCounters(doc.Open, false)
		doc.Issued = q.migrateCounters(doc.Issued, true)
		doc.KeyID = q.keyID()
		if !q.writeDoc(doc) {
			return nil, errors.New("could not save the migrated quota")
		}
	}
	return &doc, nil
}

func (q *quotaState) load() error {
	if q.file == "" {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	doc, err := q.readDoc()
	if os.IsNotExist(err) {
		return nil
	}
	if errors.Is(err, errQuotaUnreadable) {
		q.day, q.glob = q.today(), q.freeDay
		q.spent = q.budgetDay
		q.logf("quota unreadable -> fail-closed. Repair %s, never remove it: removing it reopens the free budget of the whole day.", q.file)
	}
	if errors.Is(err, errQuotaUnverified) {
		q.resumeAt = doc.migrationTime()
		q.logf("%v", err)
	} else if err != nil {
		return err
	} else {
		q.resumeAt = time.Time{}
	}
	q.day, q.glob, q.ip, q.open = *doc.Day, *doc.Glob, doc.IP, doc.Open
	q.loadLedger(doc)
	q.classicUsage = q.glob > 0
	q.keyUsage = 0
	for key, count := range q.ip {
		if strings.HasPrefix(key, freeKeyUsagePrefix) {
			q.keyUsage++
		} else if count > 0 && !strings.HasPrefix(key, "ip:") && !strings.HasPrefix(key, "tok:") {
			q.classicUsage = true
		}
	}
	if q.day >= q.today() {
		for key, value := range q.open {
			if value > 0 {
				q.classicUsage = true
				q.glob = maxInt64(q.glob, q.freeDay)
				q.ip[key] = maxInt64(q.ip[key], q.freeIP)
			}
		}
	}
	q.open = map[string]int64{}
	return nil
}

// Save the counters and open records together before acknowledging a reservation.
func (q *quotaState) save() bool {
	if !q.resumeAt.IsZero() {
		return false
	}
	if q.file == "" {
		return true
	}
	spent := q.spent
	return q.writeDoc(quotaFileDoc{KeyID: q.keyID(), Day: &q.day, Glob: &q.glob, IP: q.ip, Open: q.open,
		Spent: &spent, Inflight: q.inflight, Issued: q.issued})
}

func (q *quotaState) writeDoc(doc quotaFileDoc) bool {
	raw, err := json.Marshal(doc)
	if err != nil {
		return false
	}
	tmp := q.file + ".tmp"
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err == nil {
		if err = file.Chmod(0600); err == nil {
			_, err = file.Write(raw)
		}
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
	if !q.resumeAt.IsZero() {
		return false, "the saved quota cannot be verified until " + q.resumeAt.Format(time.RFC3339)
	}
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
