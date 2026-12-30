package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/cosmos/cosmos-sdk/types/query"
)

// runCLI already owns the miner lock. Exclude standalone presence proofs too,
// from before the chain reading until the last trial has finished.
func (m *miner) tuningWindow(ctx context.Context, idle func(context.Context, *chaincli.Chain) bool) (func(), bool) {
	unlock, err := lockMinerFile(m.dir, ".presence.lock")
	if err != nil {
		return func() {}, false
	}
	journal, err := m.journal()
	for _, entry := range journal {
		if obj(entry)["refused"] != true {
			return unlock, false
		}
	}
	if err != nil || m.drain() {
		return unlock, false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c := &chaincli.Chain{ID: m.id, Node: m.chain.Node, ChainID: m.chain.ChainID}
	ready := make(chan bool, 1)
	go func() { ready <- idle(ctx, c) }()
	select {
	case ok := <-ready:
		return unlock, ok && ctx.Err() == nil
	case <-ctx.Done():
		return unlock, false
	}
}

// Jobs opened in the next block freeze their pool at this height. Older jobs can
// still be drawn against an earlier pool, even after the last proof expires.
func outsideDraw(state, id string, height uint64, read func(string, []byte) []byte) bool {
	if height == 0 || id == "" {
		return false
	}
	if state == identity.RegistryAbsent {
		return true
	}
	if state != identity.RegistryPresent {
		return false
	}
	number := func(prefix []byte, name string) uint64 {
		b := read("/store/jobs/key", []byte(string(prefix)+name))
		if len(b) != 8 {
			return 0
		}
		return binary.BigEndian.Uint64(b)
	}
	var challenge jobs.QueryGetAvailChallengeResponse
	if challenge.Unmarshal(read("/dendra.jobs.v1.Query/GetAvailChallenge", nil)) != nil || challenge.AvailEpochBlocks == 0 {
		return false
	}
	span := challenge.AvailEpochBlocks
	last := number(jobs.MinerLastPresentEpochKey.Bytes(), id)
	registered := number(jobs.MinerRegisteredHeightKey.Bytes(), id)
	// keeper.minerPresentAt includes the previous epoch and a new registration.
	absent := func(h uint64) bool {
		epoch := h / span
		return last > 0 && registered > 0 && epoch > 1 && max(last, registered/span) < epoch-1
	}
	if !absent(height) {
		return false
	}
	page := &query.PageRequest{Limit: 500}
	for range jobwalk.MaxPages {
		key, err := (&jobs.QueryAllJobRequest{Pagination: page}).Marshal()
		var rows jobs.QueryAllJobResponse
		if err != nil || rows.Unmarshal(read("/dendra.jobs.v1.Query/ListJob", key)) != nil || rows.Pagination == nil {
			return false
		}
		for _, j := range rows.Job {
			if j.JobId == "" || j.State == "" {
				return false
			}
			// job_live.go::jobIsLive also keeps paid disputes until resolution.
			if strings.Contains(j.State, "resolved") || (!strings.Contains(j.State, "disputed") && (strings.Contains(j.State, "paid") || strings.Contains(j.State, "settled") || strings.Contains(j.State, "refunded"))) {
				continue
			}
			freeze := number(jobs.JobPoolFreezeHeightKey.Bytes(), j.JobId)
			if freeze > height || !absent(freeze) || j.MinerId == id {
				return false
			}
		}
		page.Key = rows.Pagination.NextKey
		if len(page.Key) == 0 {
			return true
		}
	}
	return false
}

// Pin the store reads and every page to the same synced height. A missing
// response, including a disabled store query, defers the comparison.
func tuningIdle(ctx context.Context, c *chaincli.Chain) bool {
	h, err := c.LiveHeight()
	if err != nil || h <= 0 || ctx.Err() != nil {
		return false
	}
	state := identity.RegistryAt(c, c.ID, uint64(h)).State
	endpoint, err := url.Parse(c.Node)
	if err != nil || endpoint.Host == "" || ctx.Err() != nil {
		return false
	}
	if endpoint.Scheme == "tcp" {
		endpoint.Scheme = "http"
	}
	endpoint = endpoint.JoinPath("abci_query")
	height := strconv.FormatInt(h, 10)
	return outsideDraw(state, c.ID, uint64(h), func(path string, data []byte) []byte {
		if ctx.Err() != nil {
			return nil
		}
		q := url.Values{"path": {strconv.Quote(path)}, "height": {height}, "data": {"0x" + hex.EncodeToString(data)}}
		endpoint.RawQuery = q.Encode()
		b, code, err := wire.NetworkJSON("GET", endpoint.String(), nil, nil, 3*time.Second, 2<<20)
		if err != nil || code != 200 {
			return nil
		}
		return tuningValue(b, height, path, data)
	})
}

func tuningValue(b []byte, height, path string, data []byte) []byte {
	doc, err := wire.Parse(b)
	r := obj(obj(doc["result"])["response"])
	if err != nil || doc["error"] != nil || text(r["height"]) != height || r["code"] == nil || r["log"] != nil && r["log"] != "" {
		return nil
	}
	if n, ok := uintValue(r["code"]); !ok || n != 0 {
		return nil
	}
	if path == "/store/jobs/key" && text(r["key"]) != base64.StdEncoding.EncodeToString(data) {
		return nil
	}
	value, err := base64.StdEncoding.DecodeString(text(r["value"]))
	if err != nil {
		return nil
	}
	return value
}
