//go:build linux

package minerapp

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Module accounts that appear beside a miner's pay in the block events.
const (
	jobsModule     = "dendra1tkdp0jmsh9en4twqwwjycgvgn5enykr5qshcfw"
	emissionModule = "dendra1q6tym5h6cd3cxcqua9eflkf5rct8c6rsn92wrf"
	feeCollector   = "dendra17xpfvakm2amg962yls6f84z3kell8c5l27cvat"
)

// walletMark starts the name of a wallet among the names of miners. The app
// accepts no miner name that contains it.
const walletMark = "@"

// ledger is what the chain paid one miner, or one wallet without naming a
// miner, in the blocks From to To. The pay of a miner is the whole amount
// earned: the part sent to its wallet and the part held.
type ledger struct {
	From, To  int64
	Start, At int64
	Days      []ledgerDay
}
type ledgerDay struct {
	Day   int64
	Pay   uint64
	Count int
}

func (l *ledger) add(at int64, pay uint64, n int) {
	d := at / day
	k := slices.IndexFunc(l.Days, func(v ledgerDay) bool { return v.Day == d })
	if k < 0 {
		l.Days = append(l.Days, ledgerDay{Day: d})
		k = len(l.Days) - 1
	}
	l.Days[k].Pay += pay
	l.Days[k].Count += n
}

// ledger continues after the block cursor. The rig's own node indexes the
// events of the blocks it keeps; a node without that index returns nil.
// who is a miner, or a wallet after walletMark. When the time runs out before
// the first block, the ledger comes back empty and without its time.
func (read nodeReader) ledger(tip map[string]any, who string, cursor int64, until time.Time) *ledger {
	h, stamp := chainTip(tip)
	top, _ := strconv.ParseInt(h, 10, 64)
	low, err := strconv.ParseInt(value(tip, "sync_info", "earliest_block_height"), 10, 64)
	oldest, e := time.Parse(time.RFC3339Nano, value(tip, "sync_info", "earliest_block_time"))
	if err != nil || e != nil || low < 1 || top < low || cursor > top {
		return nil
	}
	if low > 1 {
		low += 20 // The node drops its oldest blocks while this reads.
	}
	l := &ledger{From: cursor + 1}
	if cursor+1 < low || cursor == 0 {
		l.From, l.Start = low, oldest.Unix()
	}
	l.To = l.From - 1
	wallet, shared := strings.CutPrefix(who, walletMark)
	var queries []string
	switch {
	case shared && account(wallet) != "":
		for _, from := range []string{jobsModule, emissionModule} {
			queries = append(queries, "transfer.recipient='"+wallet+"' AND transfer.sender='"+from+"'")
		}
	case !shared && word(who) != "":
		queries = []string{"held_pay_queued.miner_id='" + who + "'"}
	default:
		return nil
	}
	late := func() bool { return !time.Now().Before(until) }
	for l.To < top && !late() {
		if !read.page(l, queries, who, top, late) {
			break
		}
	}
	if l.To < l.From && l.To < top && !late() {
		return nil
	}
	if l.To == top {
		l.At = stamp.Unix()
	}
	return l
}

func (read nodeReader) search(method, query string, size int) (list []any, more, ok bool) {
	q := url.Values{"query": {strconv.Quote(query)}, "per_page": {strconv.Itoa(size)}, "order_by": {`"asc"`}}
	r := read("/" + method + "?" + q.Encode())
	list, _ = r[map[string]string{"block_search": "blocks", "tx_search": "txs"}[method]].([]any)
	total, err := strconv.Atoi(value(r, "total_count"))
	if err != nil || total < len(list) || total > 0 && len(list) == 0 {
		return nil, false, false
	}
	return list, total > len(list), true
}

func (read nodeReader) page(l *ledger, queries []string, who string, top int64, late func() bool) bool {
	from, to := l.To+1, top
	times := map[int64]int64{}
	for _, method := range []string{"block_search", "tx_search"} {
		key, size := "block.height", 50
		if method == "tx_search" {
			key, size = "tx.height", 100
		}
		for _, q := range queries {
			list, more, ok := read.search(method, q+" AND "+key+" >= "+strconv.FormatInt(from, 10)+" AND "+key+" <= "+strconv.FormatInt(to, 10), size)
			if !ok {
				return false
			}
			last := int64(0)
			for _, x := range list {
				m, _ := x.(map[string]any)
				raw := value(m, "height")
				if method == "block_search" {
					raw = value(m, "block", "header", "height")
				}
				n, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || n < from || n > to || n < last {
					return false
				}
				last = n
				if t, err := time.Parse(time.RFC3339Nano, value(m, "block", "header", "time")); err == nil {
					times[n] = t.Unix()
				} else if times[n] == 0 {
					times[n] = -1
				}
			}
			if more {
				to = last // This block is read whole below, whatever the page left out.
			}
		}
	}
	heights := make([]int64, 0, len(times))
	for n := range times {
		if n <= to {
			heights = append(heights, n)
		}
	}
	slices.Sort(heights)
	found := ledger{}
	for k, n := range heights {
		if late() {
			if k == 0 {
				return false
			}
			to = heights[k-1]
			break
		}
		s := strconv.FormatInt(n, 10)
		at := times[n]
		if at < 0 {
			t, err := time.Parse(time.RFC3339Nano, value(read("/header?height="+s), "header", "time"))
			if err != nil {
				return false
			}
			at = t.Unix()
		}
		block := read("/block_results?height=" + s)
		events, ok := paymentEvents(block)
		if !ok || value(block, "height") != s {
			return false
		}
		pay, count, ok := earned(events, who)
		if !ok {
			return false
		}
		if count > 0 {
			found.add(at, pay, count)
		}
		found.At = at
	}
	for _, d := range found.Days {
		l.add(d.Day*day, d.Pay, d.Count)
	}
	l.To, l.At = to, max(l.At, found.At)
	return true
}

