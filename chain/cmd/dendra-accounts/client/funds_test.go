package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// fundsSigner and fundsOther are valid addresses built at run time, so no literal stands for a real account.
var (
	fundsSigner = testAddress
	fundsOther  = mustOtherAddress()
)

func mustOtherAddress() string {
	a, err := bech32.ConvertAndEncode("dendra", []byte("jihgfedcba9876543210"))
	if err != nil {
		panic(err)
	}
	return a
}

// fundsNode serves the reads of --check-funds at block 10. Every debit search fails and is counted:
// the check reads the incoming transfers and the balance, never the signer's whole spending history (H73).
type fundsNode struct {
	chain      string
	head       int64
	balance    string
	rows       []map[string]any
	total      int         // The total the index announces; -1 announces len(rows).
	pageTotal  map[int]int // A total announced on one page only.
	badHeight  bool
	pages      []int
	debitReads int
}

func newFundsNode(balance string, rows ...map[string]any) *fundsNode {
	// A real node answers an empty search with an empty list, never null.
	return &fundsNode{chain: "dendra", head: 10, balance: balance, rows: append([]map[string]any{}, rows...), total: -1}
}

func credit(hash string, height int64, code any, receiver, amount string) map[string]any {
	row := map[string]any{"txhash": hash, "height": strconv.FormatInt(height, 10),
		"events": []any{map[string]any{"type": "coin_received", "attributes": []any{
			map[string]any{"key": "receiver", "value": receiver},
			map[string]any{"key": "amount", "value": amount},
			map[string]any{"key": "msg_index", "value": "0"}}}}}
	if code != nil {
		row["code"] = code
	}
	return row
}

func fundsHash(n int) string { return fmt.Sprintf("%064X", n) }

func (f *fundsNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(body any) {
		height := r.Header.Get("x-cosmos-block-height")
		if f.badHeight && height != "" {
			height = "9"
		}
		w.Header().Set("x-cosmos-block-height", height)
		_ = json.NewEncoder(w).Encode(body)
	}
	q := r.URL.Query()
	switch r.URL.Path {
	case "/cosmos/base/tendermint/v1beta1/blocks/latest":
		reply(map[string]any{"block": map[string]any{"header": map[string]any{
			"height": strconv.FormatInt(f.head, 10), "chain_id": f.chain, "time": "2026-12-20T20:00:00Z"}}})
	case "/cosmos/bank/v1beta1/balances/" + fundsSigner + "/by_denom":
		reply(map[string]any{"balance": map[string]any{"denom": "udndr", "amount": f.balance}})
	case "/cosmos/tx/v1beta1/txs":
		if strings.Contains(q.Get("query"), "coin_spent") {
			f.debitReads++
			http.Error(w, "the debit index is too slow to read", http.StatusServiceUnavailable)
			return
		}
		want := fmt.Sprintf("coin_received.receiver='%s' AND tx.height <= %d", fundsSigner, f.head)
		if q.Get("query") != want || q.Get("order_by") != "ORDER_BY_ASC" || q.Get("limit") != "100" ||
			r.Header.Get("x-cosmos-block-height") != strconv.FormatInt(f.head, 10) {
			http.Error(w, "unexpected search", http.StatusBadRequest)
			return
		}
		page, err := strconv.Atoi(q.Get("page"))
		if err != nil || page < 1 {
			http.Error(w, "bad page", http.StatusBadRequest)
			return
		}
		f.pages = append(f.pages, page)
		low := min((page-1)*100, len(f.rows))
		high := min(low+100, len(f.rows))
		total := len(f.rows)
		if f.total >= 0 {
			total = f.total
		}
		if n, ok := f.pageTotal[page]; ok {
			total = n
		}
		reply(map[string]any{"total": strconv.Itoa(total), "tx_responses": f.rows[low:high]})
	default:
		http.Error(w, "unknown path", http.StatusNotFound)
	}
}

