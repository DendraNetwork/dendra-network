package wire

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// ErrClearRemote is the refusal of an unencrypted network address (http:// or tcp://) whose host is not local.
var ErrClearRemote = errors.New("plain transport to a host that is not local")

// LocalHost recognizes loopback and localhost. Private networks can still include other machines.
func LocalHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// CheckTransport allows cleartext network connections only on the local host.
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

// NetworkClient enforces transport checks for network addresses.
func NetworkClient(timeout time.Duration, base http.RoundTripper) *http.Client {
	if base == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = tlsOnlyProxy
		base = t
	}
	return &http.Client{Timeout: timeout, CheckRedirect: noRedirect, Transport: checked{base}}
}

// ErrDownloadProxy identifies a failure before a model request reaches its source.
var ErrDownloadProxy = errors.New("model source proxy connection failed. Check HTTPS_PROXY and NO_PROXY in the shell or Docker proxy settings for a reachable proxy")

// DownloadProxyStatusError reports the proxy's status without exposing its address or response text.
type DownloadProxyStatusError struct{ StatusCode int }

func (e DownloadProxyStatusError) Error() string {
	gesture := "check that the proxy can reach the model source"
	if e.StatusCode == http.StatusProxyAuthRequired {
		gesture = "check proxy authentication"
	}
	return fmt.Sprintf("model source proxy returned HTTP status %d. Expected HTTP status 200. Review HTTPS_PROXY and NO_PROXY in the shell or Docker proxy settings and %s", e.StatusCode, gesture)
}

func (DownloadProxyStatusError) Unwrap() error { return ErrDownloadProxy }

// NetworkDownloadClient leaves transfer deadlines to the request context.
func NetworkDownloadClient() *http.Client {
	dial := &net.Dialer{Timeout: 15 * time.Second}
	transport := &http.Transport{
		Proxy: tlsOnlyProxy, DialContext: dial.DialContext, TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2: true, DisableCompression: true, ResponseHeaderTimeout: 30 * time.Second,
		OnProxyConnectResponse: downloadProxyResponse,
	}
	return NetworkClient(0, downloadTransport{transport})
}

type downloadTransport struct{ base *http.Transport }
type downloadTunnelKey struct{}

func (t downloadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := t.base.Proxy(req)
	if err != nil {
		return nil, errors.Join(ErrDownloadProxy, err)
	}
	if proxy == nil {
		return t.base.RoundTrip(req)
	}
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { connected.Store(false) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	if proxy.Scheme == "socks5" || proxy.Scheme == "socks5h" {
		// SOCKS has no HTTP CONNECT response. TLS starts once its tunnel is ready.
		trace.TLSHandshakeStart = func() { connected.Store(true) }
	}
	ctx := context.WithValue(req.Context(), downloadTunnelKey{}, &connected)
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	resp, err := t.base.RoundTrip(req)
	if err != nil && req.Context().Err() == nil && !connected.Load() && !errors.Is(err, ErrDownloadProxy) {
		return nil, errors.Join(ErrDownloadProxy, err)
	}
	return resp, err
}

func downloadProxyResponse(ctx context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		return DownloadProxyStatusError{StatusCode: resp.StatusCode}
	}
	if connected, ok := ctx.Value(downloadTunnelKey{}).(*atomic.Bool); ok {
		connected.Store(true)
	}
	return nil
}

// Only encrypted connections may use the proxy selected by the environment.
func tlsOnlyProxy(r *http.Request) (*url.URL, error) {
	if !strings.EqualFold(r.URL.Scheme, "https") {
		return nil, nil
	}
	return http.ProxyFromEnvironment(r)
}
