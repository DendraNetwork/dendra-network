//go:build linux

package minerapp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/query"
)

func ev(kind string, kv ...string) payEvent {
	a := map[string]string{}
	for k := 0; k < len(kv); k += 2 {
		a[kv[k]] = kv[k+1]
	}
	return payEvent{kind, a}
}

// send is the group of events the bank emits for one transfer.
func send(from, to, amount string) []payEvent {
	return []payEvent{
		ev("coin_spent", "spender", from, "amount", amount), ev("coin_received", "receiver", to, "amount", amount),
		ev("transfer", "recipient", to, "sender", from, "amount", amount), ev("message", "sender", from),
	}
}

func join(parts ...[]payEvent) (out []payEvent) {
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// finished is one finished job as mainnet block 340749 recorded it.
func finished(id, wallet, sent, held string) []payEvent {
	out := join([]payEvent{ev("coin_spent", "spender", jobsModule, "amount", "437udndr"), ev("burn", "burner", jobsModule, "amount", "437udndr")},
		send(jobsModule, feeCollector, "655udndr"), send(jobsModule, operator, "87udndr"), send(jobsModule, emissionModule, "699udndr"), send(jobsModule, wallet, sent))
	if held != "" {
		out = append(out, ev("held_pay_queued", "miner_id", id, "job_id", "w1", "amount_udndr", held))
	}
	return out
}

func TestModuleAccounts(t *testing.T) {
	for name, want := range map[string]string{"jobs": jobsModule, "emission": emissionModule, authtypes.FeeCollectorName: feeCollector} {
		if got, err := bech32.ConvertAndEncode("dendra", authtypes.NewModuleAddress(name)); err != nil || got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// epoch is the end of a daily presence epoch, as mainnet block 328320
// recorded it: the transfers of each group, then the sums.
func epoch(gpu, delegators, judges []payEvent, sums ...string) []payEvent {
	return append(join(gpu, delegators, judges), ev("emission_presence_epoch", "gpu_paid", sums[0], "delegator_paid", sums[1], "judge_paid", sums[2], "unwound_paid", "0"))
}

func TestEarned(t *testing.T) {
	const id, other = "dm1card-b", "dm1card-a"
	wallet := walletMark + payee
	queued := func(id, n string) []payEvent {
		return []payEvent{ev("held_pay_queued", "miner_id", id, "job_id", "", "amount_udndr", n)}
	}
	share := func(to, n string) []payEvent { return send(emissionModule, to, n+"udndr") }
	seat := join(share(payee, "40"), share(jobsModule, "40"), queued(id, "40"))
	for _, c := range []struct {
		name         string
		events       []payEvent
		sum, apart   uint64
		n, apartward int
	}{
		{"half held", finished(id, payee, "3148udndr", "3148"), 6296, 0, 1, 0},
		{"another card on the wallet", finished(other, payee, "3148udndr", "3148"), 0, 0, 0, 0},
		{"two cards in one block", join(finished(other, payee, "10udndr", "10"), finished(id, payee, "7udndr", "8")), 15, 0, 1, 0},
		{"all held", finished(id, payee, "", "900"), 900, 0, 1, 0},
		{"judge seat", seat, 80, 0, 1, 0},
		{"nothing held", finished(id, payee, "6296udndr", ""), 0, 6296, 0, 1},
		{"nothing held twice", join(finished(id, payee, "5udndr", ""), finished(id, payee, "6udndr", "")), 0, 11, 0, 2},
		{"held pay released later", join(send(jobsModule, payee, "50udndr"), []payEvent{ev("held_pay_paid", "miner_id", id, "recipient", payee, "amount_udndr", "50")}), 0, 0, 0, 0},
		{"job then held pay released", join(finished(id, payee, "5udndr", ""), send(jobsModule, payee, "50udndr"), []payEvent{ev("held_pay_paid", "miner_id", id)}), 0, 5, 0, 1},
		{"held pay released after a judge share", join(send(jobsModule, emissionModule, "9udndr"), send(jobsModule, payee, "50udndr"), []payEvent{ev("held_pay_paid", "miner_id", id)}), 0, 0, 0, 0},
		{"stake returned", join(send(jobsModule, payee, "50udndr"), []payEvent{ev("stake_unbonded", "miner_id", id)}), 0, 0, 0, 0},
		{"refund of a question", join(send(jobsModule, payee, "50udndr"), send(jobsModule, payee, "9udndr")), 0, 0, 0, 0},
		{"a friend's transfer", send(operator, payee, "50udndr"), 0, 0, 0, 0},
		{"presence of two cards", epoch(join(share(payee, "12000"), share(operator, "799"), share(payee, "8347")), nil, nil, "21146", "0", "0"), 0, 20347, 0, 2},
		{"presence and delegated stake", epoch(share(payee, "12000"), join(share(operator, "3"), share(payee, "547945")), seat, "12000", "547948", "80"), 80, 12000, 1, 1},
		{"a judge seat with nothing held", epoch(nil, share(payee, "7"), share(payee, "9"), "0", "7", "9"), 0, 9, 0, 1},
	} {
		if sum, n, ok := earned(c.events, id); !ok || sum != c.sum || n != c.n {
			t.Errorf("%s: %d in %d payments, %t", c.name, sum, n, ok)
		}
		if sum, n, ok := earned(c.events, wallet); !ok || sum != c.apart || n != c.apartward {
			t.Errorf("%s, wallet: %d in %d payments, %t", c.name, sum, n, ok)
		}
	}
	if _, _, ok := earned(queued(id, "x"), id); ok {
		t.Error("unreadable amount accepted")
	}
	for _, sums := range [][]string{{"12000", "5", "0"}, {"12000", "99999", "0"}, {"12000", "", "0"}} {
		if _, _, ok := earned(epoch(share(payee, "12000"), share(payee, "7"), nil, sums...), wallet); ok {
			t.Errorf("an epoch that cannot be sorted was counted: %v", sums)
		}
	}
}

type fakeBlocks struct {
	events       map[int64][]payEvent
	inTx         map[int64]bool
	broken       int64
	low, top     int64
	reads, pages int
}

var rangeRE = regexp.MustCompile(`(?i)^"(.*) and (block|tx)\.height >= (\d+) and (?:block|tx)\.height <= (\d+)"$`)

func (f *fakeBlocks) at(h int64) string {
	return time.Unix(time.Now().Unix()-(f.top-h)*60, 0).UTC().Format(time.RFC3339Nano)
}
func (f *fakeBlocks) tip() map[string]any {
	return decode(fmt.Appendf(nil, `{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"%d","latest_block_time":%q,"earliest_block_height":"%d","earliest_block_time":%q,"catching_up":false}}`, f.top, f.at(f.top), f.low, f.at(f.low)))
}
func (f *fakeBlocks) read(path string) map[string]any {
	u, _ := url.Parse(path)
	q := u.Query()
	h, _ := strconv.ParseInt(q.Get("height"), 10, 64)
	var doc any
	switch u.Path {
	case "/block_search", "/tx_search":
		f.pages++
		m := rangeRE.FindStringSubmatch(q.Get("query"))
		size, _ := strconv.Atoi(q.Get("per_page"))
		from, _ := strconv.ParseInt(m[3], 10, 64)
		to, _ := strconv.ParseInt(m[4], 10, 64)
		var list []any
		total := 0
		for h := from; h <= to; h++ {
			if len(f.events[h]) == 0 || f.inTx[h] != (m[2] == "tx") {
				continue
			}
			total++
			if len(list) < size {
				if m[2] == "tx" {
					list = append(list, map[string]any{"height": fmt.Sprint(h)})
				} else {
					list = append(list, map[string]any{"block": map[string]any{"header": map[string]any{"height": fmt.Sprint(h), "time": f.at(h)}}})
				}
			}
		}
		doc = map[string]any{map[string]string{"block": "blocks", "tx": "txs"}[m[2]]: list, "total_count": fmt.Sprint(total)}
	case "/header":
		doc = map[string]any{"header": map[string]any{"time": f.at(h)}}
	case "/block_results":
		f.reads++
		if h == f.broken {
			return nil
		}
		var events []any
		for _, e := range f.events[h] {
			var kv []any
			for k, v := range e.a {
				kv = append(kv, map[string]any{"key": k, "value": v})
			}
			events = append(events, map[string]any{"type": e.kind, "attributes": kv})
		}
		res := map[string]any{"height": fmt.Sprint(h), "txs_results": nil, "finalize_block_events": events}
		if f.inTx[h] {
			res["finalize_block_events"], res["txs_results"] = nil, []any{map[string]any{"code": 0, "events": events}}
		}
		doc = res
	}
	raw, _ := json.Marshal(doc)
	return decode(raw)
}

func total(l *ledger) (sum uint64, n int) {
	for _, d := range l.Days {
		sum += d.Pay
		n += d.Count
	}
	return sum, n
}

func TestLedger(t *testing.T) {
	const id = "dm1card-b"
	f := &fakeBlocks{events: map[int64][]payEvent{}, inTx: map[int64]bool{}, low: 1, top: 4000}
	for h := int64(2); h < 4000; h += 13 {
		f.events[h] = finished(id, payee, "3148udndr", "3148")
		f.inTx[h] = h%5 == 0
	}
	jobs := len(f.events)
	soon := func() time.Time { return time.Now().Add(time.Minute) }
	run := func(cursor int64) *ledger {
		return nodeReader(f.read).ledger(f.tip(), id, cursor, soon())
	}
	l := run(0)
	if sum, n := total(l); l.From != 1 || l.To != 4000 || n != jobs || sum != uint64(jobs)*6296 || f.reads != jobs || len(l.Days) < 3 {
		t.Fatalf("%d payments of %d, %d udndr, %d reads, %+v", n, jobs, sum, f.reads, l)
	}
	f.reads = 0
	if l := run(3990); l.From != 3991 || l.To != 4000 || f.reads > 1 {
		t.Fatal("blocks read again")
	}
	if l := run(4000); l == nil || l.To != 4000 || len(l.Days) != 0 {
		t.Fatal("no news is not a failure")
	}
	if run(4001) != nil {
		t.Fatal("a node behind the count was accepted")
	}
	// An unreadable block stops the count before its page, never after it.
	f.broken = 2 + 13*150
	first := run(0)
	if first == nil || first.To >= f.broken || first.At == 0 {
		t.Fatalf("%+v", first)
	}
	f.broken = 0
	a, n := total(first)
	b, m := total(run(first.To))
	if a+b != uint64(jobs)*6296 || n+m != jobs {
		t.Fatal("resume lost or repeated a payment")
	}
	f.low = 2000
	if l := run(100); l.From != 2020 || l.Start == 0 {
		t.Fatalf("missing blocks were hidden: %+v", l)
	}
	if nodeReader(func(string) map[string]any { return nil }).ledger(f.tip(), id, 0, soon()) != nil {
		t.Fatal("a node without an index gave a zero")
	}
}

// A count that runs out of time keeps what it has read and goes on later.
func TestSlowLedger(t *testing.T) {
	f := &fakeBlocks{events: map[int64][]payEvent{}, inTx: map[int64]bool{}, low: 1, top: 400}
	for h := int64(2); h < 400; h += 4 {
		f.events[h] = finished("dm1card-b", payee, "6296udndr", "")
	}
	slow := nodeReader(func(path string) map[string]any {
		if strings.HasPrefix(path, "/block_results") {
			time.Sleep(2 * time.Millisecond)
		}
		return f.read(path)
	})
	wallet := walletMark + payee
	if l := slow.ledger(f.tip(), wallet, 0, time.Now()); l == nil || l.At != 0 || l.To >= l.From {
		t.Fatalf("no time is not a failure: %+v", l)
	}
	var sum uint64
	rounds, cursor := 0, int64(0)
	for ; cursor < 400 && rounds < 200; rounds++ {
		l := slow.ledger(f.tip(), wallet, cursor, time.Now().Add(30*time.Millisecond))
		if l == nil {
			t.Fatal("a slow node was taken for a node without a list")
		}
		pay, _ := total(l)
		sum += pay
		cursor = max(cursor, l.To)
	}
	if cursor != 400 || sum != 100*6296 || rounds < 3 {
		t.Fatalf("block %d after %d rounds, %d udndr", cursor, rounds, sum)
	}
}

func TestMinerLists(t *testing.T) {
	all := jobs.QueryAllMinerResponse{Miner: []jobs.Miner{{MinerId: "a", Operator: operator, PayoutAddress: payee}, {MinerId: "b", Operator: payee}}, Pagination: &query.PageResponse{}}
	one := jobs.QueryGetMinerResponse{Miner: jobs.Miner{MinerId: "a", Creator: owner, Operator: operator}}
	read := nodeReader(func(path string) map[string]any {
		raw, _ := all.Marshal()
		if strings.Contains(path, "GetMiner") {
			raw, _ = one.Marshal()
		}
		return map[string]any{"response": map[string]any{"height": "48", "code": "0", "value": base64.StdEncoding.EncodeToString(raw)}}
	})
	if n := read.wallets("48"); n[payee] != 2 {
		t.Fatalf("%v", n)
	}
	all.Pagination.NextKey = []byte{1}
	if read.wallets("48") != nil {
		t.Fatal("half a list of miners was accepted")
	}
	if read.miner("48", "a") == nil || read.miner("48", "b") != nil {
		t.Fatal("the record of another miner was accepted")
	}
}
