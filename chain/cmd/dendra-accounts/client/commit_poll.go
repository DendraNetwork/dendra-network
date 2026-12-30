package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const commitPollInterval = 5 * time.Second

func (w *workload) waitWorker(ctx context.Context, slot int, nextQuestion, blocks <-chan time.Time) error {
	var checked int64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-nextQuestion:
			return nil
		case <-blocks:
			s, err := loadWorker(filepath.Join(w.cfg.dataDir, "state.json"), slot)
			if err != nil || s.Active == nil || s.SettlementHold != "" {
				continue
			}
			j := s.Active
			head, jobs := w.recentCommits(ctx, time.Now())
			key := j.JobID
			if j.MinerID != "" {
				key += "__" + j.MinerID
			}
			if head <= checked {
				continue
			}
			checked = head
			// An empty search may precede indexing, or another worker may have
			// advanced the shared poll past this commit. Check the pinned store
			// once per new head before leaving the job until the next turn.
			if !jobs[key] && !w.commitAtPollHead(ctx, j.JobID, j.MinerID, head) {
				continue
			}
			if _, err := w.stepTurn(ctx, slot, true); err != nil {
				w.logf("worker %d settlement paused: %v", slot, err)
			}
		}
	}
}

func (w *workload) commitAtPollHead(ctx context.Context, job, miner string, head int64) bool {
	ctx, cancel := context.WithTimeout(ctx, commitPollInterval)
	defer cancel()
	if miner == "" {
		var err error
		miner, err = w.assignedPrimaryAt(ctx, job, head)
		if err != nil {
			return false
		}
	}
	key := job + "__" + miner
	first, ok := w.firstCommitAtOrAfter(ctx, key, head)
	return ok && first == key
}

// Workers share one poll. Only positive matches can save a pinned lookup.
func (w *workload) recentCommits(ctx context.Context, tick time.Time) (int64, map[string]bool) {
	w.commitMu.Lock()
	defer w.commitMu.Unlock()
	tick = tick.Truncate(commitPollInterval)
	if tick.Sub(w.commitPolledAt) < commitPollInterval {
		return w.commitHead, w.commitJobs
	}
	w.commitPolledAt = tick
	ctx, cancel := context.WithTimeout(ctx, commitPollInterval)
	defer cancel()
	var block struct {
		Block struct {
			Header struct {
				Height json.Number
				Chain  string `json:"chain_id"`
			}
		}
	}
	if err := w.getJSON(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", &block); err != nil {
		return w.commitHead, w.commitJobs
	}
	head, err := block.Block.Header.Height.Int64()
	if err != nil || head < 1 || block.Block.Header.Chain != w.cfg.network || head <= w.commitHead {
		return w.commitHead, w.commitJobs
	}
	const window = 3
	previous := w.commitHead
	w.commitHead, w.commitJobs = head, nil
	if previous > 0 && head-previous > window {
		return head, nil
	}
	const action = "/dendra.jobs.v1.MsgCreateCommit"
	query := url.Values{"limit": {"100"}}
	jobs := make(map[string]bool)
	for height := max(previous+1, head-window+1); ; height++ {
		query.Set("query", fmt.Sprintf("message.action='%s' AND tx.height = %d", action, height))
		var result struct {
			Total    json.Number
			Receipts []receipt `json:"tx_responses"`
		}
		if err := w.getJSON(ctx, "/cosmos/tx/v1beta1/txs?"+query.Encode(), &result); err != nil {
			return head, nil
		}
		total, err := result.Total.Int64()
		if err != nil || result.Receipts == nil || total != int64(len(result.Receipts)) {
			return head, nil
		}
		for _, row := range result.Receipts {
			at, err := row.Height.Int64()
			if err != nil || at != height || row.Code == nil || *row.Code != 0 {
				continue
			}
			for _, m := range row.Tx.Body.Messages {
				id, miner, _ := strings.Cut(m.JobID, "__")
				if m.Type == action && miner != "" && !strings.Contains(miner, "__") {
					jobs[id], jobs[m.JobID] = true, true
				}
			}
		}
		if height == head {
			break
		}
	}
	w.commitJobs = jobs
	return head, jobs
}
