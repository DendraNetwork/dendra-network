package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The ledger is the service's memory, one JSON file in its data folder. It holds every address the service has ever
// sent to (an address is opened once, for ever), the reservations whose transaction is not settled yet, and the
// number of broadcasts of each UTC day. It is written before a broadcast and after it, each time by a whole-file
// rename, so a restart in the middle of a day finds the day's count where it was, and a crash between the
// reservation and the broadcast leaves a reservation that counts, never a send the ledger does not know.

const ledgerVersion = 1

// Entry states. A pending entry is a reservation whose transaction may or may not reach a block: it counts against
// the day's cap and blocks every further send until it is settled (ledger.go::entry, server.go::settlePending).
const (
	statePending = "pending"
	stateSent    = "sent"
)

type entry struct {
	Address string `json:"address"`
	// Day is the UTC day of the reservation, YYYY-MM-DD: the day whose cap it counts against.
	Day string `json:"day"`
	// Source is the digest of the day and the client's bucket (sourceDigest), kept for the day only: the per-source
	// cap needs to recognise a bucket within one day, never to know an address, and never across days.
	Source string `json:"source,omitempty"`
	State  string `json:"state"`
	TxHash string `json:"txhash,omitempty"`
	// TimeoutHeight is the last height at which the transaction can be included (--timeout-height): past it, the
	// account exists or the transaction is dead.
	TimeoutHeight uint64 `json:"timeout_height,omitempty"`
}

type ledgerDoc struct {
	Version    int            `json:"version"`
	Entries    []entry        `json:"entries"`
	Broadcasts map[string]int `json:"broadcasts"`
	// Released counts, by UTC day then source digest, the sends released that day: a released send gives the day its
	// place back but still counts against its source (countSource), so one client cannot take every broadcast of the
	// day by asking again for an address whose sends never reach a block. Kept for the current day only, as Source.
	Released map[string]map[string]int `json:"released,omitempty"`
}

type ledger struct {
	path string
	doc  ledgerDoc
}

// sourceDigest is what the ledger keeps of a client's bucket: a digest bound to the day, so a line of the ledger
// names no network address and two days of the same client cannot be linked.
func sourceDigest(day, bucket string) string {
	sum := sha256.Sum256([]byte("dendra/accounts-source/v1\x00" + day + "\x00" + bucket))
	return hex.EncodeToString(sum[:16])
}

// openLedger reads the ledger of a data folder. A missing file is the empty ledger of a first start; a file that
// exists and cannot be read or parsed stops the service: reading it as empty would forget every address already
// opened and the day's count.
func openLedger(dir string) (*ledger, error) {
	l := &ledger{path: filepath.Join(dir, "ledger.json")}
	raw, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		l.doc = ledgerDoc{Version: ledgerVersion, Broadcasts: map[string]int{}}
		return l, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the ledger %s cannot be read: %v", l.path, err)
	}
	var doc ledgerDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the ledger %s is not valid JSON (%v): it is never read as empty", l.path, err)
	}
	if doc.Version != ledgerVersion {
		return nil, fmt.Errorf("the ledger %s has version %d, this service reads %d", l.path, doc.Version, ledgerVersion)
	}
	if doc.Broadcasts == nil {
		doc.Broadcasts = map[string]int{}
	}
	seen := map[string]bool{}
	for _, e := range doc.Entries {
		if !validAddress(e.Address) || (e.State != statePending && e.State != stateSent) || len(e.Day) != 10 {
			return nil, fmt.Errorf("the ledger %s holds an entry it cannot read (%q, state %q)", l.path, e.Address, e.State)
		}
		if seen[e.Address] {
			return nil, fmt.Errorf("the ledger %s holds %s twice", l.path, e.Address)
		}
		seen[e.Address] = true
	}
	for day, bySource := range doc.Released {
		for src, n := range bySource {
			if len(day) != 10 || len(src) != 32 || n <= 0 {
				return nil, fmt.Errorf("the ledger %s holds a released count it cannot read (day %q, %d)", l.path, day, n)
			}
		}
	}
	l.doc = doc
	return l, nil
}