func bankEvent(e payEvent) bool {
	return e.kind == "coin_spent" || e.kind == "coin_received" || e.kind == "transfer" || e.kind == "message"
}

// paysOut is a transfer from a module that pays miners to an ordinary account.
func paysOut(e payEvent) bool {
	from, to := e.a["sender"], e.a["recipient"]
	return e.kind == "transfer" && (from == jobsModule || from == emissionModule) && to != jobsModule && to != emissionModule && to != feeCollector
}

func coins(e payEvent) (uint64, bool) {
	raw := strings.TrimSuffix(e.a["amount"], "udndr")
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	return v, err == nil
}

// transferBefore finds the transfer that precedes an event in its own group.
func transferBefore(events []payEvent, k int) int {
	for k--; k >= 0 && bankEvent(events[k]); k-- {
		if events[k].kind == "transfer" && events[k].a["recipient"] != jobsModule {
			return k
		}
	}
	return -1
}

func earned(events []payEvent, who string) (sum uint64, n int, ok bool) {
	if wallet, shared := strings.CutPrefix(who, walletMark); shared {
		return unnamed(events, wallet)
	}
	return named(events, who)
}

// named adds up the pay of one miner. Held pay names its miner; the transfer
// just before it is the part paid at once. A held amount released later is
// not counted again.
func named(events []payEvent, id string) (sum uint64, n int, ok bool) {
	for k, e := range events {
		if e.kind != "held_pay_queued" || e.a["miner_id"] != id {
			continue
		}
		held, err := strconv.ParseUint(e.a["amount_udndr"], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		sum += held
		n++
		if p := transferBefore(events, k); p >= 0 && paysOut(events[p]) {
			v, ok := coins(events[p])
			if !ok {
				return 0, 0, false
			}
			sum += v
		}
	}
	return sum, n, true
}

// unnamed adds up the pay of a wallet that names no miner: a payment with no
// held part, and the daily GPU presence.
func unnamed(events []payEvent, wallet string) (sum uint64, n int, ok bool) {
	delegated, ok := delegation(events)
	if !ok {
		return 0, 0, false
	}
	for k, e := range events {
		if !paysOut(e) || e.a["recipient"] != wallet || delegated[k] {
			continue
		}
		next := k + 1
		for next < len(events) && bankEvent(events[next]) && (events[next].kind != "transfer" || events[next].a["recipient"] == jobsModule) {
			next++
		}
		if next < len(events) && slices.Contains([]string{"held_pay_queued", "held_pay_paid", "stake_unbonded"}, events[next].kind) {
			continue
		}
		// A job's pay follows its judges' share. A refund to the same wallet does not.
		if p := transferBefore(events, k); e.a["sender"] == jobsModule && (p < 0 || events[p].a["sender"] != jobsModule || events[p].a["recipient"] != emissionModule && events[p].a["recipient"] != feeCollector) {
			continue
		}
		v, ok := coins(e)
		if !ok {
			return 0, 0, false
		}
		if v > 0 {
			sum += v
			n++
		}
	}
	return sum, n, true
}

// delegation marks the rewards of delegated stake, which are not mining pay.
// An epoch pays the cards, then the delegators, the judges and the unwound
// audits, and its closing event gives the sum of each group.
func delegation(events []payEvent) (map[int]bool, bool) {
	marked := map[int]bool{}
	for k, e := range events {
		if e.kind != "emission_presence_epoch" {
			continue
		}
		p := k - 1
		for _, group := range []string{"unwound_paid", "judge_paid", "delegator_paid"} {
			left, err := strconv.ParseUint(e.a[group], 10, 64)
			if err != nil {
				return nil, false
			}
			for ; left > 0; p-- {
				if p < 0 {
					return nil, false
				}
				if events[p].kind != "transfer" || events[p].a["sender"] != emissionModule {
					continue
				}
				v, ok := coins(events[p])
				if !ok || v > left {
					return nil, false
				}
				left -= v
				marked[p] = group == "delegator_paid"
			}
		}
	}
	return marked, true
}
