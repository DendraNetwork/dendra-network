package workloadbudget

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GetAt checks complete JSON and requires the node to acknowledge a pinned height.
func GetAt(ctx context.Context, client *http.Client, base, path string, height int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	if height > 0 {
		req.Header.Set("x-cosmos-block-height", strconv.FormatInt(height, 10))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusInternalServerError {
		resp.Body.Close()
		retry, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := waitHistoryRetry(retry); err != nil {
			return err
		}
		resp, err = client.Do(req.Clone(retry))
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("history query returned HTTP %d", resp.StatusCode)
	}
	if height > 0 && resp.Header.Get("x-cosmos-block-height") != strconv.FormatInt(height, 10) {
		return errors.New("node did not confirm the requested historical height")
	}
	const limit = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(raw) > limit {
		return errors.New("oversized history page")
	}
	return json.Unmarshal(raw, out)
}

func waitHistoryRetry(ctx context.Context) error {
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}

type bankEvent struct {
	Type       string
	Attributes []struct{ Key, Value string }
}
type signingKey struct {
	Type string `json:"@type"`
	Key  string
}
type Receipt struct {
	Hash   string    `json:"txhash"`
	Time   time.Time `json:"timestamp"`
	Events []bankEvent
	Code   *uint32
	Height json.Number
	RawLog string `json:"raw_log"`
	Tx     struct {
		Auth struct {
			Signers []struct {
				Public   signingKey `json:"public_key"`
				Sequence string
			} `json:"signer_infos"`
		} `json:"auth_info"`
		Body struct {
			Messages []struct {
				Type         string `json:"@type"`
				Creator      string
				PromptCommit string `json:"prompt_commit"`
				Jury         string `json:"jury"`
				Fee          json.RawMessage
				JobID        string `json:"job_id"`
			}
		}
	}
}

func (r Receipt) Debit(address string) (int64, error) {
	var total int64
	for _, e := range r.Events {
		if e.Type != "coin_spent" {
			continue
		}
		spender, amount := "", ""
		for _, a := range e.Attributes {
			switch a.Key {
			case "spender":
				if spender != "" {
					return 0, errors.New("duplicate spender")
				}
				spender = a.Value
			case "amount":
				if amount != "" {
					return 0, errors.New("duplicate amount")
				}
				amount = a.Value
			}
		}
		if spender == "" {
			return 0, errors.New("bank debit lacks a spender")
		}
		if spender != address {
			continue
		}
		digits, ok := strings.CutSuffix(amount, "udndr")
		n, err := strconv.ParseInt(digits, 10, 64)
		if !ok || err != nil || n <= 0 || strconv.FormatInt(n, 10) != digits || n > math.MaxInt64-total {
			return 0, errors.New("invalid bank debit")
		}
		total += n
	}
	if total == 0 {
		return 0, errors.New("no matching bank debit")
	}
	return total, nil
}

type Opening struct {
	Hash, Day, State   string
	Fee, Debit, Height int64
}

// Paid reports a terminal payment marker from a pinned job read.
func (o Opening) Paid() bool {
	markers := strings.Split(o.State, "+")
	return slices.Contains(markers, "paid") || slices.Contains(markers, "settled")
}

// Refunds binds each observed end-block refund to its successful opening transaction.
type Refunds map[string]int64

type History struct {
	HashIndexed              bool               // The optional broadcast hash occurs anywhere in the pinned signer sequence.
	Openings                 map[string]Opening // Successful openings without an indexed settlement.
	Refunded, RefundedToday  int64
	OpenFees                 map[string]int64 // Single-message openings confirmed in the pinned signer sequence.
	Head, Total, Today, Cost int64
	Time                     time.Time
	Network                  string
	Settled, FailedOpen      bool
	Receipts                 []Receipt
	allOpenings              []jobOpening // Also holds openings with an indexed settlement, for refund proof.
	expired, expiredToday    int64
}

type jobOpening struct {
	Job string
	Opening
}

type ReadJSON func(context.Context, string, int64, any) error

// A Reader keeps the running total of one signer's debits, with the fingerprint of every receipt
// it added. A read asks the node only for the blocks after the last one: the account sequence at
// the pinned height proves that no receipt is missing, so a total without its end is never returned.
//
// The index walks every receipt of the signer for a search between two heights, and loads each
// one it matches before it cuts a page. A search of one block reads that block alone.
//
// Keep saves the total in a file. CheckDaily compares it with the complete history. Any doubt
// drops the total, and the next read starts again from the first block. A complete read that finds
// less than was proved is refused, and done again every floorRetry until the node is repaired.
type Reader struct {
	mu     sync.Mutex
	prefix historyPrefix
	floor  *provenTotal // A total in doubt: the read that replaces it cannot find less.

	path     string
	log      func(string, ...any)
	lock     *os.File
	saved    int  // The receipts in the file.
	stored   bool // Nothing but new receipts is missing from the file.
	nextSave time.Time
	unproven bool // The last receipt of the file is still to compare with the index.
	unsaid   bool // A doubt is not in the file yet.

	lineage   int // Changes when the total is dropped.
	checking  bool
	nextCheck time.Time
	pause     time.Duration
}

// A provenTotal is the sum of every debit up to a block.
type provenTotal struct {
	Height int64     `json:"height"`
	Total  int64     `json:"total"`
	Retry  time.Time `json:"retry,omitzero"` // Set by a refusal: when the whole history is read again.
}

type historyPrefix struct {
	address, network string
	key              signingKey
	history          History // The openings of the entries, and the head and time of the last read.
	total            int64
	days             map[string]int64 // The debits of each UTC day.
	seen             map[[8]byte]bool // The end of each hash: the entries hold it whole.
	entries          []entry
	height           int64     // Every receipt up to this block is in entries.
	checked          time.Time // When the last complete read or comparison began.
}

type digest [sha256.Size]byte

func (d digest) end() [8]byte { return [8]byte(d[len(d)-8:]) }

// An entry is what the running total keeps of one receipt, in signer order.
type entry struct {
	Hash    digest   `json:"hash"`
	Height  int64    `json:"height"`
	Day     string   `json:"day"`
	Debit   int64    `json:"debit"`
	Fee     int64    `json:"fee,omitempty"`     // The escrow, when the receipt opens Jobs[0].
	Jobs    []string `json:"jobs,omitempty"`    // The signer's workload jobs it names.
	Settled []string `json:"settled,omitempty"` // The jobs it settles.
	Print   digest   `json:"print"`             // The fingerprint of the whole receipt.
}

const (
	indexRows   = 100  // The most receipts the node returns at once.
	liveRows    = 50   // A longer end is closed below its last block first.
	indexBlocks = 500  // A first read searches this many blocks at a time,
	maxBlocks   = 2000 // and up to this many while they hold few receipts.
	exactBlocks = 32   // Up to this many new blocks are searched one by one.
	saveRows    = 200  // New receipts between two writes of the file.

	// A total without a complete comparison for this long is read again from the first block.
	staleHistory = 48 * time.Hour
	floorRetry   = 10 * time.Minute
)

var (
	errIncomplete = errors.New("incomplete indexed workload history")
	errMissing    = errors.New("missing workload receipts")
	errChanged    = errors.New("historical workload page changed")
	errSequence   = errors.New("missing or mismatched workload signer sequence")
)

func Read(ctx context.Context, get ReadJSON, address, network, day, pending string) (History, error) {
	var reader Reader
	return reader.Read(ctx, get, address, network, day, pending)
}

func (reader *Reader) Read(ctx context.Context, get ReadJSON, address, network, day, pending string) (History, error) {
	return reader.ReadWithHash(ctx, get, address, network, day, pending, "")
}

type blockHeader struct {
	Time    time.Time
	Height  json.Number
	ChainID string `json:"chain_id"`
}

func latestBlock(ctx context.Context, get ReadJSON) (blockHeader, error) {
	var head struct{ Block struct{ Header blockHeader } }
	err := get(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", 0, &head)
	return head.Block.Header, err
}

func (reader *Reader) ReadWithHash(ctx context.Context, get ReadJSON, address, network, day, pending, hash string) (History, error) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	var h History
	head, err := latestBlock(ctx, get)
	if err != nil {
		return h, err
	}
	if head.Time.IsZero() || head.Time.UTC().Format(time.DateOnly) != day {
		return h, errors.New("node and driver disagree on the current UTC day")
	}
	height, err := head.Height.Int64()
	if err != nil || height < 1 {
		return h, errors.New("unavailable block height for workload admission")
	}
	if network != "" && head.ChainID != network {
		return h, errors.New("workload node and telemetry network differ")
	}
	h.Head, h.Time, h.Network = height, head.Time, head.ChainID
	var account struct {
		Info *struct {
			Address  string
			Sequence *string
			Public   signingKey `json:"pub_key"`
		}
	}
	if err := get(ctx, "/cosmos/auth/v1beta1/account_info/"+address, height, &account); err != nil {
		return h, err
	}
	if account.Info == nil || account.Info.Address != address || account.Info.Sequence == nil {
		return h, errors.New("incomplete workload account")
	}
	seq, err := strconv.ParseUint(*account.Info.Sequence, 10, 64)
	if err != nil {
		return h, err
	}

	reader.load()
	p := &reader.prefix
	if p.seen == nil || p.address != address || p.network != h.Network {
		if p.seen != nil {
			reader.logf("the signer total is that of %s on %s: the whole history of %s is read", p.address, p.network, address)
		}
		reader.floor = nil
		reader.restart(address, h.Network)
	}
	if len(p.entries) > 0 && p.key != account.Info.Public {
		reader.doubt(errors.New("the signer's public key changed"))
	}
	p.key = account.Info.Public
	if height < p.history.Head || h.Time.Before(p.history.Time) || seq < uint64(len(p.entries)) {
		return h, fmt.Errorf("signer history precedes a verified page: the node is at block %d of %s with %d transactions of the signer, the total covers %d up to block %d of %s; wait for the node to catch up%s",
			height, h.Time.Format(time.RFC3339), seq, len(p.entries), p.history.Head, p.history.Time.Format(time.RFC3339), reader.discard("if it now follows another chain"))
	}
	if len(p.entries) > 0 && h.Time.Sub(p.checked) > staleHistory {
		reader.doubt(errors.New("no complete comparison for two days"))
	}
	if f := reader.floor; f != nil && !f.Retry.IsZero() {
		// A longer wait than the refusal set means that the clock moved back.
		if wait := time.Until(f.Retry); wait <= 0 || wait > floorRetry {
			reader.doubt(errors.New("a higher total was proved before"))
		}
	}
	if n := uint64(len(p.entries)); n > 0 && (reader.unproven || seq == n) {
		// A new receipt proves by its sequence that it follows the last one. Without any, or
		// with a total read from the file, the last receipt is compared with the index.
		if _, err := p.reread(ctx, get, height, p.lastBlock()); err == errChanged {
			reader.doubt(errors.New("the last receipt changed in the index"))
		} else if err != nil {
			return h, err
		}
	}
	reader.unproven = false
	if p.height == 0 {
		p.checked = h.Time // A complete read begins.
	}
	if reader.unsaid {
		if err := reader.save(); err != nil {
			return h, fmt.Errorf("cannot record a doubt on the signer total: %w; nothing is answered until %s can be written: free its disk or repair its folder", err, reader.path)
		}
	}

	var found []Receipt // The receipts of the pending job among those read now.
	fresh := map[int64]bool{}
	retried := false
	start, before := p.height, len(p.entries)
	for span := int64(indexBlocks); p.height < height || uint64(len(p.entries)) < seq; {
		remaining := seq - uint64(len(p.entries))
		low, high := p.height, height
		if remaining > 4*liveRows {
			high = min(low+span, height)
		}
		expected := func(total uint64) bool {
			return total == remaining || total < remaining && high < height
		}
		var rows []Receipt
		var total uint64
		if start > 0 && high-low <= exactBlocks {
			rows, err = searchBlocks(ctx, get, address, low, high, height)
			total = uint64(len(rows))
			if err == nil && !expected(total) {
				err = errIncomplete
			}
		} else {
			rows, total, err = searchRange(ctx, get, address, low, high, height, expected)
		}
		if !retried && (err == errIncomplete || err == errMissing) {
			// The index can still be catching up to the pinned account sequence. Search again
			// from the last receipt: a later one can only be above it.
			retried = true
			low = p.lastBlock()
			retry, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err = waitHistoryRetry(retry); err == nil {
				rows, total, err = searchRange(retry, get, address, low, high, height, expected)
			}
			cancel()
		}
		if err != nil {
			return h, err
		}
		closed := high
		if total > liveRows || high < height {
			// The last receipt proves by its sequence that none is missing below its block.
			whole, last := 0, int64(0)
			if len(rows) > 0 {
				cut := rows[len(rows)-1]
				signers, sequence := cut.Tx.Auth.Signers, strconv.Itoa(len(p.entries)+len(rows)-1)
				if last, err = cut.Height.Int64(); err != nil || last <= low || last > high || len(signers) != 1 || signers[0].Sequence != sequence {
					return h, errSequence
				}
				whole = slices.IndexFunc(rows, func(r Receipt) bool { return r.Height == cut.Height })
			}
			switch {
			case whole > 0:
				rows, closed, span = rows[:whole], last-1, min(span, maxBlocks)
				if total <= liveRows {
					span = min(2*span, maxBlocks)
				} else if total > indexRows {
					span = max(span/2, indexBlocks)
				}
			case high < height:
				span *= 2
				continue
			case total > indexRows:
				return h, errors.New("too many workload receipts in one block")
			}
		}
		for _, r := range rows {
			e, err := newEntry(r, address, p.key, len(p.entries))
			if err == nil && (e.Height <= low || e.Height > closed || e.Height < p.lastBlock() || e.Day > day || r.Time.After(h.Time)) {
				err = errors.New("receipt outside account snapshot")
			}
			if err == nil {
				err = p.add(e)
			}
			if err != nil {
				reader.doubt(err)
				return h, err
			}
			if pending != "" && slices.Contains(e.Jobs, pending) {
				found, fresh[e.Height] = append(found, r), true
			}
		}
		p.height, p.history.Head, p.history.Time = closed, height, h.Time
		reader.keep(max(saveRows, reader.saved/4))
	}
	p.history.Head, p.history.Time = height, h.Time
	if f := reader.floor; f != nil {
		if total := p.totalAt(f.Height); total < f.Total {
			if f.Retry.IsZero() {
				f.Retry, reader.stored = time.Now().UTC().Add(floorRetry), false
				reader.keep(saveRows)
			}
			return h, fmt.Errorf("signer debit history went backwards: %d udndr at block %d after %d were proved there; repair the transaction index of the node, the whole history is read again after %s%s",
				total, f.Height, f.Total, f.Retry.Format(time.RFC3339), reader.discard("if the lower total is the true one"))
		}
		reader.floor, reader.stored = nil, false
	}
	if start == 0 || len(p.entries)-before > liveRows {
		reader.stored = false // A long read is saved to its end.
	}
	reader.keep(saveRows)

	h.Total, h.Today = p.total, p.days[day]
	h.OpenFees, h.Openings = maps.Clone(p.history.OpenFees), maps.Clone(p.history.Openings)
	h.allOpenings = slices.Clip(p.history.allOpenings) // Shared: the prefix only appends to it.
	var wanted digest
	h.HashIndexed = wanted.UnmarshalText([]byte(hash)) == nil && p.has(wanted)
	if pending == "" {
		return h, nil
	}
	last := int64(0)
	for _, e := range p.entries {
		if e.Height == last || fresh[e.Height] || !slices.Contains(e.Jobs, pending) {
			continue
		}
		last = e.Height
		rows, err := p.reread(ctx, get, height, last)
		if err != nil {
			if err == errChanged {
				reader.doubt(err)
			}
			return h, err
		}
		for _, r := range rows {
			if slices.Contains(r.workloadJobs(address), pending) {
				h.Receipts = append(h.Receipts, r)
			}
		}
	}
	h.Receipts = append(h.Receipts, found...)
	return h, h.pendingCost(address, pending)
}

// discard tells the operator how to give up the saved total, when there is one.
func (reader *Reader) discard(when string) string {
	if reader.path == "" {
		return ""
	}
	return fmt.Sprintf("; %s, stop this service, remove %s and start it again", when, reader.path)
}

func (reader *Reader) restart(address, network string) {
	reader.prefix = historyPrefix{address: address, network: network, days: map[string]int64{}, seen: map[[8]byte]bool{}}
	reader.saved, reader.unproven = 0, false
	reader.lineage++
}

// doubt drops the running total. The file says so before another read, so a restart cannot use
// the old total again. The dropped total stays as a floor for the complete read that follows.
func (reader *Reader) doubt(cause error) {
	p := &reader.prefix
	total := p.totalAt(p.height) // Without the receipts of a block still being added.
	if reader.floor == nil && total > 0 {
		reader.floor = &provenTotal{Height: p.height, Total: total}
	}
	if reader.floor != nil {
		reader.floor.Retry = time.Time{}
	}
	reader.logf("signer total %d udndr at block %d is in doubt: %v; the whole history is read again", total, p.height, cause)
	key, head, seen, checked := p.key, p.history.Head, p.history.Time, p.checked
	reader.restart(p.address, p.network)
	p.key, p.history.Head, p.history.Time, p.checked = key, head, seen, checked
	reader.unsaid = reader.path != ""
	if reader.unsaid {
		_ = reader.save() // On an error the next read tries again before anything else.
	}
}

// lastBlock is the block of the last receipt added, or zero.
func (p *historyPrefix) lastBlock() int64 {
	if len(p.entries) == 0 {
		return 0
	}
	return p.entries[len(p.entries)-1].Height
}

func (p *historyPrefix) has(hash digest) bool {
	return p.seen[hash.end()] && slices.ContainsFunc(p.entries, func(e entry) bool { return e.Hash == hash })
}

func (p *historyPrefix) totalAt(height int64) (total int64) {
	for _, e := range p.entries {
		if e.Height <= height {
			total += e.Debit
		}
	}
	return total
}

// search returns the signer's receipts in some blocks, in signer order, and how many the index holds.
func search(ctx context.Context, get ReadJSON, address, blocks string, head int64, expected func(total uint64) bool) ([]Receipt, uint64, error) {
	// The transaction service searches the Comet index independently of the gRPC context.
	query := url.Values{"query": {fmt.Sprintf("coin_spent.spender='%s' AND %s", address, blocks)}, "order_by": {"ORDER_BY_ASC"}, "limit": {strconv.Itoa(indexRows)}, "page": {"1"}}
	var data struct {
		Total    *string
		Receipts *[]Receipt `json:"tx_responses"`
	}
	if err := get(ctx, "/cosmos/tx/v1beta1/txs?"+query.Encode(), head, &data); err != nil {
		return nil, 0, err
	}
	if data.Total == nil || data.Receipts == nil {
		return nil, 0, errIncomplete
	}
	total, err := strconv.ParseUint(*data.Total, 10, 64)
	if err != nil || !expected(total) {
		return nil, 0, errIncomplete
	}
	if uint64(len(*data.Receipts)) != min(total, indexRows) {
		return nil, 0, errMissing
	}
	return *data.Receipts, total, nil
}

// searchRange covers the blocks after low, up to high.
func searchRange(ctx context.Context, get ReadJSON, address string, low, high, head int64, expected func(total uint64) bool) ([]Receipt, uint64, error) {
	return search(ctx, get, address, fmt.Sprintf("tx.height >= %d AND tx.height <= %d", low+1, high), head, expected)
}

// searchBlocks asks for each block after low, up to high, by itself.
func searchBlocks(ctx context.Context, get ReadJSON, address string, low, high, head int64) ([]Receipt, error) {
	var rows []Receipt
	for block := low + 1; block <= high; block++ {
		found, total, err := search(ctx, get, address, fmt.Sprintf("tx.height = %d", block), head, func(uint64) bool { return true })
		if err != nil {
			return nil, err
		}
		if total > indexRows {
			return nil, errors.New("too many workload receipts in one block")
		}
		for _, r := range found {
			if at, err := r.Height.Int64(); err != nil || at != block {
				return nil, errIncomplete
			}
		}
		rows = append(rows, found...)
	}
	return rows, nil
}

// reread returns the receipts of one block already in the total, after comparing each with its entry.
func (p *historyPrefix) reread(ctx context.Context, get ReadJSON, head, block int64) ([]Receipt, error) {
	first := sort.Search(len(p.entries), func(i int) bool { return p.entries[i].Height >= block })
	last := sort.Search(len(p.entries), func(i int) bool { return p.entries[i].Height > block })
	same := func(rows []Receipt) bool {
		if len(rows) != last-first {
			return false
		}
		for i, r := range rows {
			if e, err := newEntry(r, p.address, p.key, first+i); err != nil || !reflect.DeepEqual(e, p.entries[first+i]) {
				return false
			}
		}
		return true
	}
	for retried := false; ; retried = true {
		rows, err := searchBlocks(ctx, get, p.address, block-1, block, head)
		if err != nil {
			return nil, err
		}
		if same(rows) {
			return rows, nil
		}
		if retried {
			return nil, errChanged
		}
		if err := waitHistoryRetry(ctx); err != nil {
			return nil, err
		}
	}
}

// newEntry checks one receipt of the signer at its place in the sequence.
func newEntry(r Receipt, address string, key signingKey, sequence int) (entry, error) {
	e := entry{Day: r.Time.UTC().Format(time.DateOnly), Jobs: r.workloadJobs(address)}
	if r.Time.IsZero() || e.Hash.UnmarshalText([]byte(r.Hash)) != nil {
		return e, errors.New("invalid workload receipt")
	}
	signers := r.Tx.Auth.Signers
	if len(signers) != 1 || key.Type != "/cosmos.crypto.secp256k1.PubKey" || key.Key == "" ||
		signers[0].Public != key || signers[0].Sequence != strconv.Itoa(sequence) {
		return e, errSequence
	}
	var err error
	if e.Height, err = r.Height.Int64(); err != nil || e.Height < 1 {
		return e, errors.New("receipt outside account snapshot")
	}
	if e.Debit, err = r.Debit(address); err != nil {
		return e, errors.New("invalid indexed workload debit")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return e, err
	}
	e.Print = sha256.Sum256(raw)
	if r.Code == nil || *r.Code != 0 {
		return e, nil
	}
	messages := r.Tx.Body.Messages
	if len(messages) == 1 && messages[0].Type == "/dendra.jobs.v1.MsgOpenJob" && messages[0].Creator == address {
		var fee json.Number
		if err := json.Unmarshal(messages[0].Fee, &fee); err != nil {
			return e, err
		}
		if e.Fee, err = fee.Int64(); err != nil || e.Fee < 1 || e.Fee > e.Debit {
			return e, errors.New("opening escrow exceeds its indexed debit")
		}
		if len(e.Jobs) != 1 {
			return e, errors.New("indexed opening without a job")
		}
	}
	for _, m := range messages {
		if m.Type == "/dendra.jobs.v1.MsgSettleSemantic" && m.Creator == address && m.JobID != "" {
			e.Settled = append(e.Settled, m.JobID)
		}
	}
	return e, nil
}

func (h *History) recordOpening(id string, o Opening) error {
	if _, exists := h.OpenFees[id]; exists {
		return errors.New("duplicate indexed opening")
	}
	if h.OpenFees == nil {
		h.OpenFees, h.Openings = map[string]int64{}, map[string]Opening{}
	}
	h.OpenFees[id], h.Openings[id] = o.Fee, o
	h.allOpenings = append(h.allOpenings, jobOpening{id, o})
	return nil
}

// add puts the next receipt in the total. On an error the prefix is only good to drop.
func (p *historyPrefix) add(e entry) error {
	if p.has(e.Hash) {
		return errors.New("invalid workload receipt")
	}
	if e.Debit < 1 || e.Debit > math.MaxInt64-p.total {
		return errors.New("invalid indexed workload debit")
	}
	if e.Fee > 0 {
		o := Opening{Hash: fmt.Sprintf("%X", e.Hash), Day: e.Day, Fee: e.Fee, Debit: e.Debit, Height: e.Height}
		if err := p.history.recordOpening(e.Jobs[0], o); err != nil {
			return err
		}
	}
	for _, id := range e.Settled {
		delete(p.history.Openings, id)
	}
	p.seen[e.Hash.end()] = true
	p.total += e.Debit
	p.days[e.Day] += e.Debit
	p.entries = append(p.entries, e)
	return nil
}

func isWorkloadMessage(kind string) bool {
	return kind == "/dendra.jobs.v1.MsgOpenJob" || kind == "/dendra.jobs.v1.MsgSettleSemantic" || kind == DeclareUnserved
}

// Declaration receipts affect cost and balance, independently of settlement evidence.
func (r Receipt) IsDeclaration() bool {
	return len(r.Tx.Body.Messages) == 1 && r.Tx.Body.Messages[0].Type == DeclareUnserved
}

// Declared reports a successful declaration in the selected job's signer history.
func (h History) Declared() bool {
	return slices.ContainsFunc(h.Receipts, func(r Receipt) bool {
		return r.IsDeclaration() && r.Code != nil && *r.Code == 0
	})
}

func (r Receipt) workloadJobs(address string) []string {
	var ids []string
	for _, m := range r.Tx.Body.Messages {
		if m.Creator == address && m.JobID != "" && isWorkloadMessage(m.Type) && !slices.Contains(ids, m.JobID) {
			ids = append(ids, m.JobID)
		}
	}
	return ids
}

func (h *History) pendingCost(address, pending string) error {
	var openedAt int64
	for _, r := range h.Receipts {
		for _, m := range r.Tx.Body.Messages {
			if m.JobID != pending || m.Creator != address || !isWorkloadMessage(m.Type) {
				continue
			}
			if r.Code == nil {
				return errors.New("missing transaction result code")
			}
			n, err := r.Debit(address)
			if err != nil {
				return err
			}
			h.Cost += n
			receiptHeight, _ := r.Height.Int64()
			if m.Type == "/dendra.jobs.v1.MsgOpenJob" {
				if openedAt != 0 || h.FailedOpen {
					return errors.New("multiple opening receipts for one workload ID")
				}
				h.FailedOpen = *r.Code != 0
				if !h.FailedOpen {
					openedAt = receiptHeight
				}
			} else if m.Type == "/dendra.jobs.v1.MsgSettleSemantic" && *r.Code == 0 {
				if openedAt == 0 || receiptHeight < openedAt {
					return errors.New("workload settlement without its indexed opening")
				}
				h.Settled = true
			}
			break
		}
	}
	return nil
}

// Poll a bounded rotating set of outstanding escrows on each admission. Always include
// the selected worker. The standalone funds check reads every outstanding opening.
func (h *History) refundChecks(known Refunds, pending string, cursor *string) []string {
	var ids []string
	for id, o := range h.Openings {
		if _, ok := known[o.Hash]; !ok && id != pending {
			ids = append(ids, id)
		}
	}
	const batch = 8
	if cursor != nil && len(ids) > batch {
		slices.Sort(ids)
		start := sort.Search(len(ids), func(i int) bool { return ids[i] > *cursor })
		window := make([]string, batch, batch+1)
		for i := range window {
			window[i] = ids[(start+i)%len(ids)]
		}
		*cursor = window[batch-1]
		ids = window
	}
	if o, ok := h.Openings[pending]; ok && known[o.Hash] == 0 {
		ids = append(ids, pending)
	}
	return ids
}

// A pinned refund marker and transfer are atomic in consensus. Missing evidence leaves
// the whole debit charged. The signer replays saved proofs before signing (get == nil).
func (h *History) InspectOpenings(ctx context.Context, get ReadJSON, address string, known Refunds, pending string, cursor *string) error {
	if get != nil {
		for _, id := range h.refundChecks(known, pending, cursor) {
			o := h.Openings[id]
			var row struct {
				Job struct {
					ID            string `json:"job_id"`
					Client, State string
					Fee           json.Number
				}
			}
			if err := get(ctx, "/dendra/jobs/v1/job/"+url.PathEscape(id), h.Head, &row); err != nil {
				continue
			}
			fee, err := row.Job.Fee.Int64()
			if err != nil || fee != o.Fee || row.Job.Client != address || row.Job.ID != id {
				continue
			}
			o.State = row.Job.State
			h.Openings[id] = o
			if strings.HasSuffix(o.State, "+expired+refunded") {
				known[o.Hash] = h.Head
			}
		}
	}
	h.Refunded, h.RefundedToday = 0, 0
	for _, o := range h.Openings {
		height, ok := known[o.Hash]
		if !ok {
			continue
		}
		if height < o.Height || height > h.Head {
			return errors.New("refund outside indexed history")
		}
		h.Refunded += o.Fee
		if o.Day == h.Time.UTC().Format(time.DateOnly) {
			h.RefundedToday += o.Fee
		}
	}
	h.expired, h.expiredToday = h.Refunded, h.RefundedToday
	return ctx.Err()
}

// BalanceAt reads the balance at the same height as the verified account sequence.
func BalanceAt(ctx context.Context, get ReadJSON, address string, height int64) (int64, error) {
	var res struct {
		Balance struct{ Denom, Amount string }
	}
	if err := get(ctx, "/cosmos/bank/v1beta1/balances/"+address+"/by_denom?denom=udndr", height, &res); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(res.Balance.Amount, 10, 64)
	if res.Balance.Denom != "udndr" || err != nil || n < 0 || strconv.FormatInt(n, 10) != res.Balance.Amount {
		return 0, errors.New("unreadable signer balance")
	}
	return n, nil
}
