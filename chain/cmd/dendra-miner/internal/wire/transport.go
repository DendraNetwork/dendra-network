package wire

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrClearRemote is the refusal of an unencrypted network address (http:// or tcp://) whose host is not local.
var ErrClearRemote = errors.New("plain transport to a host that is not local")

// LocalHost tells whether host names this machine: a loopback IP or localhost. A private address (192.168.x, 10.x,
// 172.16/12) is not local: a home Wi-Fi or a rented machine's network is a path, and whoever sits on it reads a clear
// request. No other name is local either, a one-label one included (security review C1): a name the compose of the
// mainnet kit does not declare goes to Docker's resolver, then to the host's DNS and its search domains, the home
// router included, which answers for any machine of the Wi-Fi that calls itself so. dendra-node, the testnet node
// kit's alias, is such a name for the mainnet kit, which declares no node service and joins no network that does
// (second review K1).
func LocalHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// CheckTransport is the transport rule of every network address the kit reads (G76, audit M2): the node, the
// relay, the capacity and hardware registries. https is accepted, its certificate verified by the system
// roots (no client of the kit skips the verification or replaces the roots); http and tcp are accepted only
// for a local host (LocalHost); anything else is refused. A refusal of an unencrypted address wraps ErrClearRemote. The
// engines and alert_url are not network addresses and are not held to it.
func CheckTransport(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%q is not a tcp, http or https address", raw)
	}
	return checkURL(u, raw)
}

// checkURL is CheckTransport on a parsed address, the fields a client dials: a request built by hand is judged on
// its URL's own scheme and host, not on the string they print.
func checkURL(u *url.URL, raw string) error {
	if u.Host == "" || u.User != nil || u.Opaque != "" {
		return fmt.Errorf("%q is not a tcp, http or https address", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http", "tcp":
		if LocalHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%w: %s://%s is read unencrypted; use https, or a loopback address or localhost",
			ErrClearRemote, u.Scheme, u.Host)
	}
	return fmt.Errorf("%q is not a tcp, http or https address", raw)
}

// noRedirect returns a redirect as its own answer, never followed: a relay or a registry behind https that
// answered 302 to a plain URL would otherwise carry the token and the signed headers off TLS.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// checked holds every request it carries to CheckTransport before base dials it.
type checked struct{ base http.RoundTripper }

func (c checked) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := checkURL(r.URL, r.URL.String()); err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	return c.base.RoundTrip(r)
}

// NetworkClient is the HTTP client of a network address: every request held to CheckTransport before it is
// dialled, no redirect followed, the whole exchange bounded by timeout. base nil is the default transport, with its
// proxy held to tlsOnlyProxy.
func NetworkClient(timeout time.Duration, base http.RoundTripper) *http.Client {
	if base == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = tlsOnlyProxy
		base = t
	}
	return &http.Client{Timeout: timeout, CheckRedirect: noRedirect, Transport: checked{base}}
}

// tlsOnlyProxy is the proxy of the environment (HTTP_PROXY, HTTPS_PROXY, NO_PROXY) for https only. A request in
// clear is local by the transport rule and never crosses a proxy: a proxy named by the environment, or by Docker's
// own proxies setting, would read it whole, the relay token included (security review C3). An https request may
// cross one: TLS runs end to end inside its `CONNECT`.
func tlsOnlyProxy(r *http.Request) (*url.URL, error) {
	if !strings.EqualFold(r.URL.Scheme, "https") {
		return nil, nil
	}
	return http.ProxyFromEnvironment(r)
}
