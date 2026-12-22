//go:build linux

package minerapp

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A running process keeps one identity. Re-read its public status after
// every container replacement or restart, even if the slot name is unchanged.
type process struct{ cid, started, id string }

func (i *installation) watchIncome(done <-chan struct{}) {
	const interval = 10 * time.Minute
	// A service restart must not turn a recent sample into another poll.
	var last int64
	for _, s := range i.history.Slots {
		last = max(last, s.At)
	}
	if wait := time.Until(time.Unix(last, 0).Add(interval)); wait > 0 && wait <= interval {
		select {
		case <-done:
			return
		case <-time.After(wait):
		}
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		more := i.sampleIncome(ctx)
		cancel()
		tick.Reset(interval)
		if more {
			tick.Reset(time.Minute)
		}
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}

func (i *installation) sampleIncome(ctx context.Context) (more bool) {
	cards, err := i.cards()
	if err != nil {
		return false
	}
	batch := i.inventory(ctx)
	var cid string
	var ids []string
	slots := map[string]int{}
	for slot := range cards {
		t, err := i.checkedTarget(ctx, slot, batch)
		if err != nil || t.State != "running" {
			continue
		}
		p := &i.processes[slot]
		if p.cid != t.CID || p.started != t.Started || p.id == "" || t.Started == "" {
			d := i.doc(ctx, t.CID, minerBin, "status", "--json")
			stamp, e := time.Parse(time.RFC3339Nano, value(d, "written_at"))
			started, startErr := time.Parse(time.RFC3339Nano, t.Started)
			if value(d, "schema") != "1" || e != nil || startErr != nil || stamp.Before(started) {
				continue
			}
			*p = process{t.CID, t.Started, word(value(d, "blocks", "identity", "id"))}
		}
		if p.id == "" {
			continue
		}
		if _, dup := slots[p.id]; dup {
			continue
		}
		if cid == "" {
			cid = t.CID
		}
		slots[p.id] = slot
		ids = append(ids, p.id)
	}
	if cid == "" {
		return false
	}
	from := map[string]int64{}
	for _, id := range ids {
		from[id] = i.history.cursor(slots[id], id)
		if wallet, cursor := i.history.wallet(slots[id], id); wallet != "" {
			from[walletMark+wallet] = cursor
		}
	}
	// The furthest behind goes first, so that a long count cannot starve another.
	names := slices.SortedFunc(maps.Keys(from), func(a, b string) int {
		return cmp.Or(cmp.Compare(from[a], from[b]), strings.Compare(a, b))
	})
	args := []string{minerBin, "app-sample"}
	for _, name := range names {
		args = append(args, name+":"+strconv.FormatInt(from[name], 10))
	}
	doc := i.doc(context.WithValue(ctx, longRun{}, sampleLimit), cid, args...)
	tip, _ := doc["tip"].(map[string]any)
	h, at := chainTip(tip)
	if h == "" {
		return false
	}
	for _, name := range names {
		raw, err := json.Marshal(doc[name])
		var row paid
		if doc[name] == nil || err != nil || json.Unmarshal(raw, &row) != nil {
			continue
		}
		if address, ok := strings.CutPrefix(name, walletMark); ok {
			i.history.addWallet(address, row.Ledger)
		} else {
			i.history.add(slots[name], name, row)
			// A wallet seen for the first time is counted in the next round.
			if wallet, _ := i.history.wallet(slots[name], name); wallet != "" {
				_, asked := from[walletMark+wallet]
				more = more || !asked
			}
		}
		more = more || row.Ledger != nil && row.Ledger.At < at.Unix()
	}
	_ = i.history.save(filepath.Join(i.root, "app"))
	return more
}
