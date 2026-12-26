package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtcfg "github.com/cometbft/cometbft/config"
	cmtquery "github.com/cometbft/cometbft/libs/pubsub/query"
	"github.com/cometbft/cometbft/rpc/core"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	rpctypes "github.com/cometbft/cometbft/rpc/jsonrpc/types"
	"github.com/cometbft/cometbft/state/txindex"
	"github.com/cometbft/cometbft/state/txindex/kv"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"

	"github.com/DendraNetwork/dendra-network/chain/internal/revealmark"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// indexedChain answers the transaction search of a node with the node's own code: the kv index and tx_search of
// CometBFT, then the transaction service of the SDK. Only the blocks are made up.
type indexedChain struct {
	client.CometRPC
	txindex.TxIndexer
	enc     moduletestutil.TestEncodingConfig
	service txtypes.ServiceServer
	queries []string
	// Bytes allocated by the index searches, which follow the number of index entries they read.
	allocated uint64
	compact   func(start, end []byte) error
	head      int64
	unindexed int64 // Blocks shown as the latest ones before they are indexed.
	served    int   // Transactions returned to the workload.
}

func newIndexedChain(t *testing.T) *indexedChain {
	t.Helper()
	conf := cmtcfg.TestConfig()
	conf.SetRoot(t.TempDir())
	conf.DBBackend = "goleveldb"
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "tx_index", Config: conf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &indexedChain{TxIndexer: kv.NewTxIndex(db), compact: db.Compact, enc: moduletestutil.MakeTestEncodingConfig(jobs.AppModule{})}
	c.service = authtx.NewTxServer(client.Context{Client: c, TxConfig: c.enc.TxConfig}, nil, c.enc.InterfaceRegistry)
	return c
}

func (c *indexedChain) Search(ctx context.Context, q *cmtquery.Query) ([]*abci.TxResult, error) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	found, err := c.TxIndexer.Search(ctx, q)
	runtime.ReadMemStats(&after)
	c.allocated += after.TotalAlloc - before.TotalAlloc
	return found, err
}

func (c *indexedChain) TxSearch(ctx context.Context, query string, prove bool, page, limit *int, order string) (*ctypes.ResultTxSearch, error) {
	return (&core.Environment{TxIndexer: c}).TxSearch(&rpctypes.Context{}, query, prove, page, limit, order)
}

func (c *indexedChain) Block(_ context.Context, height *int64) (*ctypes.ResultBlock, error) {
	return &ctypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height, Time: time.Unix(*height, 0).UTC()}}}, nil
}

func (c *indexedChain) RoundTrip(r *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	if epoch, miner, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/reveal/markerlist__e"), "__"); ok {
		fmt.Fprintf(out, `{"epoch":%s,"miner":%q,"root":%q,"jobs":["revealed"]}`, epoch, miner, revealmark.MerkleRoot([]string{"revealed"}))
		return out.Result(), nil
	}
	if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
		fmt.Fprintf(out, `{"block":{"header":{"height":"%d","chain_id":"fixture"}}}`, c.head+c.unindexed)
		return out.Result(), nil
	}
	q := r.URL.Query()
	c.queries = append(c.queries, q.Get("query"))
	page, _ := strconv.ParseUint(q.Get("page"), 10, 64)
	limit, _ := strconv.ParseUint(q.Get("limit"), 10, 64)
	order := txtypes.OrderBy(txtypes.OrderBy_value[q.Get("order_by")])
	res, err := c.service.GetTxsEvent(r.Context(), &txtypes.GetTxsEventRequest{Query: q.Get("query"), Page: page, Limit: limit, OrderBy: order})
	if err != nil {
		out.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(out, `{"message":%q}`, err)
		return out.Result(), nil
	}
	c.served += len(res.TxResponses)
	raw, err := codec.ProtoMarshalJSON(res, c.enc.InterfaceRegistry)
	if err != nil {
		return nil, err
	}
	out.Write(raw)
	return out.Result(), nil
}

// addBlock indexes a block as the node does, in one write.
func (c *indexedChain) addBlock(t *testing.T, height int64, refused bool, txs ...[]sdk.Msg) {
	t.Helper()
	c.write(t, height, c.block(t, height, refused, txs...))
}

func (c *indexedChain) write(t *testing.T, head int64, results []*abci.TxResult) {
	t.Helper()
	if err := c.TxIndexer.AddBatch(&txindex.Batch{Ops: results}); err != nil {
		t.Fatal(err)
	}
	c.head = head
}

