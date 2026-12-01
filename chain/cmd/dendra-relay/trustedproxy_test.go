package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The rate limit keys on the socket address; X-Forwarded-For is read from the one trusted proxy only
// (DENDRA_TRUSTED_PROXY, the front's address as the relay sees it), and only its last entry, the one the proxy
// appended. A header written by any other peer is ignored: it would let a client choose its own count.
func TestClientIPReadsForwardedFromTheTrustedProxyOnly(t *testing.T) {
	proxy := &relay{cfg: config{trustedProxy: net.ParseIP("192.0.2.10")}}
	none := &relay{cfg: config{}}
	for _, c := range []struct {
		name   string
		s      *relay
		remote string
		xff    []string
		want   string
	}{
		{"no proxy configured: the header is ignored", none, "203.0.113.7:4000", []string{"198.51.100.1"}, "203.0.113.7"},
		{"a peer that is not the proxy: the header is ignored", proxy, "203.0.113.7:4000", []string{"198.51.100.1"}, "203.0.113.7"},
		{"the proxy: the last entry", proxy, "192.0.2.10:4000", []string{"203.0.113.9, 198.51.100.1"}, "198.51.100.1"},
		{"the proxy, two header lines: the last entry of the last line", proxy, "192.0.2.10:4000", []string{"203.0.113.9", "198.51.100.2"}, "198.51.100.2"},
		{"the proxy, IPv6 client", proxy, "192.0.2.10:4000", []string{"2001:db8::5"}, "2001:db8::5"},
		{"the proxy without the header: the proxy's own address", proxy, "192.0.2.10:4000", nil, "192.0.2.10"},
		{"the proxy, a last entry that is not an address: the proxy's own address", proxy, "192.0.2.10:4000", []string{"198.51.100.1, x"}, "192.0.2.10"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/list", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := c.s.clientIP(r); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// One address or nothing: a range, a name or a typo refuses the start.
func TestTrustedProxyIsOneAddress(t *testing.T) {
	if cfg := loadConfig(mapGetter{}.Get, "."); cfg.trustedProxy != nil || strings.Contains(cfg.startErr, "DENDRA_TRUSTED_PROXY") {
		t.Fatalf("unset: %v %q", cfg.trustedProxy, cfg.startErr)
	}
	if cfg := loadConfig(mapGetter{"DENDRA_TRUSTED_PROXY": " 192.0.2.10 "}.Get, "."); !cfg.trustedProxy.Equal(net.ParseIP("192.0.2.10")) || strings.Contains(cfg.startErr, "DENDRA_TRUSTED_PROXY") {
		t.Fatalf("one address: %v %q", cfg.trustedProxy, cfg.startErr)
	}
	for _, raw := range []string{"192.0.2.0/24", "front", "192.0.2.10,192.0.2.11"} {
		cfg := loadConfig(mapGetter{"DENDRA_TRUSTED_PROXY": raw}.Get, ".")
		if cfg.startErrCode != 1 || !strings.Contains(cfg.startErr, "DENDRA_TRUSTED_PROXY") {
			t.Errorf("%q: start refused? %d %q", raw, cfg.startErrCode, cfg.startErr)
		}
	}
}

// Through the server: behind the trusted proxy two clients keep two counts; a client that writes the header itself,
// from a peer that is not the proxy, keeps one count however many addresses it writes.
func TestRateLimitBehindTheTrustedProxy(t *testing.T) {
	flood := func(trusted string, xff func(i int) string) int {
		_, srv := hardeningServer(t, func(c *config) {
			c.token, c.rateMax, c.rateWindow = "", 3, 100
			c.trustedProxy = net.ParseIP(trusted)
		})
		limited := 0
		for i := 0; i < 6; i++ {
			if code, _, _ := getBody(t, srv.URL, "list", map[string]string{"X-Forwarded-For": xff(i)}); code == http.StatusTooManyRequests {
				limited++
			}
		}
		return limited
	}
	two := func(i int) string { return []string{"198.51.100.1", "198.51.100.2"}[i%2] }
	if n := flood("127.0.0.1", two); n != 0 {
		t.Errorf("behind the trusted proxy, two clients of three requests each: %d limited, want 0", n)
	}
	if n := flood("", two); n != 3 {
		t.Errorf("no proxy trusted, a client writing two addresses: %d limited, want 3", n)
	}
	if n := flood("192.0.2.1", func(i int) string { return "198.51.100." + string(rune('1'+i)) }); n != 3 {
		t.Errorf("a peer that is not the proxy, six forged addresses: %d limited, want 3", n)
	}
}
