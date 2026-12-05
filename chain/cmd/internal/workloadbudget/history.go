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
	"regexp"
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
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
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

var hashPattern = regexp.MustCompile("^[A-Fa-f0-9]{64}$")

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
	Settled, FailedOpen      bool
	Receipts                 []Receipt
}

type ReadJSON func(context.Context, string, int64, any) error

// Reader keeps the totals and fingerprints of finalized index pages in memory.
// Each snapshot reads the pinned account, the live tail and the pages for its
// selected job. Receipt bodies live only for the duration of a read.
type Reader struct {
	mu     sync.Mutex
	prefix historyPrefix
}

type historyPrefix struct {
	address, network, day string
	key                   signingKey
	history               History
	seen                  map[string]bool
	jobPages              map[string][]int
	fingerprints          [][sha256.Size]byte
}

func Read(ctx context.Context, get ReadJSON, address, network, day, pending string) (History, error) {
	var reader Reader
	return reader.Read(ctx, get, address, network, day, pending)
}

func (reader *Reader) Read(ctx context.Context, get ReadJSON, address, network, day, pending string) (History, error) {
	return reader.ReadWithHash(ctx, get, address, network, day, pending, "")
}

func (reader *Reader) ReadWithHash(ctx context.Context, get ReadJSON, address, network, day, pending, hash string) (History, error) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	var h History
	var head struct {
		Block struct {
			Header struct {
				Time    time.Time
				Height  json.Number
				ChainID string `json:"chain_id"`
			}
		}
	}
	if err := get(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", 0, &head); err != nil {
		return h, err
	}
	if head.Block.Header.Time.IsZero() || head.Block.Header.Time.UTC().Format(time.DateOnly) != day {
		return h, errors.New("node and driver disagree on the current UTC day")
	}
	height, err := head.Block.Header.Height.Int64()
	if err != nil || height < 1 {
		return h, errors.New("unavailable block height for workload admission")
	}
	h.Head = height
	h.Time = head.Block.Header.Time
	if network != "" && head.Block.Header.ChainID != network {
		return h, errors.New("workload node and telemetry network differ")
	}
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
	p := &reader.prefix
	chain := head.Block.Header.ChainID
	key := account.Info.Public
	if p.seen == nil || p.address != address || p.network != chain || p.day != day || p.key != key {
		*p = historyPrefix{address: address, network: chain, day: day, key: key, seen: map[string]bool{}, jobPages: map[string][]int{}}
	}
	if height < p.history.Head || h.Time.Before(p.history.Time) || seq < uint64(len(p.seen)) {
		return h, errors.New("signer history precedes a verified page")
	}
	readPage := func(page int) ([]Receipt, error) {
		var data struct {
			Total    *string
			Receipts *[]Receipt `json:"tx_responses"`
		}
		// The transaction service searches the Comet index independently of the gRPC context.
		query := url.Values{"query": {fmt.Sprintf("coin_spent.spender='%s' AND tx.height <= %d", address, height)}, "order_by": {"ORDER_BY_ASC"}, "limit": {"50"}, "page": {strconv.Itoa(page)}}
		if err := get(ctx, "/cosmos/tx/v1beta1/txs?"+query.Encode(), height, &data); err != nil {
			return nil, err
		}
		if data.Total == nil || *data.Total != strconv.FormatUint(seq, 10) || data.Receipts == nil {
			return nil, errors.New("incomplete indexed workload history")
		}
		return *data.Receipts, nil
	}
	for page := 1 + len(p.fingerprints); ; page++ {
		rows, err := readPage(page)
		if err != nil {
			return h, err
		}
		remaining := seq - uint64(len(p.seen))
		if uint64(len(rows)) != min(remaining, 50) {
			return h, errors.New("missing workload receipts")
		}
		// Keep the last page live, including an exactly full last page.
		complete := remaining > 50
		h.Total, h.Today = p.history.Total, p.history.Today
		h.OpenFees, h.Openings = p.history.OpenFees, p.history.Openings
		if !complete {
			h.OpenFees, h.Openings = maps.Clone(h.OpenFees), maps.Clone(h.Openings)
		}
		seen := make(map[string]bool, len(rows))
		if err := p.addPage(&h, rows, seen, page, complete); err != nil {
			reader.prefix = historyPrefix{}
			return h, err
		}
		if !complete {
			hash = strings.ToUpper(hash)
			h.HashIndexed = seen[hash] || p.seen[hash]
			if pending != "" {
				collect := func(rows []Receipt) {
					for _, r := range rows {
						if slices.Contains(r.workloadJobs(address), pending) {
							h.Receipts = append(h.Receipts, r)
						}
					}
				}
				for _, number := range p.jobPages[pending] {
					indexed, err := readPage(number)
					if err != nil {
						return h, err
					}
					digest, err := pageDigest(indexed)
					if err != nil || digest != p.fingerprints[number-1] {
						reader.prefix = historyPrefix{}
						return h, errors.New("historical workload page changed")
					}
					collect(indexed)
				}
				collect(rows)
				if err := h.pendingCost(address, pending); err != nil {
					return h, err
				}
			}
			return h, nil
		}
		digest, err := pageDigest(rows)
		if err != nil {
			reader.prefix = historyPrefix{}
			return h, err
		}
		p.fingerprints = append(p.fingerprints, digest)
		maps.Copy(p.seen, seen)
		p.history = h
	}
}