// save writes the whole ledger to a temporary file of the same folder, syncs it, renames it over the ledger and
// syncs the folder: after save returns, a crash finds this ledger, and before it returns, the previous one.
func (l *ledger) save() error {
	raw, err := json.MarshalIndent(l.doc, "", " ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(l.path)
	tmp, err := os.CreateTemp(dir, ".ledger-*.json")
	if err != nil {
		return fmt.Errorf("the ledger cannot be written: %v", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // after the rename there is nothing left at this name
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close() // the write failed: its error is the one returned, and the file is removed
		return fmt.Errorf("the ledger cannot be written: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close() // the sync failed: its error is the one returned, and the file is removed
		return fmt.Errorf("the ledger cannot be synced: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("the ledger cannot be written: %v", err)
	}
	if err := os.Rename(name, l.path); err != nil {
		return fmt.Errorf("the ledger cannot be replaced: %v", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("the ledger folder cannot be synced: %v", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("the ledger folder cannot be synced: %v", err)
	}
	return nil
}

func (l *ledger) find(address string) *entry {
	for i := range l.doc.Entries {
		if l.doc.Entries[i].Address == address {
			return &l.doc.Entries[i]
		}
	}
	return nil
}

// countDay is the number of reservations of one day, pending or sent: the figure the daily cap reads.
func (l *ledger) countDay(day string) int {
	n := 0
	for _, e := range l.doc.Entries {
		if e.Day == day {
			n++
		}
	}
	return n
}

// countSource is the figure the per-source cap reads: the source's reservations of the day, pending or sent, and its
// sends released that day.
func (l *ledger) countSource(day, source string) int {
	n := l.doc.Released[day][source]
	for _, e := range l.doc.Entries {
		if e.Day == day && e.Source == source {
			n++
		}
	}
	return n
}

func (l *ledger) pending() []entry {
	var out []entry
	for _, e := range l.doc.Entries {
		if e.State == statePending {
			out = append(out, e)
		}
	}
	return out
}

// mutate applies one change and saves; a save that fails undoes the change in memory, so memory never says more
// than the disk.
func (l *ledger) mutate(change func(*ledgerDoc)) error {
	before := cloneDoc(l.doc)
	change(&l.doc)
	if err := l.save(); err != nil {
		l.doc = before
		return err
	}
	return nil
}

func cloneDoc(d ledgerDoc) ledgerDoc {
	out := ledgerDoc{Version: d.Version, Entries: append([]entry(nil), d.Entries...), Broadcasts: map[string]int{}}
	for k, v := range d.Broadcasts {
		out.Broadcasts[k] = v
	}
	if d.Released != nil {
		out.Released = map[string]map[string]int{}
		for day, bySource := range d.Released {
			out.Released[day] = map[string]int{}
			for src, n := range bySource {
				out.Released[day][src] = n
			}
		}
	}
	return out
}

// reserve records a pending entry and counts one broadcast of its day, before anything is broadcast.
func (l *ledger) reserve(e entry) error {
	return l.mutate(func(d *ledgerDoc) {
		d.Entries = append(d.Entries, e)
		d.Broadcasts[e.Day]++
	})
}

// release removes a pending entry whose transaction is proven never to reach a block: the address may ask again, and
// the day's cap gets its place back. The broadcast stays counted, and so does the source: the send is added to the
// day's Released count of its source.
func (l *ledger) release(address string) error {
	return l.mutate(func(d *ledgerDoc) {
		kept := d.Entries[:0:0]
		for _, e := range d.Entries {
			if !(e.Address == address && e.State == statePending) {
				kept = append(kept, e)
				continue
			}
			if e.Source != "" {
				if d.Released == nil {
					d.Released = map[string]map[string]int{}
				}
				if d.Released[e.Day] == nil {
					d.Released[e.Day] = map[string]int{}
				}
				d.Released[e.Day][e.Source]++
			}
		}
		d.Entries = kept
	})
}

func (l *ledger) markSent(address, txhash string) error {
	return l.mutate(func(d *ledgerDoc) {
		for i := range d.Entries {
			if d.Entries[i].Address == address {
				d.Entries[i].State = stateSent
				if txhash != "" {
					d.Entries[i].TxHash = txhash
				}
			}
		}
	})
}

func (l *ledger) setTxHash(address, txhash string) error {
	return l.mutate(func(d *ledgerDoc) {
		for i := range d.Entries {
			if d.Entries[i].Address == address {
				d.Entries[i].TxHash = txhash
			}
		}
	})
}

// forgetOldSources drops the source digests of the days before today: they serve the per-source cap of their day only.
func (l *ledger) forgetOldSources(today string) error {
	stale := false
	for _, e := range l.doc.Entries {
		if e.Day != today && e.Source != "" {
			stale = true
		}
	}
	for day := range l.doc.Released {
		if day != today {
			stale = true
		}
	}
	if !stale {
		return nil
	}
	return l.mutate(func(d *ledgerDoc) {
		for i := range d.Entries {
			if d.Entries[i].Day != today {
				d.Entries[i].Source = ""
			}
		}
		for day := range d.Released {
			if day != today {
				delete(d.Released, day)
			}
		}
	})
}
