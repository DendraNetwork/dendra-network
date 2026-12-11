package pseudonym

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProxy is a SOCKS5 server written from RFC 1928 and 1929 for the bench. It records what the
// client sent, and splices each connect request to backend, whatever name was asked for.
type fakeProxy struct {
	ln      net.Listener
	backend string
	reply   byte // reply code to give to a connect request; 0 is success
	version byte // version byte of the greeting answer; 5 unless a test says otherwise
	silent  bool // read the greeting, then say nothing

	mu      sync.Mutex
	methods [][]byte
	users   []string
	atyps   []byte
	names   []string
	ports   []int
}

func newFakeProxy(t *testing.T, backend string) *fakeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProxy{ln: ln, backend: backend, version: 5}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *fakeProxy) addr() string { return p.ln.Addr().String() }

func (p *fakeProxy) serve(c net.Conn) {
	defer c.Close()
	var h [2]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return
	}
	methods := make([]byte, h[1])
	io.ReadFull(c, methods)
	p.mu.Lock()
	p.methods = append(p.methods, methods)
	p.mu.Unlock()
	if p.silent {
		time.Sleep(2 * time.Second)
		return
	}
	user := ""
	if len(methods) == 2 {
		c.Write([]byte{p.version, 2})
		var v [2]byte
		io.ReadFull(c, v[:])
		u := make([]byte, v[1])
		io.ReadFull(c, u)
		var pl [1]byte
		io.ReadFull(c, pl[:])
		io.CopyN(io.Discard, c, int64(pl[0]))
		user = string(u)
		c.Write([]byte{1, 0})
	} else {
		c.Write([]byte{p.version, 0})
	}
	var r [4]byte
	if _, err := io.ReadFull(c, r[:]); err != nil {
		return
	}
	name := ""
	switch r[3] {
	case 1:
		b := make([]byte, 4)
		io.ReadFull(c, b)
		name = net.IP(b).String()
	case 3:
		var n [1]byte
		io.ReadFull(c, n[:])
		b := make([]byte, n[0])
		io.ReadFull(c, b)
		name = string(b)
	case 4:
		b := make([]byte, 16)
		io.ReadFull(c, b)
		name = net.IP(b).String()
	}
	var pt [2]byte
	io.ReadFull(c, pt[:])
	p.mu.Lock()
	p.users = append(p.users, user)
	p.atyps = append(p.atyps, r[3])
	p.names = append(p.names, name)
	p.ports = append(p.ports, int(pt[0])<<8|int(pt[1]))
	p.mu.Unlock()
	if p.reply != 0 {
		c.Write([]byte{5, p.reply, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	up, err := net.Dial("tcp", p.backend)
	if err != nil {
		c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	c.Write([]byte{5, 0, 0, 3, 3, 'a', 'b', 'c', 0, 80}) // a domain-type bound address, to be skipped
	go io.Copy(up, c)
	io.Copy(c, up)
}

func backendServer(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		io.WriteString(w, "reached "+r.Host)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// The name goes to the proxy as a name. ".invalid" cannot be resolved by anyone: that the request
// succeeds proves the device did not resolve it.
func TestSocksSendsTheNameToTheProxyNotAnAddress(t *testing.T) {
	be, _ := backendServer(t)
	proxy := newFakeProxy(t, be.Listener.Addr().String())
	client := NewHTTPClient(proxy.addr(), "", 5*time.Second)
	resp, err := client.Get("http://gateway.dendra.invalid:8080/v1")
	if err != nil {
		t.Fatalf("through the proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(body), "reached gateway.dendra.invalid:8080") {
		t.Fatalf("body %q", body)
	}
	if len(proxy.names) != 1 || proxy.names[0] != "gateway.dendra.invalid" || proxy.atyps[0] != 3 || proxy.ports[0] != 8080 {
		t.Fatalf("the proxy saw names=%v atyps=%v ports=%v", proxy.names, proxy.atyps, proxy.ports)
	}
	if len(proxy.methods[0]) != 1 || proxy.methods[0][0] != 0 {
		t.Fatalf("without an isolation tag only no-auth is offered, got %v", proxy.methods[0])
	}
}

func TestSocksSendsAnIPLiteralAsAnAddress(t *testing.T) {
	be, _ := backendServer(t)
	proxy := newFakeProxy(t, be.Listener.Addr().String())
	d := &SocksDialer{ProxyAddr: proxy.addr()}
	for _, dest := range []string{"192.0.2.9:443", "[2001:db8::7]:443"} {
		conn, err := d.DialContext(context.Background(), "tcp", dest)
		if err != nil {
			t.Fatalf("%s: %v", dest, err)
		}
		conn.Close()
	}
	if proxy.atyps[0] != 1 || proxy.names[0] != "192.0.2.9" || proxy.atyps[1] != 4 || proxy.names[1] != "2001:db8::7" {
		t.Fatalf("atyps=%v names=%v", proxy.atyps, proxy.names)
	}
}

// One tag per job: with Tor each tag is its own circuit, so two jobs do not share an exit.
func TestSocksIsolationTagReachesTheProxyAndKeepsJobsOnSeparateConnections(t *testing.T) {
	be, _ := backendServer(t)
	proxy := newFakeProxy(t, be.Listener.Addr().String())
	for _, tag := range []string{"job-1", "job-2"} {
		client := NewHTTPClient(proxy.addr(), tag, 5*time.Second)
		for i := 0; i < 2; i++ { // two requests of one job
			resp, err := client.Get("http://gateway.dendra.invalid/")
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	if got := strings.Join(proxy.users, ","); got != "job-1,job-1,job-2,job-2" {
		t.Fatalf("users seen by the proxy: %s", got)
	}
}

func TestSocksProxyRefusalIsAnErrorWithTheReason(t *testing.T) {
	proxy := newFakeProxy(t, "127.0.0.1:1")
	proxy.reply = 5
	d := &SocksDialer{ProxyAddr: proxy.addr()}
	_, err := d.DialContext(context.Background(), "tcp", "gateway.dendra.invalid:80")
	if !errors.Is(err, ErrSocks) || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "gateway.dendra.invalid") {
		t.Fatalf("the error names the destination: %v", err)
	}
}

// A proxy that cannot be reached is a failure, never a direct connection: the target is live and
// must see no request.
func TestSocksNeverFallsBackToADirectConnection(t *testing.T) {
	be, hits := backendServer(t)
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()
	t.Setenv("HTTP_PROXY", "")
	client := NewHTTPClient(deadAddr, "", 2*time.Second)
	if _, err := client.Get(be.URL); err == nil {
		t.Fatal("the request succeeded with the proxy down")
	}
	if *hits != 0 {
		t.Fatalf("the target received %d direct requests", *hits)
	}
}

func TestSocksRefusesAPeerThatIsNotSocks5(t *testing.T) {
	proxy := newFakeProxy(t, "127.0.0.1:1")
	proxy.version = 4
	d := &SocksDialer{ProxyAddr: proxy.addr()}
	if _, err := d.DialContext(context.Background(), "tcp", "x.invalid:80"); !errors.Is(err, ErrSocks) {
		t.Fatalf("%v", err)
	}
}

func TestSocksHandshakeIsBounded(t *testing.T) {
	proxy := newFakeProxy(t, "127.0.0.1:1")
	proxy.silent = true
	d := &SocksDialer{ProxyAddr: proxy.addr(), Timeout: 200 * time.Millisecond}
	start := time.Now()
	if _, err := d.DialContext(context.Background(), "tcp", "x.invalid:80"); err == nil {
		t.Fatal("a silent proxy was waited for without end")
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestSocksRefusesBadDestinations(t *testing.T) {
	d := &SocksDialer{ProxyAddr: "127.0.0.1:1"}
	for _, dest := range []string{"nohostport", "x.invalid:0", "x.invalid:70000", "x.invalid:abc", ":80", strings.Repeat("a", 256) + ":80"} {
		if _, err := d.DialContext(context.Background(), "tcp", dest); !errors.Is(err, ErrSocks) {
			t.Errorf("%q: %v", dest, err)
		}
	}
	if _, err := d.DialContext(context.Background(), "udp", "x.invalid:80"); !errors.Is(err, ErrSocks) {
		t.Errorf("udp: %v", err)
	}
	long := &SocksDialer{ProxyAddr: "127.0.0.1:1", Isolation: strings.Repeat("t", 256)}
	if _, err := long.DialContext(context.Background(), "tcp", "x.invalid:80"); !errors.Is(err, ErrSocks) {
		t.Errorf("a 256-byte tag: %v", err)
	}
}

// The protocol carries the name and the tag behind one length byte each: the handshake refuses a longer value
// itself, before it writes anything, so a length is never cut to its low byte whoever calls it.
func TestSocksHandshakeRefusesLengthsOverOneByte(t *testing.T) {
	for _, c := range []struct {
		name, host, tag string
	}{
		{"a 256-byte name", strings.Repeat("a", 256), ""},
		{"an empty name", "", ""},
		{"a 256-byte tag", "x.invalid", strings.Repeat("t", 256)},
	} {
		local, remote := net.Pipe()
		_ = local.SetDeadline(time.Now().Add(200 * time.Millisecond))
		err := (&SocksDialer{Isolation: c.tag}).handshake(local, c.host, 80)
		_ = local.Close()
		_ = remote.Close()
		if !errors.Is(err, ErrSocks) || !strings.Contains(err.Error(), "255 bytes") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestParseProxyURL(t *testing.T) {
	for in, want := range map[string]string{
		"tor":                      "127.0.0.1:9050",
		"socks5://127.0.0.1:1080":  "127.0.0.1:1080",
		"socks5h://localhost:9150": "localhost:9150",
	} {
		if got, err := ParseProxyURL(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "http://127.0.0.1:8080", "socks4://x:1", "socks5://noport", "127.0.0.1:9050", "tor2"} {
		if _, err := ParseProxyURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The client never reads the environment's proxy variables: they would route a job around the
// SOCKS5 proxy the user chose.
func TestSocksClientIgnoresTheEnvironmentProxy(t *testing.T) {
	c := NewHTTPClient("127.0.0.1:9050", "job", time.Second)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil || tr.DialContext == nil {
		t.Fatalf("transport %#v", c.Transport)
	}
}
