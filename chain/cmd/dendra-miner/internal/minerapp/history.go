//go:build linux

package minerapp

import (
	"encoding/json"
	"io"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

// series is what the app has counted for one miner or one wallet: every
// payment in the blocks up to Cursor, by UTC day, and the sum since Since.
type series struct {
	ID        string
	Cursor    int64
	Since, At int64
	Total     uint64
	Days      []ledgerDay
	// The last blocks the node no longer held when the app came back.
	MissedFrom, MissedTo int64
	// For a miner: its wallet, the balance there, how many registered miners
	// share that wallet, and whether the node lacks a list of payments.
	Wallet, Balance string `json:",omitempty"`
	Miners          int    `json:",omitempty"`
	NoIndex         bool   `json:",omitempty"`
}

// history keeps one series per card for the pay that names its miner, and one
// per wallet for the pay that names none. Every payment is in exactly one, so
// a wallet that becomes shared changes what is shown and never what is counted.
type history struct {
	mu      sync.RWMutex
	Slots   [64]series
	Wallets map[string]series
}

// income is what the pages show for a card. The pay of a wallet used by this
// miner alone is part of its figures. Pay to a wallet that several miners use
// stays apart in Shared, since the chain does not say which one earned it.
type income struct {
	Since, AsOf, Today, Week, Total, Wallet, Missed string
	Shared                                          shared
	NoIndex                                         bool
	Days                                            []incomeDay
}
type shared struct{ Address, Today, Week, Total string }

type incomeDay struct {
	Date, Paid string
	Count      int
	Width      int64
}

const (
	day      = 24 * 3600
	keptDays = 90
	lastTime = 253402300799
	stampUTC = "2006-01-02 15:04"
)

func stamp(at int64) string { return time.Unix(at, 0).UTC().Format(stampUTC) }

func (h *history) cursor(slot int, id string) int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if s := h.Slots[slot]; s.ID == id {
		return s.Cursor
	}
	return 0
}

// wallet is the payout address last read for a miner, with its own cursor.
func (h *history) wallet(slot int, id string) (address string, cursor int64) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if s := h.Slots[slot]; s.ID == id && s.Wallet != "" {
		return s.Wallet, h.Wallets[s.Wallet].Cursor
	}
	return "", 0
}

func (h *history) add(slot int, id string, row paid) {
	if word(id) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.Slots[slot]
	if s.ID != id {
		s = series{ID: id}
	}
	if count(row.Balance) != "" {
		s.Balance = row.Balance
	}
	if account(row.Wallet) != "" {
		if s.Wallet != row.Wallet {
			s.Wallet, s.Miners = row.Wallet, 0
		}
		if row.Miners > 0 {
			s.Miners = row.Miners
		}
	}
	s.NoIndex = row.Ledger == nil
	h.Slots[slot] = s.extend(row.Ledger)
}

func (h *history) addWallet(address string, l *ledger) {
	if account(address) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Wallets == nil {
		h.Wallets = map[string]series{}
	}
	s := h.Wallets[address]
	s.ID = address
	h.Wallets[address] = s.extend(l)
	// Forget the wallets that no card uses any more.
	maps.DeleteFunc(h.Wallets, func(address string, _ series) bool {
		return !slices.ContainsFunc(h.Slots[:], func(s series) bool { return s.Wallet == address })
	})
}

// extend continues the series with the blocks that follow its cursor. Any
// other range is dropped, so that no block is counted twice.
func (s series) extend(l *ledger) series {
	if l == nil || l.At <= 0 || l.From <= s.Cursor || l.To < l.From-1 || l.At < s.At || l.At > lastTime || s.Cursor == 0 && l.Start <= 0 {
		return s
	}
	old := s
	if l.From > s.Cursor+1 && s.Cursor > 0 {
		s.MissedFrom, s.MissedTo = s.At, l.Start
	}
	if s.Cursor == 0 {
		s.Since = l.Start
	}
	s.Days = slices.Clone(s.Days)
	for _, d := range l.Days {
		if d.Day < s.Since/day || d.Day > l.At/day || d.Count < 1 || d.Pay > math.MaxUint64-s.Total {
			return old
		}
		k, found := slices.BinarySearchFunc(s.Days, d.Day, func(v ledgerDay, n int64) int { return int(v.Day - n) })
		if !found {
			s.Days = slices.Insert(s.Days, k, ledgerDay{Day: d.Day})
		}
		s.Days[k].Pay += d.Pay
		s.Days[k].Count += d.Count
		s.Total += d.Pay
	}
	s.Days = slices.DeleteFunc(s.Days, func(v ledgerDay) bool { return v.Day <= l.At/day-keptDays })
	s.Cursor, s.At = l.To, l.At
	return s
}

