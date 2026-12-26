package workloadbudget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"
)

type AuditRefundProof struct {
	Height, Amount int64
}

type AuditRefunds map[string]AuditRefundProof

type AuditRefundReader struct {
	head  int64
	pages [2]int
	first int
}

func auditSocketClient(socket string, dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, "unix", socket)
		},
	}}
}

// Credit the actual transfer on the opening's budget day, as with expiry
// refunds. A snapshot can reuse saved evidence after the node prunes the block.
func (r *AuditRefundReader) Inspect(ctx context.Context, rpc ReadJSON, h *History, expired Refunds, known AuditRefunds) error {
	if rpc != nil && h.Network != "" && len(h.allOpenings) > 0 && h.Head > r.head {
		if socket := os.Getenv("DENDRA_WORKLOAD_AUDIT_SOCKET"); socket != "" {
			client := auditSocketClient(socket, (&net.Dialer{}).DialContext)
			defer client.CloseIdleConnections()
			rpc = func(ctx context.Context, path string, height int64, out any) error {
				return GetAt(ctx, client, "http://localhost", path, height, out)
			}
		}
		r.head = h.Head
		credited := make(map[int64]bool)
		for _, opening := range h.allOpenings {
			if proof, ok := known[opening.Hash]; ok && proof.Height >= opening.Height && proof.Height <= h.Head &&
				proof.Amount > 0 && proof.Amount <= min(opening.Fee, LifetimeLimit) {
				credited[proof.Height] = true
			}
		}
		kinds := [2]string{unwindEvent, clawbackEvent}
		for i := range kinds {
			index := (r.first + i) % len(kinds)
			if ctx.Err() == nil {
				r.pages[index] = readAuditPage(ctx, rpc, h, known, credited, kinds[index], max(1, r.pages[index]))
			}
		}
		r.first = 1 - r.first
	}
	day := h.Time.UTC().Format(time.DateOnly)
	total, today := h.expired, h.expiredToday
	for _, opening := range h.allOpenings {
		proof, ok := known[opening.Hash]
		if !ok || expired[opening.Hash] > 0 {
			continue
		}
		if proof.Height < opening.Height || proof.Height > h.Head || proof.Amount < 1 ||
			proof.Amount > min(opening.Fee, LifetimeLimit) || proof.Amount > h.Total-total {
			return errors.New("invalid audit refund proof")
		}
		total += proof.Amount
		if opening.Day == day {
			if proof.Amount > h.Today-today {
				return errors.New("audit refund exceeds the day's indexed debits")
			}
			today += proof.Amount
		}
	}
	h.Refunded, h.RefundedToday = total, today
	return nil
}

const (
	unwindEvent   = "audit_retention_unwound"
	clawbackEvent = "audit_clawback"
)

func readAuditPage(ctx context.Context, rpc ReadJSON, h *History, known AuditRefunds, credited map[int64]bool, kind string, page int) int {
	first := h.Head
	for _, opening := range h.allOpenings {
		first = min(first, opening.Height)
	}
	const pageSize = 5
	query := url.Values{
		"query":    {strconv.Quote(fmt.Sprintf("%s.job_id EXISTS AND block.height >= %d AND block.height <= %d", kind, first, h.Head))},
		"order_by": {`"asc"`},
		"page":     {strconv.Itoa(page)},
		"per_page": {strconv.Itoa(pageSize)},
	}
	var result struct {
		Result struct {
			Total  json.Number `json:"total_count"`
			Blocks []struct {
				Block struct {
					Header struct {
						Height json.Number
						Chain  string `json:"chain_id"`
					}
				}
			}
		}
	}
	if rpc(ctx, "/block_search?"+query.Encode(), 0, &result) != nil {
		return page
	}
	total, err := result.Result.Total.Int64()
	remaining := total - int64(page-1)*pageSize
	// Block search can omit an unavailable block from a page. Visit the rows
	// that were returned and keep paging so an early omission cannot hide the tail.
	if err != nil || remaining < 0 || int64(len(result.Result.Blocks)) > min(remaining, pageSize) {
		return 1
	}
	for _, block := range result.Result.Blocks {
		height, err := block.Block.Header.Height.Int64()
		if err == nil && height >= first && height <= h.Head && block.Block.Header.Chain == h.Network && !credited[height] {
			before := len(known)
			readAuditRefundBlock(ctx, rpc, h, height, known)
			if len(known) > before {
				// The block read checked both kinds of refund for all indexed openings.
				credited[height] = true
			}
		}
	}
	if remaining > pageSize {
		return page + 1
	}
	return 1
}

func readAuditRefundBlock(ctx context.Context, rpc ReadJSON, h *History, height int64, known AuditRefunds) {
	var block struct {
		Result struct {
			Height json.Number
			Events []bankEvent `json:"finalize_block_events"`
		}
	}
	if rpc(ctx, "/block_results?height="+strconv.FormatInt(height, 10), 0, &block) != nil {
		return
	}
	got, err := block.Result.Height.Int64()
	if err != nil || got != height {
		return
	}
	for _, event := range block.Result.Events {
		if event.Type != unwindEvent && event.Type != clawbackEvent {
			continue
		}
		var id, amount string
		var ids, amounts int
		for _, attr := range event.Attributes {
			switch attr.Key {
			case "job_id":
				id = attr.Value
				ids++
			case "refunded":
				amount = attr.Value
				amounts++
			}
		}
		at := slices.IndexFunc(h.allOpenings, func(o jobOpening) bool { return o.Job == id })
		if at < 0 {
			continue
		}
		opening := h.allOpenings[at]
		n, err := strconv.ParseInt(amount, 10, 64)
		if ids != 1 || amounts != 1 || opening.Height > height || err != nil ||
			n < 1 || n > min(opening.Fee, LifetimeLimit) || strconv.FormatInt(n, 10) != amount {
			continue
		}
		if _, seen := known[opening.Hash]; !seen {
			known[opening.Hash] = AuditRefundProof{Height: height, Amount: n}
		}
	}
}
