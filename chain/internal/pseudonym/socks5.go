package pseudonym

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// A SOCKS5 client (RFC 1928, with the user and password sub-negotiation of RFC 1929), written with
// the standard library. Its use is to keep the gateway and the relay from learning the address of
// the device: the device connects to a local proxy (Tor listens on 127.0.0.1:9050 by default), and
// the destination sees the proxy's exit.
//
// Two points are the reason it is not a plain dialer.
//
//   - The name of the destination is sent to the proxy as a name (address type 3), never resolved
//     on the device. A device that resolves the gateway's name itself leaks, to its own resolver,
//     which service it talks to ("socks5h" in curl's terms).
//   - With Tor, a different user name per job puts each job on its own circuit (Tor's
//     IsolateSOCKSAuth, on by default for the SOCKS5 port): two jobs of one device then do not share
//     an exit, and the gateway cannot tell from the address that they came from one place. The
//     password is not secret and is sent as a fixed byte.

const (
	socksVersion       = 5
	socksCmdConnect    = 1
	socksAuthNone      = 0
	socksAuthUserPass  = 2
	socksAuthNoMatch   = 0xFF
	socksAtypIPv4      = 1
	socksAtypDomain    = 3
	socksAtypIPv6      = 4
	socksDefaultHandsh = 30 * time.Second
)

// ErrSocks is any failure of the exchange with the proxy; the text names the step and never the
// destination.
var ErrSocks = errors.New("pseudonym: socks5")

// socksReplies are the failure codes of RFC 1928, section 6.
var socksReplies = map[byte]string{
	1: "general failure", 2: "not allowed by the proxy's rules", 3: "network unreachable",
	4: "host unreachable", 5: "connection refused", 6: "TTL expired",
	7: "command not supported", 8: "address type not supported",
}

