package main

import (
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"time"

	"cosmossdk.io/collections"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Keep the same margin and outer limit as dendra-gateway/job.go::waitAnswer.
const gatewayMaxWait = 600 * time.Second

// Read the escrow, opening block and policy at one height. OpenJob freezes the
// pool on the preceding block (pool_freeze.go::frozenPoolAnchor).
func (c *chain) payable(job string) (bool, bool) {
	if c.Node == "" || c.ChainID == "" {
		return false, false
	}
	head, err := c.latestHeight()
	if err != nil {
		return false, false
	}
	at := strconv.FormatInt(head, 10)
	doc, absent, err := c.judgeRead("get-job", job, "--height", at)
	if absent {
		return false, true
	}
	row := obj(doc["job"])
	if err != nil || text(firstField(row, "job_id", "jobId")) != job {
		return false, false
	}
	fee, ok := uintValue(row["fee"])
	if text(row["state"]) != "open" || !ok || fee == 0 || fee > math.MaxInt64 {
		return false, true
	}
	params, err := c.read("query", "jobs", "params", "--height", at, "--output", "json")
	blocks, ok := uintValue(firstField(obj(params["params"]), "job_early_expiry_blocks", "jobEarlyExpiryBlocks"))
	if err != nil || !ok {
		return false, false
	}
	key, err := collections.EncodeKeyWithPrefix(jobstypes.JobPoolFreezeHeightKey, collections.StringKey, job)
	if err != nil {
		return false, false
	}
	b, err := c.jobsValue(key, head, errors.New("job freeze height unavailable"))
	if err != nil || len(b) != 8 {
		return false, false
	}
	frozen := binary.BigEndian.Uint64(b)
	const margin = 2
	if frozen >= uint64(head) || blocks <= margin || blocks > math.MaxInt64-frozen-1 {
		return false, true
	}
	return uint64(head) < frozen+1+blocks-margin, true
}

// An unreadable chain cannot extend the original gateway wait. Limit blind
// deposits to three attempts including the first, even across a restart.
func (m *miner) retryWindow(job string, failure object, hard time.Time) (time.Time, time.Time) {
	now := time.Now()
	if !now.Before(hard) || hard.After(now.Add(gatewayMaxWait)) {
		return time.Time{}, time.Time{}
	}
	if next, ok := uintValue(failure["check_after"]); ok && next > uint64(now.Unix()) {
		return time.Time{}, time.Time{}
	}
	if open, known := m.chain.payable(job); known {
		if open {
			return hard, time.Time{}
		}
		return time.Time{}, hard
	}
	early := hard.Add(gatewayDefaultWait - gatewayMaxWait)
	attempts, ok := uintValue(failure["failures"])
	if now.Before(early) && (failure == nil || ok && attempts < 3) {
		return early, time.Time{}
	}
	return time.Time{}, now.Add(30 * time.Second)
}