func runFunds(t *testing.T, node *fundsNode, total string) error {
	t.Helper()
	srv := httptest.NewServer(node)
	defer srv.Close()
	return checkFunds([]string{fundsSigner, total, "100000"}, srv.URL)
}

// TestFundsReadsIncomingTransfers keeps the H73 remedy: 29.1 DNDR came in, 24.1 DNDR remain, so 5 DNDR were
// spent; a lifetime total of 29 DNDR leaves 24 DNDR, exactly the balance above the 0.1 DNDR floor, and one
// micro-DNDR more is refused. No debit search is made.
func TestFundsReadsIncomingTransfers(t *testing.T) {
	node := newFundsNode("24100000", credit(fundsHash(1), 1, 0, fundsSigner, "29100000udndr"))
	if err := runFunds(t, node, "29000000"); err != nil {
		t.Fatalf("a covered lifetime total was refused: %v", err)
	}
	if err := runFunds(t, node, "29000001"); err == nil {
		t.Fatal("a lifetime total one micro-DNDR above the funding was accepted")
	}
	if node.debitReads != 0 {
		t.Fatalf("the check searched the signer's debits %d times", node.debitReads)
	}
}

// TestFundsCountsOnlyCreditsToTheSigner: a failed transaction moved nothing, a credit to another account is not
// the signer's, and only the udndr part of a multi-coin amount counts. Counting the failed 1 DNDR would lower the
// bound on spending and let 29.000001 DNDR through.
func TestFundsCountsOnlyCreditsToTheSigner(t *testing.T) {
	other := fundsOther
	node := newFundsNode("24100000",
		credit(fundsHash(1), 1, 0, fundsSigner, "27100000udndr"),
		credit(fundsHash(2), 2, 5, fundsSigner, "1000000udndr"),
		credit(fundsHash(3), 3, 0, other, "9000000udndr"),
		credit(fundsHash(4), 4, 0, fundsSigner, "7uatom,2000000udndr"))
	if err := runFunds(t, node, "29000000"); err != nil {
		t.Fatalf("a covered lifetime total was refused: %v", err)
	}
	if err := runFunds(t, node, "29000001"); err == nil {
		t.Fatal("a failed transfer or another account's credit was counted as funding")
	}
}

// TestFundsUnindexedCreditsAskForMore: funds the index does not show (genesis, a governance payment) leave the
// spending bound at zero, so the whole lifetime total must fit above the floor.
func TestFundsUnindexedCreditsAskForMore(t *testing.T) {
	node := newFundsNode("24100000")
	if err := runFunds(t, node, "24000000"); err != nil {
		t.Fatalf("a total that fits the balance was refused: %v", err)
	}
	if err := runFunds(t, node, "24000001"); err == nil {
		t.Fatal("a total above the balance was accepted with no indexed funding")
	}
}

// TestFundsReadsEveryPage: 150 transfers of 0.1 DNDR span two pages of the index; 15 DNDR came in and 10.1 remain.
func TestFundsReadsEveryPage(t *testing.T) {
	var rows []map[string]any
	for i := range 150 {
		rows = append(rows, credit(fundsHash(i+1), int64(1+i%9), 0, fundsSigner, "100000udndr"))
	}
	node := newFundsNode("10100000", rows...)
	if err := runFunds(t, node, "14900000"); err != nil {
		t.Fatalf("a covered lifetime total was refused: %v", err)
	}
	if err := runFunds(t, node, "14900001"); err == nil {
		t.Fatal("the second page was not read")
	}
	if len(node.pages) != 4 || node.pages[0] != 1 || node.pages[1] != 2 {
		t.Fatalf("pages read %v, want 1 and 2 for each run", node.pages)
	}
}