// recent sums the days after a date.
func (s series) recent(after int64) (sum uint64) {
	for _, d := range s.Days {
		if d.Day > after {
			sum += d.Pay
		}
	}
	return sum
}

type historyFile struct {
	Slots   []series
	Wallets map[string]series
}

func (h *history) save(dir string) error {
	h.mu.RLock()
	raw, err := json.Marshal(historyFile{h.Slots[:], h.Wallets})
	h.mu.RUnlock()
	if err != nil {
		return err
	}
	return atomicFile(filepath.Join(dir, "earnings.json"), raw, 0600)
}

func (h *history) load(dir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Slots, h.Wallets = [64]series{}, nil
	path := filepath.Join(dir, "earnings.json")
	const limit = 1 << 20
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var file historyFile
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &file) != nil || len(file.Slots) != len(h.Slots) || len(file.Wallets) > len(h.Slots) {
		return
	}
	for _, s := range file.Slots {
		if !s.valid() || s.Wallet != "" && account(s.Wallet) == "" || s.Miners < 0 {
			return
		}
	}
	for address, s := range file.Wallets {
		if account(address) == "" || s.ID != address || !s.valid() {
			return
		}
	}
	copy(h.Slots[:], file.Slots)
	h.Wallets = file.Wallets
}

func (s series) valid() bool {
	if s.ID == "" {
		return s.Cursor == 0 && len(s.Days) == 0
	}
	if word(s.ID) == "" || s.Cursor < 0 || s.Since < 0 || s.At < 0 || s.At > lastTime || len(s.Days) > keptDays || s.Balance != "" && count(s.Balance) == "" {
		return false
	}
	var sum uint64
	for k, d := range s.Days {
		if d.Count < 1 || d.Day < s.Since/day || d.Day > s.At/day || k > 0 && d.Day <= s.Days[k-1].Day || d.Pay > s.Total-sum {
			return false
		}
		sum += d.Pay
	}
	return true
}

func (h *history) report(slot int, id string, now time.Time) income {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.Slots[slot]
	var r income
	if s.ID != id || id == "" {
		return r
	}
	r.Wallet = amount(s.Balance)
	if s.Cursor == 0 {
		r.NoIndex = s.NoIndex
		return r
	}
	today := now.Unix() / day
	text := func(n uint64) string { return strconv.FormatUint(n, 10) }
	apart, whole := map[int64]uint64{}, true
	if s.Wallet != "" {
		w := h.Wallets[s.Wallet]
		// The figures are up to date as far as the older of the two readings.
		s.At = max(s.Since, min(s.At, w.At))
		whole = w.Cursor > 0
		if s.Miners == 1 {
			s = s.with(w)
		} else if w.Total > 0 {
			r.Shared = shared{Address: s.Wallet, Total: text(w.Total)}
			if w.At/day == today {
				r.Shared.Today = text(w.recent(today - 1))
			}
			if w.At/day > today-7 {
				r.Shared.Week = text(w.recent(today - 7))
			}
			for _, d := range w.Days {
				apart[d.Day] = d.Pay
			}
		}
	}
	r.Since, r.AsOf = stamp(s.Since)+" UTC", stamp(s.At)+" UTC"
	r.Total = text(s.Total)
	if s.MissedTo > 0 {
		r.Missed = stamp(s.MissedFrom) + " to " + stamp(s.MissedTo) + " UTC"
	}
	last := s.At / day
	var peak uint64
	paid := map[int64]ledgerDay{}
	for _, d := range s.Days {
		paid[d.Day] = d
		peak = max(peak, d.Pay)
	}
	if whole && last == today {
		r.Today = text(paid[today].Pay)
	}
	if whole && last > today-7 {
		r.Week = text(s.recent(today - 7))
	}
	for d := last; d >= s.Since/day && d > last-keptDays; d-- {
		v := paid[d]
		date := time.Unix(d*day, 0).UTC().Format("2006-01-02")
		if d == today {
			date += " (so far)"
		}
		n := new(big.Int).SetUint64(v.Pay)
		width := n.Mul(n, big.NewInt(10000)).Quo(n, new(big.Int).SetUint64(max(1, peak))).Int64()
		r.Days = append(r.Days, incomeDay{date, split(text(v.Pay), text(apart[d])), v.Count, width})
	}
	return r
}

// with adds the pay of a wallet that only this miner uses.
func (s series) with(w series) series {
	s.Total += w.Total
	s.Days = slices.Clone(s.Days)
	for _, d := range w.Days {
		k, found := slices.BinarySearchFunc(s.Days, d.Day, func(v ledgerDay, n int64) int { return int(v.Day - n) })
		if !found {
			s.Days = slices.Insert(s.Days, k, ledgerDay{Day: d.Day})
		}
		s.Days[k].Pay += d.Pay
		s.Days[k].Count += d.Count
	}
	return s
}