// SocksDialer connects through a SOCKS5 proxy.
type SocksDialer struct {
	// ProxyAddr is host:port of the proxy, for example 127.0.0.1:9050.
	ProxyAddr string
	// Isolation, when not empty, is sent as the user name: with Tor, a distinct value gets a
	// distinct circuit. Use one value per job (the job key's index is a fine one).
	Isolation string
	// Timeout bounds the whole handshake; zero means 30 seconds.
	Timeout time.Duration
	// Dial reaches the proxy; nil means a plain TCP dial. Tests set it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// DialContext opens a connection to addr (host:port) through the proxy. network must be tcp.
func (d *SocksDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("%w: network %q is not supported", ErrSocks, network)
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: bad destination address", ErrSocks)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("%w: bad destination port", ErrSocks)
	}
	if len(host) == 0 || len(host) > 255 {
		return nil, fmt.Errorf("%w: destination name must be 1 to 255 bytes", ErrSocks)
	}
	if len(d.Isolation) > 255 {
		return nil, fmt.Errorf("%w: isolation tag over 255 bytes", ErrSocks)
	}
	dial := d.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(ctx, "tcp", d.ProxyAddr)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot reach the proxy: %v", ErrSocks, err)
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = socksDefaultHandsh
	}
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	if err := d.handshake(conn, host, uint16(port)); err != nil {
		// The handshake error is the one to report; closing a connection that failed it adds nothing.
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (d *SocksDialer) handshake(c net.Conn, host string, port uint16) error {
	// The name and the tag each travel behind one length byte. DialContext refuses longer values; the
	// handshake holds them again, before it writes anything, so a length is never cut to its low byte.
	hostLen, tagLen := len(host), len(d.Isolation)
	if hostLen < 1 || hostLen > 255 || tagLen > 255 {
		return fmt.Errorf("%w: the destination name must be 1 to 255 bytes and the isolation tag at most 255 bytes", ErrSocks)
	}
	// Greeting: offer the user and password method only when an isolation tag is set, so a proxy
	// that does not know it is not asked to.
	if d.Isolation != "" {
		if _, err := c.Write([]byte{socksVersion, 2, socksAuthNone, socksAuthUserPass}); err != nil {
			return fmt.Errorf("%w: greeting: %v", ErrSocks, err)
		}
	} else if _, err := c.Write([]byte{socksVersion, 1, socksAuthNone}); err != nil {
		return fmt.Errorf("%w: greeting: %v", ErrSocks, err)
	}
	var choice [2]byte
	if _, err := io.ReadFull(c, choice[:]); err != nil {
		return fmt.Errorf("%w: greeting reply: %v", ErrSocks, err)
	}
	if choice[0] != socksVersion {
		return fmt.Errorf("%w: the peer is not a SOCKS5 proxy", ErrSocks)
	}
	switch choice[1] {
	case socksAuthNone:
	case socksAuthUserPass:
		if d.Isolation == "" {
			return fmt.Errorf("%w: the proxy chose an authentication that was not offered", ErrSocks)
		}
		// RFC 1929: version 1, user length, user, password length, password.
		msg := append([]byte{1, byte(tagLen)}, d.Isolation...)
		msg = append(msg, 1, 'x')
		if _, err := c.Write(msg); err != nil {
			return fmt.Errorf("%w: authentication: %v", ErrSocks, err)
		}
		var res [2]byte
		if _, err := io.ReadFull(c, res[:]); err != nil || res[0] != 1 || res[1] != 0 {
			return fmt.Errorf("%w: authentication refused", ErrSocks)
		}
	case socksAuthNoMatch:
		return fmt.Errorf("%w: the proxy accepts none of the offered methods", ErrSocks)
	default:
		return fmt.Errorf("%w: unexpected authentication method %d", ErrSocks, choice[1])
	}

	// Request: the connect command, the destination as a name (an IP literal as its own address type).
	req := []byte{socksVersion, socksCmdConnect, 0}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(append(req, socksAtypIPv4), v4...)
		} else {
			req = append(append(req, socksAtypIPv6), ip.To16()...)
		}
	} else {
		req = append(append(req, socksAtypDomain, byte(hostLen)), host...)
	}
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := c.Write(req); err != nil {
		return fmt.Errorf("%w: request: %v", ErrSocks, err)
	}
	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return fmt.Errorf("%w: reply: %v", ErrSocks, err)
	}
	if head[0] != socksVersion {
		return fmt.Errorf("%w: reply of another version", ErrSocks)
	}
	if head[1] != 0 {
		why, ok := socksReplies[head[1]]
		if !ok {
			why = "unknown failure " + strconv.Itoa(int(head[1]))
		}
		return fmt.Errorf("%w: the proxy refused: %s", ErrSocks, why)
	}
	// Skip the bound address, whatever its type.
	var skip int
	switch head[3] {
	case socksAtypIPv4:
		skip = 4
	case socksAtypIPv6:
		skip = 16
	case socksAtypDomain:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return fmt.Errorf("%w: reply: %v", ErrSocks, err)
		}
		skip = int(n[0])
	default:
		return fmt.Errorf("%w: reply with an unknown address type", ErrSocks)
	}
	if _, err := io.CopyN(io.Discard, c, int64(skip+2)); err != nil {
		return fmt.Errorf("%w: reply: %v", ErrSocks, err)
	}
	return nil
}

// ParseProxyURL reads the option a user writes: "socks5://127.0.0.1:9050" or "socks5h://..." (both
// mean the name is resolved by the proxy), or the shorthand "tor" for 127.0.0.1:9050. It returns
// the proxy's host:port. Any other scheme is refused: an HTTP proxy would see the destination and
// the plaintext of a non-TLS request, and a typo must not fall back to a direct connection.
func ParseProxyURL(s string) (string, error) {
	if s == "tor" {
		return "127.0.0.1:9050", nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Host == "" || u.Port() == "" {
		return "", fmt.Errorf("%w: proxy %q must be \"tor\" or socks5://host:port", ErrSocks, s)
	}
	return u.Host, nil
}

// NewHTTPClient returns an HTTP client whose every connection goes through the proxy. isolation is
// the circuit tag (see SocksDialer.Isolation); give one per job. No environment proxy is read and
// nothing falls back to a direct connection: a refused proxy is an error.
func NewHTTPClient(proxyAddr, isolation string, timeout time.Duration) *http.Client {
	d := &SocksDialer{ProxyAddr: proxyAddr, Isolation: isolation}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil, // never the environment's: that would bypass this one
			DialContext:           d.DialContext,
			DisableKeepAlives:     isolation != "", // a reused connection would carry two jobs on one circuit
			TLSHandshakeTimeout:   30 * time.Second,
			ResponseHeaderTimeout: timeout,
		},
	}
}