func (p *historyPrefix) addPage(h *History, rows []Receipt, seen map[string]bool, page int, complete bool) error {
	for i, r := range rows {
		hash := strings.ToUpper(r.Hash)
		date := r.Time.UTC().Format(time.DateOnly)
		signers := r.Tx.Auth.Signers
		receiptHeight, err := r.Height.Int64()
		if !hashPattern.MatchString(hash) || p.seen[hash] || seen[hash] || r.Time.IsZero() || date > p.day {
			return errors.New("invalid workload receipt")
		}
		if len(signers) != 1 || p.key.Type != "/cosmos.crypto.secp256k1.PubKey" || p.key.Key == "" ||
			signers[0].Public != p.key || signers[0].Sequence != strconv.Itoa(len(p.seen)+i) {
			return errors.New("missing or mismatched workload signer sequence")
		}
		if err != nil || receiptHeight < 1 || receiptHeight > h.Head || r.Time.After(h.Time) {
			return errors.New("receipt outside account snapshot")
		}
		seen[hash] = true
		n, err := r.Debit(p.address)
		if err != nil || n > math.MaxInt64-h.Total {
			return errors.New("invalid indexed workload debit")
		}
		h.Total += n
		if date == p.day {
			h.Today += n
		}
		if err := h.recordOpening(r, p.address, n); err != nil {
			return err
		}
		if complete {
			for _, id := range r.workloadJobs(p.address) {
				pages := p.jobPages[id]
				if len(pages) == 0 || pages[len(pages)-1] != page {
					p.jobPages[id] = append(pages, page)
				}
			}
		}
		for _, m := range r.Tx.Body.Messages {
			if r.Code != nil && *r.Code == 0 && m.Type == "/dendra.jobs.v1.MsgSettleSemantic" && m.Creator == p.address {
				delete(h.Openings, m.JobID)
			}
		}
	}
	return nil
}

func pageDigest(rows []Receipt) ([sha256.Size]byte, error) {
	raw, err := json.Marshal(rows)
	return sha256.Sum256(raw), err
}

func isWorkloadMessage(kind string) bool {
	return kind == "/dendra.jobs.v1.MsgOpenJob" || kind == "/dendra.jobs.v1.MsgSettleSemantic" || kind == DeclareUnserved
}

// Declaration receipts affect cost and balance, independently of settlement evidence.
func (r Receipt) IsDeclaration() bool {
	return len(r.Tx.Body.Messages) == 1 && r.Tx.Body.Messages[0].Type == DeclareUnserved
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

func (h *History) recordOpening(r Receipt, address string, debit int64) error {
	if len(r.Tx.Body.Messages) != 1 || r.Code == nil || *r.Code != 0 {
		return nil
	}
	m := r.Tx.Body.Messages[0]
	if m.Type != "/dendra.jobs.v1.MsgOpenJob" || m.Creator != address {
		return nil
	}
	var fee json.Number
	if err := json.Unmarshal(m.Fee, &fee); err != nil {
		return err
	}
	escrow, err := fee.Int64()
	if err != nil || escrow < 1 || escrow > debit {
		return errors.New("opening escrow exceeds its indexed debit")
	}
	if _, exists := h.OpenFees[m.JobID]; exists {
		return errors.New("duplicate indexed opening")
	}
	height, err := r.Height.Int64()
	if err != nil || height < 1 || height > h.Head {
		return errors.New("invalid opening height")
	}
	if h.OpenFees == nil {
		h.OpenFees = map[string]int64{}
		h.Openings = map[string]Opening{}
	}
	h.OpenFees[m.JobID] = escrow
	h.Openings[m.JobID] = Opening{Hash: strings.ToUpper(r.Hash), Day: r.Time.UTC().Format(time.DateOnly), Fee: escrow, Debit: debit, Height: height}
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
