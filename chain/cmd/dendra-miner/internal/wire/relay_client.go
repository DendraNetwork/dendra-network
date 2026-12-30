package wire

import (
	"net/http"
	"sync"
	"time"
)

// NewRelayHTTPClient reuses the relay connection across polls.
func NewRelayHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = tlsOnlyProxy
	t.ForceAttemptHTTP2 = true
	t.MaxIdleConnsPerHost = 1
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	return NetworkClient(0, t)
}

// Reuse the relay client until the default transport changes.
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
