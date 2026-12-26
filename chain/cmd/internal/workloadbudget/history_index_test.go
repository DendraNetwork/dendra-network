package workloadbudget

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/pubsub/query"
	"github.com/cometbft/cometbft/state/txindex"
	"github.com/cometbft/cometbft/state/txindex/kv"
)

// The indexer of the node gives the same receipts for a block asked alone and for the block
// inside a longer search, and the block alone does not cost the rest of the signer's history.
func TestHistoryExactSearchOnTheNodeIndex(t *testing.T) {
	db, err := config.DefaultDBProvider(&config.DBContext{ID: "tx_index", Config: &config.Config{BaseConfig: config.BaseConfig{RootDir: t.TempDir(), DBBackend: "goleveldb", DBPath: "."}}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	index := kv.NewTxIndex(db)
	event := func(address string) abci.Event {
		return abci.Event{Type: "coin_spent", Attributes: []abci.EventAttribute{{Key: "spender", Value: address, Index: true}, {Key: "amount", Value: "2udndr", Index: true}}}
	}
	const blocks = 12000
	for height := int64(1); height <= blocks; height++ {
		var senders []string
		if height%3 == 0 {
			senders = append(senders, "owner")
		}
		senders = append(senders, "someone")
		if height%30 == 0 {
			senders = append(senders, "owner")
		}
		batch := txindex.NewBatch(int64(len(senders)))
		for i, sender := range senders {
			tx := fmt.Appendf(nil, "%d/%d", height, i)
			// The fee and the deposit are two debits of the same transaction.
			result := abci.ExecTxResult{Events: []abci.Event{event(sender), event(sender)}}
			if err := batch.Add(&abci.TxResult{Height: height, Index: uint32(i), Tx: tx, Result: result}); err != nil {
				t.Fatal(err)
			}
		}
		if err := index.AddBatch(batch); err != nil {
			t.Fatal(err)
		}
	}
	search := func(blocks string) []*abci.TxResult {
		q, err := query.New("coin_spent.spender='owner' AND " + blocks)
		if err != nil {
			t.Fatal(err)
		}
		found, err := index.Search(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(found, func(a, b *abci.TxResult) int { // As rpc/core::TxSearch does.
			return cmp.Or(cmp.Compare(a.Height, b.Height), cmp.Compare(a.Index, b.Index))
		})
		return found
	}
	byBlock := map[int64][]*abci.TxResult{}
	for _, r := range search(fmt.Sprintf("tx.height >= %d AND tx.height <= %d", 1, blocks)) {
		byBlock[r.Height] = append(byBlock[r.Height], r)
	}
	if len(byBlock) != blocks/3 || len(byBlock[30]) != 2 {
		t.Fatalf("%d blocks, %d receipts in block 30", len(byBlock), len(byBlock[30]))
	}
	for _, height := range []int64{1, 2, 3, 29, 30, 31, 300, 3000, 11970, 11999, 12000, 12001} {
		alone := search(fmt.Sprintf("tx.height = %d", height))
		if len(alone) != len(byBlock[height]) || len(alone) > 0 && !reflect.DeepEqual(alone, byBlock[height]) {
			t.Fatalf("block %d: %d receipts alone, %d in the whole search", height, len(alone), len(byBlock[height]))
		}
	}
	alone := testing.AllocsPerRun(3, func() { search("tx.height = 11999") })
	within := testing.AllocsPerRun(3, func() { search("tx.height >= 11999 AND tx.height <= 11999") })
	t.Logf("an empty block costs %.0f allocations alone, %.0f as a range", alone, within)
	if alone*20 > within {
		t.Fatalf("a search of one block costs %.0f allocations, a range %.0f", alone, within)
	}
}
