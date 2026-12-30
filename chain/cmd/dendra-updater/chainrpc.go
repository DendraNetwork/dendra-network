package main

// What the chain answers, over its RPC: the height a governed upgrade plan was applied at
// (kit_update.sh::applied_height_via_rpc, the same answers: a positive height, 0 for never applied, ?
// for unread), and the chain's last height (the block half of the delay, schedule.go::delayElapsed).

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var rpcPlanRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,127}$`)

var rpcClient = &http.Client{Timeout: 10 * time.Second}

// rpcBase is the RPC as http(s), or "" for a form kit_update.sh does not read.
func rpcBase(rpc string) string {
	switch {
	case strings.HasPrefix(rpc, "tcp://"):
		return "http://" + strings.TrimPrefix(rpc, "tcp://")
	case strings.HasPrefix(rpc, "http://"), strings.HasPrefix(rpc, "https://"):
		return rpc
	}
	return ""
}

// rpcGet reads a bounded body; a status of 400 or more is a failure, as curl -f makes it.
func rpcGet(url string) ([]byte, error) {
	resp, err := rpcClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, errors.New(resp.Status)
	}
	return io.ReadAll(http.MaxBytesReader(nil, resp.Body, 1<<20))
}

// appliedHeight answers "?" (unread), "0" (never applied) or the height, in decimal.
func appliedHeight(rpc, plan string) string {
	base := rpcBase(rpc)
	if base == "" || !rpcPlanRE.MatchString(plan) {
		return "?"
	}
	// QueryAppliedPlanRequest{name}: field 1, a string shorter than 128 bytes, so its length is one byte.
	data := "0a" + strconv.FormatInt(int64(len(plan))|0x100, 16)[1:] + hex.EncodeToString([]byte(plan))
	body, err := rpcGet(base + "/abci_query?path=%22/cosmos.upgrade.v1beta1.Query/AppliedPlan%22&data=0x" + data)
	if err != nil {
		return "?"
	}
	var doc struct {
		Result struct {
			Response json.RawMessage `json:"response"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Result.Response) == 0 {
		return "?"
	}
	var r map[string]json.RawMessage
	if json.Unmarshal(doc.Result.Response, &r) != nil || r == nil {
		return "?"
	}
	if c, ok := r["code"]; ok && string(c) != "0" {
		return "?"
	}
	// r.get("value") or "": an absent or falsy value reads as empty, any other non-string is unread.
	var v string
	if raw, ok := r["value"]; ok {
		switch strings.TrimSpace(string(raw)) {
		case "null", "false", "0", "[]", "{}", `""`:
		default:
			if json.Unmarshal(raw, &v) != nil {
				return "?"
			}
		}
	}
	if strings.ContainsAny(v, "\r\n") {
		return "?"
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return "?"
	}
	if len(b) == 0 {
		return "0"
	}
	key, n := binary.Uvarint(b)
	if n <= 0 || key != 8 {
		return "?"
	}
	h, m := binary.Uvarint(b[n:])
	if m <= 0 || n+m != len(b) || h > math.MaxInt64 {
		return "?"
	}
	return strconv.FormatUint(h, 10)
}

// chainHeight is the last block height the RPC answers, or -1 when it is not read.
func chainHeight(rpc, network string) int64 {
	var chain string
	switch network {
	case "mainnet":
		chain = "dendra"
	case "testnet":
		chain = "dendra-testnet"
	default:
		return -1
	}
	base := rpcBase(rpc)
	if base == "" {
		return -1
	}
	body, err := rpcGet(base + "/status")
	if err != nil {
		return -1
	}
	var doc struct {
		Result struct {
			NodeInfo struct {
				Network string `json:"network"`
			} `json:"node_info"`
			SyncInfo struct {
				Height string `json:"latest_block_height"`
			} `json:"sync_info"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.Result.NodeInfo.Network != chain {
		return -1
	}
	n, err := strconv.ParseInt(doc.Result.SyncInfo.Height, 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}