// block returns what a node indexes for a block: first the vote extensions, which carry no event, then the
// transactions, with the message events of baseapp. A refused transaction keeps no message event.
func (c *indexedChain) block(t *testing.T, height int64, refused bool, txs ...[]sdk.Msg) []*abci.TxResult {
	t.Helper()
	votes, err := (&abci.ExtendedCommitInfo{Votes: []abci.ExtendedVoteInfo{{
		Validator: abci.Validator{Address: []byte("validator-address-20"), Power: 1}, VoteExtension: fmt.Appendf(nil, "extension %d", height),
		ExtensionSignature: []byte("signature"), BlockIdFlag: 2}}}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	batch := txindex.NewBatch(int64(len(txs) + 1))
	if err = batch.Add(&abci.TxResult{Height: height, Tx: votes}); err != nil {
		t.Fatal(err)
	}
	for i, msgs := range txs {
		b := c.enc.TxConfig.NewTxBuilder()
		if err = b.SetMsgs(msgs...); err != nil {
			t.Fatal(err)
		}
		b.SetMemo(fmt.Sprintf("%d/%d", height, i)) // Two transactions never share a hash.
		raw, err := c.enc.TxConfig.TxEncoder()(b.GetTx())
		if err != nil {
			t.Fatal(err)
		}
		result := abci.ExecTxResult{}
		if refused {
			result.Code = 5
		} else {
			for _, m := range msgs {
				result.Events = append(result.Events, abci.Event{Type: "message", Attributes: []abci.EventAttribute{{Key: "action", Value: sdk.MsgTypeURL(m), Index: true}}})
			}
		}
		if err = batch.Add(&abci.TxResult{Height: height, Index: uint32(i + 1), Tx: raw, Result: result}); err != nil {
			t.Fatal(err)
		}
	}
	return batch.Ops
}

var stageSigner = sdk.AccAddress("stage-signer-address").String()

func commitOf(job string) sdk.Msg {
	return &jobstypes.MsgCreateCommit{Creator: stageSigner, JobId: job, PromptCommit: revealmark.MerkleRoot([]string{"revealed"})}
}

// addHistory writes ordinary blocks: one presence proof and one commit each. It writes many blocks at a time, because
// the index syncs the disk at every write: 20,000 syncs last as long as the disk is busy.
func (c *indexedChain) addHistory(t *testing.T, from, to int64) {
	t.Helper()
	var results []*abci.TxResult
	for h := from; h <= to; h++ {
		results = append(results, c.block(t, h, false, []sdk.Msg{&jobstypes.MsgProveAvailability{Creator: stageSigner, MinerId: "m"}}, []sdk.Msg{commitOf(fmt.Sprintf("w%d__m", h))})...)
		if h == to || h%500 == 0 {
			c.write(t, h, results)
			results = results[:0]
		}
	}
}

func (c *indexedChain) workload() *workload {
	return &workload{cfg: config{rest: "http://chain.invalid", relay: "http://relay.invalid"}, http: &http.Client{Transport: c}, now: time.Now}
}

// stageRows scans the range and returns the rows from the wanted height on, sorted.
func stageRows(t *testing.T, w *workload, start, stop, wanted int64) []string {
	t.Helper()
	var rows []string
	err := w.scanMessages(t.Context(), start, stop, func(id, name string, r receipt) error {
		h, err := r.Height.Int64()
		if h >= wanted {
			rows = append(rows, fmt.Sprintf("%08d %s %s %s %s %s", h, id, name, r.revealMiner, r.Hash, r.Time))
		}
		return err
	})
	if err != nil {
		t.Fatalf("scan %d to %d: %v", start, stop, err)
	}
	slices.Sort(rows)
	return rows
}

// The short scan reads exact heights and the long one a height range. Both must give the same rows, on every
// kind of message a stage comes from.
func TestStageScanReadsTheSameRowsAtExactHeights(t *testing.T) {
	c := newIndexedChain(t)
	c.addHistory(t, 1, 100)
	redo := &jobstypes.MsgRevealVerdict{Creator: stageSigner, JobId: "judged", Jury: jobstypes.JuryKind_JURY_KIND_REDO}
	audit := &jobstypes.MsgRevealVerdict{Creator: stageSigner, JobId: "judged", Jury: jobstypes.JuryKind_JURY_KIND_AUDIT}
	c.addBlock(t, 101, false, []sdk.Msg{commitOf("a__m")}, []sdk.Msg{commitOf("a__redo__m")}, []sdk.Msg{commitOf("a__verdict__j")}, []sdk.Msg{commitOf("e7__reveals__m")})
	c.addBlock(t, 102, false, []sdk.Msg{redo}, []sdk.Msg{audit}, []sdk.Msg{&jobstypes.MsgVerifySemantic{Creator: stageSigner, JobId: "checked"}})
	c.addBlock(t, 103, false) // Only the vote extensions.
	// One transaction with two kinds of messages and the same kind twice.
	c.addBlock(t, 104, false, []sdk.Msg{commitOf("b__m"), audit, commitOf("c__m"), &jobstypes.MsgOpenJob{Creator: stageSigner, JobId: "opened"}})
	c.addBlock(t, 105, true, []sdk.Msg{commitOf("refused__m")})
	var crowd [][]sdk.Msg // More than two pages of one block.
	for i := range 230 {
		crowd = append(crowd, []sdk.Msg{commitOf(fmt.Sprintf("crowd%d__m", i))})
	}
	c.addBlock(t, 106, false, crowd...)
	c.addHistory(t, 107, 115)

	w := c.workload()
	const long = 64
	for start := int64(94); start <= 108; start++ {
		for _, blocks := range []int64{1, 3, exactScanBlocks} {
			stop := start + blocks - 1
			want := stageRows(t, w, stop-long+1, stop, start)
			if last := c.queries[len(c.queries)-1]; !strings.Contains(last, "EXISTS") {
				t.Fatalf("the long scan did not use the height range: %s", last)
			}
			c.queries = nil
			if got := stageRows(t, w, start, stop, start); !slices.Equal(got, want) {
				t.Fatalf("blocks %d to %d: %d rows at exact heights, %d from the range", start, stop, len(got), len(want))
			}
			for _, q := range c.queries {
				if strings.Contains(q, "EXISTS") || strings.Contains(q, ">") {
					t.Fatalf("blocks %d to %d used the height range: %s", start, stop, q)
				}
			}
		}
	}
	// The comparison is worth nothing if the blocks hold no stage of some kind.
	all := strings.Join(stageRows(t, w, 101, 106, 101), "\n")
	for _, row := range []string{"00000101 a commit", "00000101 a redo", "00000101 a verdict", "00000101 revealed reveal m", "00000102 judged redo", "00000102 judged verdict",
		"00000102 checked verdict", "00000104 b commit", "00000104 judged verdict", "00000104 c commit", "00000106 crowd229 commit"} {
		if strings.Count(all, row+" ") != 1 {
			t.Errorf("row %q found %d times, want once", row, strings.Count(all, row+" "))
		}
	}
	if n := strings.Count(all, "\n") + 1; n != 7+3+230 || strings.Contains(all, "refused") {
		t.Errorf("%d rows, want %d and none from the refused transaction", n, 7+3+230)
	}
	c.queries = nil
	stageRows(t, w, 90, 90+exactScanBlocks, 90)
	if len(c.queries) != 1 || !strings.Contains(c.queries[0], "EXISTS") {
		t.Errorf("a catch-up of %d blocks must use one height range: %q", exactScanBlocks+1, c.queries)
	}
}

// The generator scans the last blocks every 15 seconds: the cost must not follow the length of the chain.
func TestStageScanWorkDoesNotGrowWithTheHistory(t *testing.T) {
	c := newIndexedChain(t)
	w := c.workload()
	// The database also allocates in the background: compact it first and keep the smallest of five measures.
	cost := func(start, stop int64) uint64 {
		if err := c.compact(nil, nil); err != nil {
			t.Fatal(err)
		}
		least := uint64(math.MaxUint64)
		for range 5 {
			c.allocated = 0
			if rows := stageRows(t, w, start, stop, start); len(rows) != int(stop-start+1) {
				t.Fatalf("%d rows in blocks %d to %d", len(rows), start, stop)
			}
			least = min(least, c.allocated)
		}
		return least
	}
	c.addHistory(t, 1, 1000)
	short, shortRange := cost(998, 1000), cost(937, 1000)
	c.addHistory(t, 1001, 20000)
	long, longRange := cost(19998, 20000), cost(19937, 20000)
	t.Logf("three blocks: %d bytes at 1000 blocks, %d at 20000; 64 blocks: %d, then %d", short, long, shortRange, longRange)
	if longRange < 5*shortRange {
		t.Fatalf("the measure does not see the walk of the whole index: %d bytes, then %d", shortRange, longRange)
	}
	if long > 2*short {
		t.Fatalf("a scan of three blocks grows with the history: %d bytes at 1000 blocks, %d at 20000", short, long)
	}
}

// Regular turns of the follower read each block below the head once and at its height. After a stop it catches up with
// a range.
func TestFollowerReadsEachBlockOnceAtItsHeight(t *testing.T) {
	c := newIndexedChain(t)
	w := c.workload()
	path := filepath.Join(t.TempDir(), "cursor.json")
	turn := func(blocks int64) {
		c.addHistory(t, c.head+1, c.head+blocks)
		// The fixture's job names are not generator jobs, so the database is not written.
		if err := w.followRange(t.Context(), nil, telemetry.Scope{Network: "fixture"}, path, 1); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		turn(3)
	}
	var want []string
	for h := 1; h <= 11; h++ {
		for _, name := range []string{"CreateCommit", "RevealVerdict", "VerifySemantic"} {
			want = append(want, fmt.Sprintf("message.action='/dendra.jobs.v1.Msg%s' AND tx.height = %d", name, h))
		}
	}
	if !slices.Equal(c.queries, want) {
		t.Fatalf("queries of four regular turns:\n%s", strings.Join(c.queries, "\n"))
	}
	c.queries = nil
	turn(30)
	if len(c.queries) != 1 || !strings.HasPrefix(c.queries[0], "tx.height >= 12 AND tx.height <= 41 ") {
		t.Fatalf("queries of a catch-up of 30 blocks: %q", c.queries)
	}
}

// CometBFT shows a block as the latest one before it executes and indexes it. The follower must leave that block to a
// later turn, or its stages are lost without an error.
func TestFollowerWaitsForTheHeadToBeIndexed(t *testing.T) {
	c := newIndexedChain(t)
	w := c.workload()
	path := filepath.Join(t.TempDir(), "cursor.json")
	turn := func(name string, cursor int64, served int) {
		t.Helper()
		c.served = 0
		if err := w.followRange(t.Context(), nil, telemetry.Scope{Network: "fixture"}, path, 1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(raw)) != strconv.FormatInt(cursor, 10) || c.served != served {
			t.Fatalf("%s: cursor %s and %d transactions, want %d and %d (%v)", name, raw, c.served, cursor, served, err)
		}
	}
	// Each block holds one commit, the only transaction the follower asks for.
	c.addHistory(t, 1, 3)
	c.unindexed = 1
	turn("block 4 is saved, not indexed", 3, 3)
	turn("nothing new", 3, 0)
	c.addHistory(t, 4, 4)
	turn("block 4 is indexed, block 5 is not", 4, 1)

	// A cursor that already stands at the head is not an error, and no block is read again.
	c.unindexed = 0
	turn("cursor at the head", 4, 0)
	c.addHistory(t, 5, 6)
	turn("after a cursor at the head", 5, 1)

	// A head below the cursor is still another chain or a node far behind.
	if err := writeJSON(path, 7); err != nil {
		t.Fatal(err)
	}
	if err := w.followRange(t.Context(), nil, telemetry.Scope{Network: "fixture"}, path, 1); err == nil {
		t.Fatal("a head below the cursor was accepted")
	}
}

// A bare tx.height query is not usable: it also returns the vote extensions, which the node cannot decode.
func TestBareHeightQueryFailsOnVoteExtensions(t *testing.T) {
	c := newIndexedChain(t)
	c.addHistory(t, 1, 3)
	for query, ok := range map[string]bool{"tx.height = 2": false, "message.action='/dendra.jobs.v1.MsgCreateCommit' AND tx.height = 2": true} {
		res, err := c.service.GetTxsEvent(t.Context(), &txtypes.GetTxsEventRequest{Query: query, Page: 1, Limit: 100})
		if ok != (err == nil) || ok && len(res.TxResponses) != 1 {
			t.Errorf("%s: %v", query, err)
		}
	}
}

func TestExactStageScanRefusesAnIncompleteOrForeignBlock(t *testing.T) {
	const row = `{"height":"%d","timestamp":"2026-12-01T12:07:00Z","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateCommit","job_id":"a__m"}]}}}`
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"complete":      {`{"total":"1","tx_responses":[` + fmt.Sprintf(row, 70) + `]}`, true},
		"empty":         {`{"total":"0","tx_responses":[]}`, true},
		"another block": {`{"total":"1","tx_responses":[` + fmt.Sprintf(row, 69) + `]}`, false},
		"missing row":   {`{"total":"2","tx_responses":[` + fmt.Sprintf(row, 70) + `]}`, false},
		"no total":      {`{"tx_responses":[]}`, false},
		"no rows":       {`{"total":"0"}`, false},
	} {
		w := &workload{cfg: config{rest: "http://chain.invalid"}, now: time.Now, http: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			out := httptest.NewRecorder()
			out.WriteString(tc.body)
			return out.Result(), nil
		})}}
		if err := w.scanMessages(t.Context(), 70, 70, func(string, string, receipt) error { return nil }); (err == nil) != tc.ok {
			t.Errorf("%s: error %v", name, err)
		}
	}
}