// TestFundsReadsTheOldestTransfersOnly: anyone can send the signer dust. Past fundingRows the oldest transfers are
// read and the rest left out, which only lowers the bound: the funding at block 1 still counts, the check still
// answers, and the 500 newer transfers of 1 udndr are not counted.
func TestFundsReadsTheOldestTransfersOnly(t *testing.T) {
	rows := []map[string]any{credit(fundsHash(1), 1, 0, fundsSigner, "29100000udndr")}
	for i := range fundingRows + 499 {
		rows = append(rows, credit(fundsHash(i+2), 2, 0, fundsSigner, "1udndr"))
	}
	node := newFundsNode("24100999", rows...)
	// Read: 29.1 DNDR plus 999 udndr against 24.100999 DNDR, so 5 DNDR spent and 24.000999 DNDR above the floor;
	// counting the 499 unread transfers would let 29.001 DNDR through.
	if err := runFunds(t, node, "29000999"); err != nil {
		t.Fatalf("a covered lifetime total was refused under a flood of dust: %v", err)
	}
	if err := runFunds(t, node, "29001000"); err == nil {
		t.Fatal("the transfers past the bound were counted")
	}
	if want := 2 * fundingRows / 100; len(node.pages) != want {
		t.Fatalf("read %d pages, want %d", len(node.pages), want)
	}
}

// TestFundsRefusesAnInconsistentIndex: every doubt about the index or the node ends the check with a refusal, each
// from the guard that names it.
func TestFundsRefusesAnInconsistentIndex(t *testing.T) {
	funded := func() *fundsNode {
		return newFundsNode("24100000", credit(fundsHash(1), 1, 0, fundsSigner, "29100000udndr"))
	}
	type refusal struct {
		build func() *fundsNode
		why   string
	}
	cases := map[string]refusal{
		"short page": {func() *fundsNode { n := funded(); n.total = 2; return n }, "missing incoming transfers"},
		"row above the pinned block": {func() *fundsNode {
			return newFundsNode("24100000", credit(fundsHash(1), 11, 0, fundsSigner, "29100000udndr"))
		}, "invalid incoming transfer"},
		"same transaction twice": {func() *fundsNode {
			n := funded()
			n.rows = append(n.rows, credit(fundsHash(1), 2, 0, fundsSigner, "1udndr"))
			return n
		}, "invalid incoming transfer"},
		"malformed amount": {func() *fundsNode {
			return newFundsNode("24100000", credit(fundsHash(1), 1, 0, fundsSigner, "29100000xudndr!"))
		}, "invalid bank credit"},
		"malformed hash": {func() *fundsNode {
			return newFundsNode("24100000", credit("not-a-hash", 1, 0, fundsSigner, "29100000udndr"))
		}, "invalid incoming transfer"},
		"missing result code": {func() *fundsNode {
			return newFundsNode("24100000", credit(fundsHash(1), 1, nil, fundsSigner, "29100000udndr"))
		}, "invalid incoming transfer"},
		"credit without a receiver": {func() *fundsNode {
			n := funded()
			n.rows[0]["events"] = []any{map[string]any{"type": "coin_received", "attributes": []any{
				map[string]any{"key": "amount", "value": "29100000udndr"}}}}
			return n
		}, "bank credit lacks a receiver or an amount"},
		"negative count": {func() *fundsNode { n := funded(); n.total = -1; n.pageTotal = map[int]int{1: -1}; return n },
			"invalid count of incoming transfers"},
		"index changed between pages": {func() *fundsNode {
			var rows []map[string]any
			for i := range 150 {
				rows = append(rows, credit(fundsHash(i+1), 1, 0, fundsSigner, "1udndr"))
			}
			n := newFundsNode("24100000", rows...)
			n.pageTotal = map[int]int{2: 149}
			return n
		}, "the index changed between two pages"},
		"another network":    {func() *fundsNode { n := funded(); n.chain = "dendra-testnet"; return n }, "another network"},
		"unconfirmed height": {func() *fundsNode { n := funded(); n.badHeight = true; return n }, "historical height"},
		"unreadable balance": {func() *fundsNode { n := funded(); n.balance = "-1"; return n }, "cannot read the workload balance"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := runFunds(t, c.build(), "1000000")
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("got %v, want a refusal naming %q", err, c.why)
			}
		})
	}
}
