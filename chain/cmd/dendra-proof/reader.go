package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	jobsPath   = "/dendra/jobs/v1/"
	blocks     = "/cosmos/base/tendermint/v1beta1/blocks/"
	nodeStatus = "/cosmos/base/node/v1beta1/status"
	pageSize   = 500
	maxPages   = 2000 // a million jobs, at a few thousand a day
	maxRows    = pageSize * maxPages
	jobText    = 128 << 20
)

func obj(x any) object { o, _ := x.(object); return o }
func str(x any) string { s, _ := x.(string); return s }
func field(o object, names ...string) any {
	for _, k := range names {
		if x, ok := o[k]; ok {
			return x
		}
	}
	return nil
}
func rows(x any) ([]any, bool) { v, ok := x.([]any); return v, ok || x == nil }
func digits(v any) string {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = string(x)
	default:
		return ""
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return s
}
func number(v any) (int64, bool) {
	n, err := strconv.ParseInt(digits(v), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func positive(n int64) any {
	if n > 0 {
		return n
	}
	return nil
}
func decimal(n int64) string                          { return strconv.FormatInt(n, 10) }
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type reader struct {
	config
	client, events *http.Client
	limit          int64
}

func newReader(c config) *reader {
	transport := func() *http.Transport {
		return &http.Transport{MaxConnsPerHost: 8, MaxIdleConns: 8, IdleConnTimeout: 90 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	}
	tr := transport()
	if c.socket != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", c.socket)
		}
	}
	limit := int64(64 << 20)
	if c.mainnet {
		limit = 512 << 10
	}
	return &reader{c, &http.Client{Transport: transport(), CheckRedirect: noRedirect}, &http.Client{Transport: tr, CheckRedirect: noRedirect}, limit}
}

func decode(data []byte) object {
	// Limit the number of allocations a small but deeply nested answer can induce.
	if !utf8.Valid(data) || bytes.Count(data, []byte("{"))+bytes.Count(data, []byte("[")) > 80000 || bytes.Count(data, []byte(",")) > 300000 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var v object
	if d.Decode(&v) != nil || len(bytes.TrimSpace(data[d.InputOffset():])) != 0 {
		return nil
	}
	return v
}

type budgetKey struct{}

func withBudget(ctx context.Context, limit int64) context.Context {
	n := new(atomic.Int64)
	n.Store(limit)
	return context.WithValue(ctx, budgetKey{}, n)
}

func fetch(ctx context.Context, client *http.Client, target string, h, seconds, limit int64) (object, error) {
	if left, ok := ctx.Value(budgetKey{}).(*atomic.Int64); ok && left.Add(-1) < 0 {
		return nil, fmt.Errorf("request budget exhausted. Retry at the next refresh")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if h > 0 {
		req.Header.Set("x-cosmos-block-height", decimal(h))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode == 500 && h > 0 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if strings.Contains(str(decode(b)["message"]), "cannot query with height in the future") {
				return nil, errFuture
			}
		}
		return nil, fmt.Errorf("HTTPError: HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	if h > 0 {
		pins := append(resp.Header.Values("Grpc-Metadata-X-Cosmos-Block-Height"), resp.Header.Values("X-Cosmos-Block-Height")...)
		if len(pins) == 0 {
			return nil, fmt.Errorf("asked at height %d, the node answered at None", h)
		}
		for _, seen := range pins {
			if seen != decimal(h) {
				return nil, fmt.Errorf("asked at height %d, the node answered at '%s'", h, seen)
			}
		}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, fmt.Errorf("incomplete answer or more than %d bytes", limit)
	}
	doc := decode(b)
	if doc == nil {
		return nil, fmt.Errorf("HTTP 200 or not a JSON object")
	}
	return doc, nil
}

func (r *reader) restDoc(ctx context.Context, path string, h, timeout int64) object {
	d, _ := fetch(ctx, r.client, r.rest+path, h, timeout, r.limit)
	return d
}

func (r *reader) rpcDoc(ctx context.Context, path string, q url.Values, event bool) object {
	base, client, timeout, limit := r.eventRPC, r.client, int64(30), int64(4<<20)
	if event && r.socket != "" {
		base, client, timeout = "http://localhost", r.events, 5
	}
	if path == "/block_results" {
		limit = 32 << 20
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	doc, _ := fetch(ctx, client, base+path, 0, timeout, limit)
	if doc["error"] != nil {
		return nil
	}
	return obj(doc["result"])
}

func (r *reader) head(ctx context.Context, timeout int64) (int64, any, string, bool) {
	d, _ := fetch(ctx, r.client, r.rpc+"/status", 0, timeout, r.limit)
	res := obj(d["result"])
	sync := obj(field(res, "sync_info", "SyncInfo"))
	h, ok := number(sync["latest_block_height"])
	var epoch any
	ts := str(field(sync, "latest_block_time", "latestBlockTime"))
	if len(ts) >= 19 && strings.ContainsAny(ts[10:11], "Tt ") {
		if t, err := time.Parse("2006-01-02T15:04:05", ts[:10]+"T"+ts[11:19]); err == nil {
			epoch = t.Unix()
		}
	}
	return h, epoch, str(obj(field(res, "node_info", "NodeInfo"))["network"]), ok
}

func (s *service) jobsHead(ctx context.Context) (int64, string) {
	h, _, network, ok := s.reader.head(ctx, 60)
	if !ok {
		return 0, "refresh failed (ValueError)"
	}
	if !s.pinsMainnet() {
		if s.chainID != "" && !s.acceptsChain(network) {
			return 0, "RPC does not report the configured chain"
		}
		return h, ""
	}
	if !s.acceptsChain(network) || h <= 0 {
		return 0, "RPC does not report a mainnet block height"
	}
	applied := func() int64 { n, _ := number(s.reader.restDoc(ctx, nodeStatus, 0, 5)["height"]); return n }
	before := applied()
	latest := before
	deadline := time.Now().Add(15 * time.Second)
	for i := 0; i < 150 && before > 0 && latest == before && time.Now().Before(deadline); i++ {
		if !s.wait(ctx, 100*time.Millisecond) {
			return 0, "list-job unreadable or incomplete"
		}
		if a := applied(); a != 0 {
			latest = a
		}
	}
	if latest > 0 {
		if latest < h-1 {
			return 0, "the node that lists the jobs is behind the mainnet RPC"
		}
		h = latest
	}
	header := obj(obj(s.reader.restDoc(ctx, blocks+decimal(h), 0, 60)["block"])["header"])
	got, _, _, network, err := blockHeader(header)
	if err != nil {
		return 0, "REST mainnet block header unreadable"
	}
	if got != h || network != "dendra" {
		return 0, "REST block does not match the mainnet height and chain"
	}
	return h, ""
}

// Fold one page at a time. Never use a partial listing as a measured total.
func (r *reader) walk(ctx context.Context, kind string, h int64, visit func(object) bool) bool {
	timeout := int64(180)
	if kind == "miner" {
		timeout = 60
	}
	if r.mainnet {
		timeout = 5
	}
	seen := map[string]bool{}
	key := ""
	for range maxPages {
		path := jobsPath + kind + "?pagination.limit=500"
		if key != "" {
			path += "&pagination.key=" + url.QueryEscape(key)
		}
		d := r.restDoc(ctx, path, h, timeout)
		if d == nil {
			return false
		}
		alt := strings.ToUpper(kind[:1]) + kind[1:]
		if kind == "job" {
			for k := range d {
				if k != kind && k != alt && k != "pagination" {
					return false
				}
			}
		}
		list, ok := rows(field(d, kind, alt))
		if !ok || len(list) > pageSize {
			return false
		}
		for _, row := range list {
			if obj(row) == nil || !visit(obj(row)) {
				return false
			}
		}
		pg := obj(d["pagination"])
		if pg == nil && (kind == "commit" || d["pagination"] != nil) {
			return false
		}
		next := field(pg, "next_key", "nextKey")
		key = str(next)
		if next != nil && key == "" && next != "" {
			return false
		}
		if key == "" {
			return true
		}
		if seen[key] || len(key) > 4096 {
			return false
		}
		seen[key] = true
	}
	return false
}
