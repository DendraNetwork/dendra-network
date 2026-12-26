package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type refusalReason int

const (
	methodNotAllowed refusalReason = iota
	websocketClosed
	wrongHTTPMethod
	bodyTooLarge
	gateBusy
	invalidRPC
	searchUnbounded
	searchBusy
)

var refusalNames = [...]string{
	methodNotAllowed: "method_not_allowed",
	websocketClosed:  "websocket",
	wrongHTTPMethod:  "wrong_http_method",
	bodyTooLarge:     "body_too_large",
	gateBusy:         "busy",
	invalidRPC:       "invalid_rpc",
	searchUnbounded:  "search_unbounded",
	searchBusy:       "search_busy",
}

type methodStats struct {
	Requests     uint64  `json:"requests"`
	Forwards     uint64  `json:"forwards"`
	OK           uint64  `json:"2xx"`
	ClientErrors uint64  `json:"4xx"`
	ServerErrors uint64  `json:"5xx"`
	NodeFailures uint64  `json:"node_failures"`
	ClientGone   uint64  `json:"client_gone"`
	TotalMS      float64 `json:"total_ms"`
	MaxMS        float64 `json:"max_ms"`
	Bytes        uint64  `json:"bytes"`
}

type gateStats struct {
	since   time.Time
	mu      sync.Mutex
	methods map[string]*methodStats // keys and pointers are fixed at startup
	refused [len(refusalNames)]uint64
}

func newGateStats() *gateStats {
	stats := &gateStats{since: time.Now().UTC(), methods: make(map[string]*methodStats, len(allowed)+3)}
	for name := range allowed {
		stats.methods[name] = new(methodStats)
	}
	stats.methods["batch"] = new(methodStats)
	stats.methods["rest"] = new(methodStats)     // every call of the REST but the search
	stats.methods["rest_txs"] = new(methodStats) // the REST search
	return stats
}

func (s *gateStats) refuse(reason refusalReason) {
	s.mu.Lock()
	s.refused[reason]++
	s.mu.Unlock()
}

func (s *gateStats) finish(method *methodStats, elapsed time.Duration, status int, written int64, nodeFailure bool) {
	ms := float64(elapsed) / float64(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	method.Forwards++
	method.TotalMS += ms
	method.MaxMS = max(method.MaxMS, ms)
	method.Bytes += uint64(written)
	switch status / 100 {
	case 2:
		method.OK++
	case 4:
		method.ClientErrors++
	case 5:
		method.ServerErrors++
	case 0:
		method.ClientGone++
	}
	if nodeFailure {
		method.NodeFailures++
	}
}

func (g *gate) serveStats(w http.ResponseWriter) {
	s := g.stats
	methods := make(map[string]methodStats, len(s.methods))
	refused := make(map[string]uint64, len(refusalNames))
	s.mu.Lock()
	for name, counters := range s.methods {
		methods[name] = *counters
	}
	for i, name := range refusalNames {
		refused[name] = s.refused[i]
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Since     string                 `json:"since"`
		Methods   map[string]methodStats `json:"methods"`
		Refused   map[string]uint64      `json:"refused"`
		HeldBytes int64                  `json:"held_bytes"`
	}{s.since.Format(time.RFC3339), methods, refused, g.held.Load()})
}
