package workloadbudget

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// blockIndex answers like the node: it loads every receipt a search matches, then cuts the page.
type blockIndex struct {
	t       *testing.T
	head    int64
	blocks  []int64 // The block of each receipt, in signer order.
	hidden  map[int]bool
	altered map[int]bool
	wrong   map[int]int64
	from    []int64
	loaded  []int
	ranges  int // Searches between two heights: the node walks every receipt of the signer.
}

func (x *blockIndex) get(_ context.Context, path string, height int64, out any) error {
	u, err := url.Parse(path)
	if err != nil {
		x.t.Fatal(err)
	}
	switch u.Path {
	case "/cosmos/base/tendermint/v1beta1/blocks/latest":
		return json.Unmarshal(fmt.Appendf(nil, `{"block":{"header":{"time":"2026-12-08T12:00:00Z","height":"%d","chain_id":"fixture"}}}`, x.head), out)
	case "/cosmos/auth/v1beta1/account_info/owner":
		return json.Unmarshal(fmt.Appendf(nil, `{"info":{"address":"owner","sequence":"%d","pub_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}}`, len(x.blocks)), out)
	}
	var first, last int64
	query := u.Query().Get("query")
	_, err = fmt.Sscanf(query, "coin_spent.spender='owner' AND tx.height = %d", &first)
	if last = first; err != nil {
		x.ranges++
		_, err = fmt.Sscanf(query, "coin_spent.spender='owner' AND tx.height >= %d AND tx.height <= %d", &first, &last)
	}
	if err != nil || height != x.head || last > x.head {
		x.t.Fatalf("unbound history query %s at %d", path, height)
	}
	var rows []string
	for i, block := range x.blocks {
		if block < first || block > last || x.hidden[i] {
			continue
		}
		if wrong, ok := x.wrong[i]; ok {
			block = wrong
		}
		amount := 2
		if x.altered[i] {
			amount = 3
		}
		rows = append(rows, fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":"2026-12-08T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":"owner"},{"key":"amount","value":"%dudndr"}]}],"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":"owner","job_id":"job-%d","fee":"1"}]},"auth_info":{"signer_infos":[{"sequence":"%d","public_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}]}}}`, i+1, block, amount, i, i))
	}
	x.from, x.loaded = append(x.from, first), append(x.loaded, len(rows))
	return json.Unmarshal(fmt.Appendf(nil, `{"total":"%d","tx_responses":[%s]}`, len(rows), strings.Join(rows[:min(100, len(rows))], ",")), out)
}

func (x *blockIndex) read(reader *Reader, pending string) (History, error) {
	x.from, x.loaded, x.ranges = nil, nil, 0
	return reader.Read(x.t.Context(), x.get, "owner", "fixture", "2026-12-08", pending)
}

func (x *blockIndex) mustRead(reader *Reader, pending string) History {
	x.t.Helper()
	h, err := x.read(reader, pending)
	if err != nil || h.Total != int64(2*len(x.blocks)) || h.Today != h.Total || len(h.OpenFees) != len(x.blocks) {
		x.t.Fatalf("total %d, today %d, %d openings of %d: %v", h.Total, h.Today, len(h.OpenFees), len(x.blocks), err)
	}
	return h
}

// Busy blocks, a pair of receipts in each, then a long silence and a quiet tail.
func busyIndex(t *testing.T) *blockIndex {
	x := &blockIndex{t: t, head: 9000}
	for block := int64(3); block < 1800; block += 5 {
		x.blocks = append(x.blocks, block, block)
	}
	for block := int64(8000); block <= 8900; block += 45 {
		x.blocks = append(x.blocks, block)
	}
	return x
}

func TestHistorySearchesOnlyTheBlocksItNeeds(t *testing.T) {
	x, reader := busyIndex(t), new(Reader)
	x.mustRead(reader, "")
	for i, n := range x.loaded {
		if n > 200 {
			t.Fatalf("search %d from block %d loaded %d of %d receipts", i, x.from[i], n, len(x.blocks))
		}
	}
	for range 130 {
		x.head += 3
		x.blocks = append(x.blocks, x.head)
		x.mustRead(reader, "")
		if len(x.from) != 3 || x.ranges != 0 || slices.Max(x.loaded) > 1 { // One search for each new block.
			t.Fatalf("head %d: searches from %v loaded %v, %d over the whole index", x.head, x.from, x.loaded, x.ranges)
		}
	}
	x.mustRead(reader, "")
	if len(x.from) != 1 {
		t.Fatalf("an unchanged history took %d searches", len(x.from))
	}

	// A selected job adds the one block that holds it.
	h := x.mustRead(reader, "job-100")
	if len(x.loaded) != 2 || x.loaded[1] > 100 || x.ranges != 0 || h.Cost != 2 || len(h.Receipts) != 1 {
		t.Fatalf("job page: loaded %v, cost %d, %d receipts", x.loaded, h.Cost, len(h.Receipts))
	}
	x.altered = map[int]bool{100: true}
	if _, err := x.read(reader, "job-100"); err == nil || err.Error() != "historical workload page changed" {
		t.Fatalf("altered page: %v", err)
	}
	x.altered = nil
	x.mustRead(reader, "")
	x.hidden = map[int]bool{100: true}
	if _, err := x.read(reader, "job-100"); err == nil {
		t.Fatal("accepted a job page without its receipt")
	}
}

func TestHistoryHoleInOldBlocks(t *testing.T) {
	holes := []int{0, 98, 99, 100, 200, 201, 717, 718, 730, 737}
	for hole := 480; hole < 600; hole++ { // Around the page that brings the first read to the head.
		holes = append(holes, hole)
	}
	for _, hole := range holes {
		x, reader := busyIndex(t), new(Reader)
		x.hidden = map[int]bool{hole: true}
		if h, err := x.read(reader, ""); err == nil {
			t.Fatalf("receipt %d of %d is missing, yet the total is %d", hole, len(x.blocks), h.Total)
		}
		x.hidden = nil
		x.mustRead(reader, "")
	}
}

// The index can still lack a receipt whose block is already far behind the head.
func TestHistoryLateReceipt(t *testing.T) {
	x, reader := busyIndex(t), new(Reader)
	x.mustRead(reader, "")
	x.blocks = append(x.blocks, x.head)
	last := len(x.blocks) - 1
	for _, ahead := range []int64{0, 1, 600, 5000} {
		x.head += ahead
		x.hidden = map[int]bool{last: true}
		if h, err := x.read(reader, ""); err == nil {
			t.Fatalf("%d blocks later, a missing receipt left the total at %d", ahead, h.Total)
		}
	}
	x.hidden = nil
	x.mustRead(reader, "")
}

// A wrong block number on the receipt after a page must not outlive the answer that held it.
func TestHistoryWrongBlock(t *testing.T) {
	for _, block := range []int64{0, 101, 100000} {
		x, reader := &blockIndex{t: t, head: 100, wrong: map[int]int64{79: block}}, new(Reader)
		for i := range int64(80) {
			x.blocks = append(x.blocks, 10+i)
		}
		if h, err := x.read(reader, ""); err == nil {
			t.Fatalf("receipt in block %d accepted, total %d", block, h.Total)
		}
		x.wrong = nil
		x.mustRead(reader, "")
	}
}

func TestHistoryLongSilence(t *testing.T) {
	x, reader := &blockIndex{t: t, head: 90000, blocks: []int64{4}}, new(Reader)
	for block := int64(40000); block < 40900; block += 3 {
		x.blocks = append(x.blocks, block)
	}
	x.mustRead(reader, "")
	if len(x.from) > 20 {
		t.Fatalf("a first read took %d searches", len(x.from))
	}
	x.mustRead(reader, "")
	if len(x.from) != 1 {
		t.Fatalf("a quiet signer took %d searches", len(x.from))
	}
}

func TestHistoryFullBlock(t *testing.T) {
	x, reader := &blockIndex{t: t, head: 100}, new(Reader)
	for range 101 {
		x.blocks = append(x.blocks, 60)
	}
	if h, err := x.read(reader, ""); err == nil || err.Error() != "too many workload receipts in one block" {
		t.Fatalf("total %d, error %v", h.Total, err)
	}
	x.blocks = append(x.blocks[:99], 61)
	x.mustRead(reader, "")
}
