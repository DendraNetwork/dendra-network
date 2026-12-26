package wire

import (
	"net/http"
	"sync"
	"time"
)

// NewRelayHTTPClient keeps one connection across polls and checks idle HTTP/2 connections for a response. While the relay
// holds a list, another call opens a second connection: it closes after use, or each miner would keep two on the relay.
// The relay sets deadlines on individual requests.
func NewRelayHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = tlsOnlyProxy
	t.ForceAttemptHTTP2 = true
	t.MaxIdleConnsPerHost = 1
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	return NetworkClient(0, t)
}

// relayClients keeps one relay client for the process, built from http.DefaultTransport; a new default transport
// (a bench that routes every request through its own server, judge_split_test.go) builds a new client.
var relayClients struct {
	sync.Mutex
	base   http.RoundTripper
	client *http.Client
}

// RelayHTTPClient is the relay client of the process, kept between polls.
func RelayHTTPClient() *http.Client {
	relayClients.Lock()
	defer relayClients.Unlock()
	if relayClients.client == nil || relayClients.base != http.DefaultTransport {
		relayClients.base, relayClients.client = http.DefaultTransport, NewRelayHTTPClient()
	}
	return relayClients.client
}
