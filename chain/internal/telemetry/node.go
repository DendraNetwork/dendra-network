package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type NodeReader struct {
	Scope                  Scope
	Local, Reference, REST string
	mu                     sync.Mutex
	height                 uint64
	changed                time.Time
}

type head struct {
	Node struct {
		Network, Version string
	} `json:"node_info"`
	Sync struct {
		Height   uint64    `json:"latest_block_height,string"`
		Time     time.Time `json:"latest_block_time"`
		Catching *bool     `json:"catching_up"`
	} `json:"sync_info"`
}

func rpcBase(raw string) string {
	return strings.TrimRight(strings.Replace(raw, "tcp://", "http://", 1), "/")
}

func ReadJSON(ctx context.Context, base, path string, out any) error {
	if base == "" {
		return errors.New("no endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rpcBase(base)+path, nil)
	if err != nil {
		return err
	}
	client := Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("measurement endpoint refused the request")
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(out)
}

func (n *NodeReader) head(ctx context.Context, base string) (head, time.Duration, bool) {
	var r struct {
		Result head `json:"result"`
	}
	start := time.Now()
	err := ReadJSON(ctx, base, "/status", &r)
	elapsed := time.Since(start)
	h := r.Result
	return h, elapsed, err == nil && h.Node.Network == n.Scope.Network && h.Sync.Height > 0 &&
		h.Sync.Catching != nil && !h.Sync.Time.IsZero()
}

func LocalNode(local, reference string) bool {
	u, err := url.Parse(rpcBase(local))
	return err == nil && u.Scheme == "http" && u.User == nil && u.RawQuery == "" &&
		(u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost") &&
		rpcBase(local) != rpcBase(reference)
}

func (n *NodeReader) Read(ctx context.Context, now time.Time) Payload {
	names := []string{"height", "catching_up", "head_age", "reference_height", "node_lag", "peer_in", "peer_out",
		"block_interval", "head_arrival_interval", "rpc_latency"}
	m := make([]Metric, len(names))
	for i, k := range names {
		m[i] = Unavailable(k)
	}
	m = append(m, Unavailable("p2p_reachable"), usageMetric("/run/dendra-observations/node-kib", "node_disk_used", now, 1024))
	set := func(i int, v float64) { m[i] = Measured(names[i], v) }
	h, elapsed, ok := n.head(ctx, n.Local)
	if !ok {
		return Payload{Metrics: m}
	}
	set(0, float64(h.Sync.Height))
	if h.Sync.Catching != nil && *h.Sync.Catching {
		set(1, 1)
	} else {
		set(1, 0)
	}
	if !h.Sync.Time.After(now.Add(ClockSkew)) {
		set(2, float64(max(0, now.Sub(h.Sync.Time).Milliseconds())))
	}
	set(9, float64(elapsed.Milliseconds()))
	if n.Reference != "" && rpcBase(n.Local) != rpcBase(n.Reference) {
		ref, _, ok := n.head(ctx, n.Reference)
		if ok {
			switch {
			case ref.Sync.Time.Before(now.Add(-2 * time.Minute)):
				m[3], m[4] = State(names[3], "stale"), State(names[4], "stale")
			case !*ref.Sync.Catching && !ref.Sync.Time.After(now.Add(ClockSkew)):
				set(3, float64(ref.Sync.Height))
				set(4, float64(ref.Sync.Height-min(h.Sync.Height, ref.Sync.Height)))
			}
		}
	}
	var peers struct {
		Result *struct {
			Listening *bool `json:"listening"`
			Peers     []struct {
				Out *bool `json:"is_outbound"`
			} `json:"peers"`
		} `json:"result"`
	}
	if ReadJSON(ctx, n.Local, "/net_info", &peers) == nil && peers.Result != nil && peers.Result.Peers != nil {
		in, out, known := 0, 0, true
		for _, p := range peers.Result.Peers {
			switch {
			case p.Out == nil:
				known = false
			case *p.Out:
				out++
			default:
				in++
			}
		}
		if known {
			if in > 0 {
				m[10] = Measured("p2p_reachable", 1)
			} else if peers.Result.Listening != nil && !*peers.Result.Listening {
				m[10] = Measured("p2p_reachable", 0)
			}
			set(5, float64(in))
			set(6, float64(out))
		}
	}
	if h.Sync.Height > 1 {
		var block struct {
			Result struct {
				Block struct {
					Header struct {
						Network string    `json:"chain_id"`
						Height  uint64    `json:"height,string"`
						Time    time.Time `json:"time"`
					} `json:"header"`
				} `json:"block"`
			} `json:"result"`
		}
		if ReadJSON(ctx, n.Local, "/block?height="+strconv.FormatUint(h.Sync.Height-1, 10), &block) == nil {
			b := block.Result.Block.Header
			if b.Network == n.Scope.Network && b.Height == h.Sync.Height-1 && !b.Time.IsZero() && !h.Sync.Time.Before(b.Time) {
				set(7, float64(h.Sync.Time.Sub(b.Time).Milliseconds()))
			}
		}
	}
	n.mu.Lock()
	if n.height != h.Sync.Height {
		if n.height > 0 && h.Sync.Height > n.height && now.After(n.changed) {
			set(8, float64(now.Sub(n.changed).Milliseconds())/float64(h.Sync.Height-n.height))
		}
		n.height, n.changed = h.Sync.Height, now
	}
	n.mu.Unlock()
	return Payload{Metrics: m}
}

func (n *NodeReader) Versions(ctx context.Context, h *Hardware) {
	status, _, local := n.head(ctx, n.Local)
	if local {
		h.Consensus = SafeLabel(status.Node.Version)
	}
	var v struct {
		Default struct{ Network string } `json:"default_node_info"`
		App     struct {
			Version, Commit string
			GitCommit       string `json:"git_commit"`
		} `json:"application_version"`
	}
	if ReadJSON(ctx, n.REST, "/cosmos/base/tendermint/v1beta1/node_info", &v) == nil && v.Default.Network == n.Scope.Network {
		h.Process = SafeLabel(v.App.Version)
		h.Commit = SafeLabel(v.App.GitCommit)
	}
	if h.Process == "" && local {
		var app struct {
			Result struct {
				Response struct{ Version string }
			}
		}
		if ReadJSON(ctx, n.Local, "/abci_info", &app) == nil {
			h.Process = SafeLabel(app.Result.Response.Version)
		}
	}
}

// RPCHealth measures latency only for a usable head on the configured network.
func RPCHealth(ctx context.Context, base, network string) []Metric {
	out := []Metric{Unavailable("rpc_latency")}
	start := time.Now()
	var r struct{ Result json.RawMessage }
	if ReadJSON(ctx, base, "/status", &r) != nil || len(r.Result) == 0 {
		return out
	}
	var h head
	switch {
	case string(r.Result) == "null":
		return append(out, Measured("rpc_null", 1))
	case json.Unmarshal(r.Result, &h) != nil || network == "" || h.Node.Network == "":
		return out
	case h.Node.Network != network:
		return append(out, Measured("rpc_wrong", 1))
	case h.Sync.Height == 0 || h.Sync.Catching == nil || h.Sync.Time.IsZero():
		return out
	case *h.Sync.Catching || time.Since(h.Sync.Time) > 2*time.Minute || h.Sync.Time.After(time.Now().Add(ClockSkew)):
		return append(out, Measured("rpc_stale", 1))
	}
	return []Metric{Measured("rpc_latency", float64(time.Since(start).Milliseconds()))}
}
