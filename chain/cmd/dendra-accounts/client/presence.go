package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
)

// onlineMiners lists the serving miners with a successful proof in the current or previous chain window, the
// window the chain's own draw reads (x/jobs/keeper/presence.go::minerPresentAt).
func (w *workload) onlineMiners(ctx context.Context, head int64, models []candidate) (map[string]bool, error) {
	var challenge struct {
		Blocks json.Number `json:"avail_epoch_blocks"`
	}
	if err := w.getAt(ctx, "/dendra/jobs/v1/avail_challenge", head, &challenge); err != nil {
		return nil, err
	}
	blocks, err := challenge.Blocks.Int64()
	if err != nil || blocks < 1 {
		return nil, errors.New("invalid availability window")
	}
	start := max(int64(0), head/blocks-1) * blocks
	const proof = "/dendra.jobs.v1.MsgProveAvailability"
	q := url.Values{"query": {fmt.Sprintf("message.action='%s' AND tx.height >= %d AND tx.height <= %d", proof, start, head)}, "limit": {"100"}, "order_by": {"ORDER_BY_ASC"}}
	registered := map[string]bool{}
	for _, model := range models {
		for _, id := range model.Miners {
			registered[id] = true
		}
	}
	miners := map[string]bool{}
	var seen int64
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var rows struct {
			Total    json.Number
			Receipts []struct {
				Height json.Number
				Code   *uint32
				Tx     struct {
					Body struct {
						Messages []struct {
							Type  string `json:"@type"`
							Miner string `json:"miner_id"`
						}
					}
				}
			} `json:"tx_responses"`
		}
		if err := w.getJSON(ctx, "/cosmos/tx/v1beta1/txs?"+q.Encode(), &rows); err != nil {
			return nil, err
		}
		total, err := rows.Total.Int64()
		seen += int64(len(rows.Receipts))
		if err != nil || total < seen || rows.Receipts == nil {
			return nil, errors.New("invalid availability count")
		}
		for _, r := range rows.Receipts {
			h, err := r.Height.Int64()
			if err != nil || h < start || h > head || r.Code == nil {
				return nil, errors.New("invalid availability receipt")
			}
			if *r.Code != 0 {
				continue
			}
			for _, m := range r.Tx.Body.Messages {
				if m.Type == proof {
					if m.Miner == "" {
						return nil, errors.New("missing miner in availability proof")
					}
					if registered[m.Miner] {
						miners[m.Miner] = true
					}
				}
			}
		}
		if seen == total {
			return miners, nil
		}
		if len(rows.Receipts) != 100 {
			return nil, errors.New("incomplete availability page")
		}
	}
}

// keepOnline counts distinct online miners for each class before affordability and retry checks.
func keepOnline(models []candidate, online map[string]bool) map[string]int {
	members := map[string]map[string]bool{}
	for i := range models {
		m := &models[i]
		m.Miners = slices.DeleteFunc(m.Miners, func(id string) bool { return !online[id] })
		if m.Reason != "" {
			continue
		}
		if len(m.Miners) == 0 {
			m.Reason = "no online miner"
			continue
		}
		if members[m.Class] == nil {
			members[m.Class] = map[string]bool{}
		}
		for _, id := range m.Miners {
			members[m.Class][id] = true
		}
	}
	weights := make(map[string]int, len(members))
	for class, miners := range members {
		weights[class] = len(miners)
	}
	return weights
}
