package searchdoor

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const bing, brave, duck = "www.bing.com", "search.brave.com", "html.duckduckgo.com"

// site stands for the internet: it keeps what each connection sends, and answers when told to.
type site struct {
	l      net.Listener
	mu     sync.Mutex
	got    []*bytes.Buffer
	closed int
	dialed []netip.AddrPort
	answer func(c net.Conn) // nil: reads until the end
}

func (s *site) serve() {
	for {
		c, err := s.l.Accept()
		if err != nil {
			return
		}
		b := &bytes.Buffer{}
		s.mu.Lock()
		s.got = append(s.got, b)
		s.mu.Unlock()
		go func() {
			defer c.Close()
			if s.answer != nil {
				s.answer(c)
				return
			}
			buf := make([]byte, 4096)
			for {
				n, err := c.Read(buf)
				s.mu.Lock()
				b.Write(buf[:n])
				if err != nil {
					s.closed++
				}
				s.mu.Unlock()
				if err != nil {
					return
				}
			}
		}()
	}
}

func (s *site) bytesOf(i int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.got) {
		return -1
	}
	return s.got[i].Len()
}

func (s *site) count() (dialed, closed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dialed), s.closed
}

type rig struct {
	*site
	door  *Door
	paths Paths
	names map[string]string // what the resolver says
	log   *bytes.Buffer
	logMu sync.Mutex
}

func (r *rig) Write(b []byte) (int, error) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	return r.log.Write(b)
}

func (r *rig) said() string {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	return r.log.String()
}

func newRig(t *testing.T, change func(*rig)) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "door")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{site: &site{l: l}, names: map[string]string{}, log: &bytes.Buffer{}}
	r.paths = Paths{Open: filepath.Join(dir, "open"), Lease: filepath.Join(dir, "lease"), Engines: filepath.Join(dir, "engines")}
	r.door = newDoor(r)
	r.door.desk = newDesk([]string{bing, brave, duck})
	r.door.near = func() ([]netip.Prefix, error) { return nil, nil }
	r.door.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		host, whole := strings.CutSuffix(host, ".")
		if !whole {
			return nil, errors.New("without its final dot, a name is also looked for in the domains of the home")
		}
		if a, ok := r.names[host]; ok {
			var out []netip.Addr
			for _, s := range strings.Fields(a) {
				out = append(out, netip.MustParseAddr(s))
			}
			return out, nil
		}
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	r.door.dial = func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
		r.mu.Lock()
		r.dialed = append(r.dialed, to)
		r.mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	}
	if change != nil {
		change(r)
	}
	go r.serve()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.door.run(ctx, r.paths) }()
	t.Cleanup(func() {
		stop()
		l.Close()
		if err := <-done; err != nil {
			t.Error("the door stopped:", err)
		}
	})
	for _, p := range []string{r.paths.Open, r.paths.Lease, r.paths.Engines} {
		wait(t, "a socket", func() bool { _, err := os.Stat(p); return err == nil })
	}
	return r
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("no %s within 5 s", what)
}

// ask sends one SOCKS5 request whole and returns the connection and the door's answer.
func ask(t *testing.T, socket, host string, port int) (net.Conn, byte) {
	t.Helper()
	return askRaw(t, socket, append(append([]byte{5, 1, 0, 3, byte(len(host))}, host...), byte(port>>8), byte(port)))
}

func askRaw(t *testing.T, socket string, request []byte) (net.Conn, byte) {
	t.Helper()
	var c net.Conn
	wait(t, "connection to the door", func() (ok bool) {
		var err error
		c, err = net.Dial("unix", socket)
		return err == nil
	})
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 10)
	if _, err := io.ReadFull(c, b[:2]); err != nil || b[1] != 0 {
		t.Fatalf("the door did not greet: %v %v", b[:2], err)
	}
	if _, err := c.Write(request); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatal("no answer to the request:", err)
	}
	return c, b[1]
}

func closed(c net.Conn) bool {
	_, err := io.Copy(io.Discard, c)
	return !errors.Is(err, os.ErrDeadlineExceeded)
}

// hello is a greeting of Go's own library, which carries no 0xfe0d.
func hello(t *testing.T, name string, protocols ...string) []byte {
	t.Helper()
	a, b := net.Pipe()
	go func() {
		_ = tls.Client(a, &tls.Config{ServerName: name, InsecureSkipVerify: true, NextProtos: protocols}).Handshake()
	}()
	defer a.Close()
	var all []byte
	for want := 9; len(all) < want; {
		buf := make([]byte, 32<<10)
		n, err := b.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, buf[:n]...)
		size := int(all[6])<<16 | int(all[7])<<8 | int(all[8]) + 4
		want = size + 5*((size+16383)/16384) // in records of 16 KiB at most
	}
	return all
}

// recorded is a greeting of a SearXNG image (2026.12.20-7338ddb46), sent to a stand-in with no network.
// The one for Wikipedia comes from the same library in the same image.
func recorded(t *testing.T, host string) []byte {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", "greetings", host+".hex"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func let(t *testing.T, r *rig, host string) (net.Conn, string) {
	t.Helper()
	c, err := net.Dial("unix", r.paths.Lease)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "LET "+host+"\n"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 3)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatal(err)
	}
	return c, strings.TrimSpace(string(b))
}

// finish closes the writing side of a lease and returns what the door says of it.
func finish(t *testing.T, c net.Conn) string {
	t.Helper()
	if err := c.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestARequestTheDoorRefuses(t *testing.T) {
	r := newRig(t, nil)
	raw4 := []byte{5, 1, 0, 1, 192, 168, 1, 1, 1, 187}
	raw6 := append(append([]byte{5, 1, 0, 4}, netip.MustParseAddr("fd00::1").AsSlice()...), 1, 187)
	for name, c := range map[string]struct {
		request []byte
		want    byte
	}{"a raw IPv4 address": {raw4, socksNoAddress}, "a raw IPv6 address": {raw6, socksNoAddress}, "BIND": {[]byte{5, 2, 0, 3, 1, 'a', 1, 187}, socksNoCommand}} {
		if conn, got := askRaw(t, r.paths.Open, c.request); got != c.want || !closed(conn) {
			t.Errorf("%s: answer %d, want %d, and closed", name, got, c.want)
		}
	}
	for _, c := range []struct {
		host string
		port int
	}{{"localhost", 443}, {"router.lan", 443}, {"192.168.1.1", 443}, {"evil.wikipedia.org", 443}, {"en.wikipedia.org.evil.dev", 443}, {"en.wikipedia.org.", 443},
		{".wikipedia.org", 443}, {"wikipedia.org", 443}, {"a b.wikipedia.org", 443}, {"en fr.wikipedia.org", 443}, {"", 443}, {"en.wikipedia.org", 80}, {"en.wikipedia.org", 8443}, {"en.wikipedia.org", 0}} {
		for _, socket := range []string{r.paths.Open, r.paths.Engines} {
			if conn, got := ask(t, socket, c.host, c.port); got != socksNotAllowed || !closed(conn) {
				t.Errorf("%q port %d: answer %d, want a refusal", c.host, c.port, got)
			}
		}
	}
	if n, _ := r.count(); n != 0 {
		t.Errorf("%d connections left the door", n)
	}
	if strings.Contains(r.said(), "evil") || strings.Contains(r.said(), "wikipedia") {
		t.Error("the door wrote a name it was asked for:", r.said())
	}
}

func TestEachCallerHasItsOwnList(t *testing.T) {
	r := newRig(t, nil)
	lease, said := let(t, r, bing)
	if said != "OK" {
		t.Fatal("the lease:", said)
	}
	defer lease.Close()
	if _, got := ask(t, r.paths.Open, bing, 443); got != socksNotAllowed {
		t.Error("the searcher reached an engine through its own socket:", got)
	}
	if _, got := ask(t, r.paths.Engines, "en.wikipedia.org", 443); got != socksNotAllowed {
		t.Error("the search tool reached an open source:", got)
	}
	if _, got := ask(t, r.paths.Open, "EN.Wikipedia.org", 443); got != socksOpen {
		t.Error("an open source in capitals:", got)
	}
	if _, got := ask(t, r.paths.Engines, bing, 443); got != socksOpen {
		t.Error("the engine of the lease:", got)
	}
}

func TestTheProductOpensThreeEngines(t *testing.T) {
	d := newDoor(io.Discard)
	for _, host := range []string{"search.brave.com", "www.bing.com", "html.duckduckgo.com"} {
		l := d.desk.let(host)
		if l == nil {
			t.Fatal(host, "cannot be opened")
		}
		d.desk.end(l)
	}
	for _, host := range []string{"", "bing.com", "duckduckgo.com", "lite.duckduckgo.com", "links.duckduckgo.com", "api.search.brave.com", "imgs.search.brave.com",
		"www.google.com", "www.startpage.com", "www.mojeek.com", "www.qwant.com", "en.wikipedia.org", "WWW.BING.COM", "www.bing.com."} {
		if d.desk.let(host) != nil {
			t.Error(host, "can be opened")
		}
	}
}

func TestAnAddressIsCheckedWhenConnecting(t *testing.T) {
	r := newRig(t, func(r *rig) {
		r.names = map[string]string{"en.wikipedia.org": "192.168.1.10", "fr.wikipedia.org": "10.0.0.1 ::ffff:127.0.0.1 fe80::1 fd00::2 64:ff9b::c0a8:101",
			"de.wikipedia.org": "192.168.1.10 2620:0:862:ed1a::1 93.184.216.34"}
	})
	for _, host := range []string{"en.wikipedia.org", "fr.wikipedia.org"} {
		if c, got := ask(t, r.paths.Open, host, 443); got != socksNotAllowed || !closed(c) {
			t.Errorf("%s leads into the home: answer %d", host, got)
		}
	}
	if n, _ := r.count(); n != 0 {
		t.Fatal("the door dialled a private address:", r.dialed)
	}
	if _, got := ask(t, r.paths.Open, "de.wikipedia.org", 443); got != socksOpen {
		t.Fatal("a name with a public address among others:", got)
	}
	if r.dialed[0] != netip.MustParseAddrPort("93.184.216.34:443") {
		t.Error("dialled", r.dialed)
	}
}

// On a rented machine the door shares the network of the host. Its neighbours can have public addresses.
func TestTheMachinesOwnNetworkIsClosed(t *testing.T) {
	var broken error
	r := newRig(t, func(r *rig) {
		r.names = map[string]string{"en.wikipedia.org": "2a02:1234:5678:1::10", "fr.wikipedia.org": "185.15.58.77", "de.wikipedia.org": "185.15.58.77 185.15.59.224", "it.wikipedia.org": "::ffff:185.15.58.78"}
		r.door.near = func() ([]netip.Prefix, error) {
			return prefixes("127.0.0.0/8", "185.15.58.64/26", "2a02:1234:5678:1::/64"), broken
		}
	})
	for _, host := range []string{"en.wikipedia.org", "fr.wikipedia.org", "it.wikipedia.org"} {
		if _, got := ask(t, r.paths.Open, host, 443); got != socksNotAllowed {
			t.Errorf("%s leads to a neighbour: answer %d", host, got)
		}
	}
	if _, got := ask(t, r.paths.Open, "de.wikipedia.org", 443); got != socksOpen || len(r.dialed) != 1 || r.dialed[0].Addr().String() != "185.15.59.224" {
		t.Error("answer", got, "dialled", r.dialed)
	}
	broken = errors.New("no list of the network cards")
	if _, got := ask(t, r.paths.Open, "de.wikipedia.org", 443); got == socksOpen {
		t.Error("the machine's networks are not known, and the door opens")
	}
	own, err := near()
	if err != nil || !slices.Contains(own, netip.MustParsePrefix("127.0.0.0/8")) {
		t.Error("the networks of this machine:", own, err)
	}
}

func TestASilentAddressLeavesTimeForTheNext(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(r *rig) {
		r.names = map[string]string{"en.wikipedia.org": "93.184.216.34 93.184.216.35"}
		dial := r.door.dial
		r.door.dial = func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
			if to.Addr().String() == "93.184.216.34" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return dial(ctx, to)
		}
	})
	start := time.Now()
	if _, got := ask(t, r.paths.Open, "en.wikipedia.org", 443); got != socksOpen || time.Since(start) > 4*time.Second {
		t.Error("answer", got, "after", time.Since(start))
	}
}

func TestPublicAddress(t *testing.T) {
	for _, a := range strings.Fields("93.184.216.34 1.1.1.1 100.63.255.255 100.128.0.1 172.15.0.1 172.32.0.1 185.15.59.224 223.255.255.254 " +
		"2620:0:862:ed1a::1 2a00:1450:4007:80c::200e 2606:4700::1111 ::ffff:93.184.216.34") {
		if !publicAddress(netip.MustParseAddr(a)) {
			t.Error("refused:", a)
		}
	}
	for _, a := range strings.Fields("0.0.0.0 10.1.2.3 100.64.0.1 100.127.255.255 127.0.0.1 127.8.8.8 169.254.169.254 172.16.0.1 172.31.255.255 192.0.0.8 192.0.2.1 " +
		"192.31.196.1 192.52.193.1 192.88.99.1 192.168.0.1 192.168.255.255 192.175.48.1 198.18.0.1 198.19.255.255 198.51.100.1 203.0.113.9 224.0.0.1 240.0.0.1 255.255.255.255 " +
		":: ::1 ::ffff:192.168.1.1 ::ffff:127.0.0.1 ::192.168.1.1 64:ff9b::c0a8:101 64:ff9b:1::1 100::1 fc00::1 fd12::1 fe80::1 fec0::1 ff02::1 2001::1 2001:db8::1 2001:10::1 2002:c0a8:101::1 3fff::1 5f00::1 4000::1") {
		if publicAddress(netip.MustParseAddr(a)) {
			t.Error("taken for public:", a)
		}
	}
	if publicAddress(netip.Addr{}) || publicAddress(netip.MustParseAddr("2a00:1450::1%eth0")) {
		t.Error("no address, or one tied to a network card")
	}
}

func TestTheGreeting(t *testing.T) {
	whole := func(b []byte) [][]byte { return [][]byte{b} }
	pieces := func(b []byte) (out [][]byte) {
		for i := range 10 {
			out = append(out, b[len(b)*i/10:len(b)*(i+1)/10])
		}
		return
	}
	// A record that says it is longer than the rest, and nothing more.
	long := append([]byte{22, 3, 1, 0x40, 0}, make([]byte, 200)...)
	many := slices.Repeat([]string{strings.Repeat("p", 200)}, 100)
	if n := len(hello(t, "en.wikipedia.org", many...)); n < greetingMax || n > openUp {
		t.Fatal("a greeting of", n, "bytes proves nothing")
	}
	for _, c := range []struct {
		name   string
		engine bool
		host   string
		sent   [][]byte
		passes bool
	}{
		{"the same name", false, "en.wikipedia.org", whole(hello(t, "en.wikipedia.org")), true},
		{"the same name, in pieces", false, "en.wikipedia.org", pieces(hello(t, "en.wikipedia.org")), true},
		{"another site", false, "en.wikipedia.org", whole(hello(t, "evil.dev")), false},
		{"another open source", false, "en.wikipedia.org", whole(hello(t, "fr.wikipedia.org")), false},
		{"15 KB", false, "en.wikipedia.org", whole(hello(t, "en.wikipedia.org", many[:70]...)), true},
		{"more than 16 KB", false, "en.wikipedia.org", whole(hello(t, "en.wikipedia.org", many...)), false},
		{"no name", false, "en.wikipedia.org", whole(hello(t, "")), false},
		{"a plain request", false, "en.wikipedia.org", whole([]byte("GET / HTTP/1.1\r\nHost: en.wikipedia.org\r\n\r\n")), false},
		{"a hidden second name, from the searcher", false, "en.wikipedia.org", whole(recorded(t, "en.wikipedia.org")), false},
		{"the same, in pieces", false, "en.wikipedia.org", pieces(recorded(t, "en.wikipedia.org")), false},
		{"the search tool to DuckDuckGo", true, duck, whole(recorded(t, duck)), true},
		{"the search tool to Bing", true, bing, whole(recorded(t, bing)), true},
		{"the search tool to Brave", true, brave, whole(recorded(t, brave)), true},
		{"the search tool, in pieces", true, bing, pieces(recorded(t, bing)), true},
		{"the search tool, a greeting for another engine", true, bing, whole(recorded(t, brave)), false},
		{"a greeting that does not end", true, bing, whole(long), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			socket := r.paths.Open
			if c.engine {
				lease, said := let(t, r, c.host)
				if socket = r.paths.Engines; said != "OK" {
					t.Fatal(said)
				}
				defer lease.Close()
			}
			conn, got := ask(t, socket, c.host, 443)
			if got != socksOpen {
				t.Fatal("answer", got)
			}
			size := 0
			for _, p := range c.sent {
				if _, err := conn.Write(p); err != nil && c.passes {
					t.Fatal(err)
				}
				size += len(p)
				time.Sleep(time.Millisecond)
			}
			if c.passes {
				wait(t, "whole greeting", func() bool { return r.bytesOf(0) == size })
				return
			}
			if !closed(conn) {
				t.Error("the connection stays open")
			}
			wait(t, "end on the other side", func() bool { _, n := r.count(); return n == 1 })
			if n := r.bytesOf(0); n != 0 {
				t.Errorf("%d bytes left before the greeting was accepted", n)
			}
		})
	}
}

// The recorded greetings must keep what makes them worth keeping.
func TestTheRecordedGreetingsHideAName(t *testing.T) {
	for _, host := range []string{duck, bing, brave, "en.wikipedia.org"} {
		a, b := net.Pipe()
		go func() { _, _ = b.Write(recorded(t, host)) }()
		g, err := readGreeting(a, engineUp)
		if err != nil || g.name != host || !g.hidden {
			t.Errorf("%s: name %q, hidden %v, %v", host, g.name, g.hidden, err)
		}
	}
}

// open passes the greeting of the search tool and returns a connection ready to send, with the greeting's size.
func open(t *testing.T, r *rig, host string) (net.Conn, int) {
	t.Helper()
	c, got := ask(t, r.paths.Engines, host, 443)
	if got != socksOpen {
		t.Fatal("answer", got)
	}
	g := recorded(t, host)
	if _, err := c.Write(g); err != nil {
		t.Fatal(err)
	}
	return c, len(g)
}

func TestAnEngineIsOpenDuringItsLeaseOnly(t *testing.T) {
	r := newRig(t, nil)
	refused := func(why, host string) {
		t.Helper()
		if _, got := ask(t, r.paths.Engines, host, 443); got != socksNotAllowed {
			t.Errorf("%s: answer %d", why, got)
		}
	}
	refused("no lease", bing)
	if _, said := let(t, r, "en.wikipedia.org"); said != "NO" {
		t.Error("a lease for a name that is no engine:", said)
	}
	lease, said := let(t, r, bing)
	if said != "OK" {
		t.Fatal(said)
	}
	refused("another engine", duck)
	if _, said := let(t, r, duck); said != "NO" {
		t.Error("a second lease beside the first:", said)
	}
	one, size := open(t, r, bing)
	two, _ := open(t, r, bing)
	refused("a third connection", bing)
	wait(t, "two greetings at the engine", func() bool { return r.bytesOf(0) == size && r.bytesOf(1) == size })
	if got, want := finish(t, lease), fmt.Sprintf("END up=%d down=0 connections=2 cut=no", 2*size); got != want {
		t.Errorf("the door says %q, want %q", got, want)
	}
	// The answer came once both sides were closed: a kept connection is of no use for the next lease.
	if !closed(one) || !closed(two) {
		t.Error("a connection outlived its lease")
	}
	wait(t, "end at the engine", func() bool { _, n := r.count(); return n == 2 })
	refused("the lease is over", bing)
	next, said := let(t, r, bing)
	if said != "OK" {
		t.Fatal("the next lease:", said)
	}
	if _, err := one.Write([]byte("again")); err == nil {
		t.Error("a connection of the last lease still takes bytes")
	}
	if got := finish(t, next); got != "END up=0 down=0 connections=0 cut=no" {
		t.Error(got)
	}
}

func TestTheSearcherLeavesInTheMiddle(t *testing.T) {
	r := newRig(t, nil)
	lease, _ := let(t, r, bing)
	c, _ := open(t, r, bing)
	lease.Close()
	if !closed(c) {
		t.Error("the engine stays open once the searcher is gone")
	}
	wait(t, "end at the engine", func() bool { _, n := r.count(); return n == 1 })
	wait(t, "new lease", func() bool { l, said := let(t, r, duck); l.Close(); return said == "OK" })
}

func TestALeaseEndsByItself(t *testing.T) {
	r := newRig(t, func(r *rig) { r.door.desk.time = 150 * time.Millisecond })
	lease, _ := let(t, r, bing)
	c, _ := open(t, r, bing)
	if !closed(c) {
		t.Error("the engine stays open after the time of a lease")
	}
	if b, _ := io.ReadAll(lease); !strings.HasPrefix(string(b), "END up=") {
		t.Errorf("the searcher is told %q", b)
	}
	if _, got := ask(t, r.paths.Engines, bing, 443); got != socksNotAllowed {
		t.Error("answer", got)
	}
	if leaseTime != 15*time.Second {
		t.Error("the product's lease lasts", leaseTime)
	}
}

func TestWhatOneConnectionMaySend(t *testing.T) {
	for _, c := range []struct {
		name  string
		total int
		cut   bool
	}{{"7.5 KB", 7680, false}, {"8 KB", 8192, false}, {"8 KB and one byte", 8193, true}, {"9 KB", 9216, true}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			lease, _ := let(t, r, bing)
			conn, size := open(t, r, bing)
			if _, err := conn.Write(make([]byte, c.total-size)); err != nil {
				t.Fatal(err)
			}
			if !c.cut {
				wait(t, "every byte", func() bool { return r.bytesOf(0) == c.total })
				if got, want := finish(t, lease), fmt.Sprintf("END up=%d down=0 connections=1 cut=no", c.total); got != want {
					t.Errorf("%q, want %q", got, want)
				}
				return
			}
			if !closed(conn) {
				t.Error("the tool's side stays open")
			}
			wait(t, "end at the engine", func() bool { _, n := r.count(); return n == 1 })
			if n := r.bytesOf(0); n > 8192 {
				t.Errorf("%d bytes left", n)
			}
			if got := finish(t, lease); !strings.HasSuffix(got, "connections=1 cut=yes") {
				t.Error(got)
			}
		})
	}
	t.Run("the searcher, 64 KB", func(t *testing.T) {
		r := newRig(t, nil)
		conn, _ := ask(t, r.paths.Open, "en.wikipedia.org", 443)
		g := hello(t, "en.wikipedia.org")
		_, _ = conn.Write(append(g, make([]byte, openUp-len(g))...))
		wait(t, "64 KB", func() bool { return r.bytesOf(0) == openUp })
		_, _ = conn.Write([]byte{1})
		if !closed(conn) || r.bytesOf(0) != openUp {
			t.Error("more than 64 KB passed")
		}
	})
}

func TestWhatOneConnectionMayReceive(t *testing.T) {
	r := newRig(t, func(r *rig) {
		r.answer = func(c net.Conn) {
			_, _ = c.Read(make([]byte, 4096))
			chunk := make([]byte, 64<<10)
			for {
				if _, err := c.Write(chunk); err != nil {
					return
				}
			}
		}
	})
	c, _ := ask(t, r.paths.Open, "en.wikipedia.org", 443)
	_, _ = c.Write(hello(t, "en.wikipedia.org"))
	if n, _ := io.Copy(io.Discard, c); n > downMax || n < downMax-(16<<10) {
		t.Errorf("%d bytes came, the limit is %d", n, downMax)
	}
}

func TestFortyLeasesOfOneNameInADay(t *testing.T) {
	now := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	d := newDesk([]string{bing, duck})
	d.now = func() time.Time { return now }
	for i := range leasesADay {
		l := d.let(bing)
		if l == nil {
			t.Fatal("refused at lease", i+1)
		}
		d.end(l)
		now = now.Add(time.Minute)
	}
	if d.let(bing) != nil {
		t.Error("a forty-first lease in 24 hours")
	}
	if l := d.let(duck); l == nil {
		t.Error("another engine pays for the first")
	} else {
		d.end(l)
	}
	if now = now.Add(24*time.Hour - 41*time.Minute); d.let(bing) != nil {
		t.Error("midnight is not 24 hours")
	}
	if now = now.Add(2 * time.Minute); d.let(bing) == nil {
		t.Error("refused after 24 hours")
	}
	if leasesADay != 40 {
		t.Error("the plan says 40")
	}
}

func TestNoMoreThanSixteenAtOnce(t *testing.T) {
	r := newRig(t, nil)
	var held []net.Conn
	for range waiting {
		c, got := ask(t, r.paths.Open, "en.wikipedia.org", 443)
		if got != socksOpen {
			t.Fatal(got)
		}
		held = append(held, c)
	}
	c, err := net.Dial("unix", r.paths.Open)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if !closed(c) {
		t.Error("a seventeenth connection waits")
	}
	held[0].Close()
	wait(t, "free place", func() bool {
		c, err := net.Dial("unix", r.paths.Open)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(time.Second))
		_, _ = c.Write([]byte{5, 1, 0})
		n, _ := io.ReadFull(c, make([]byte, 2))
		return n == 2
	})
	if waiting != 16 {
		t.Error("the plan says 16")
	}
}

// A caller that says nothing must not keep its place: sixteen of them would close the search until the next restart.
func TestAnIdleCallerLosesItsPlace(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		socket   func(Paths) string
		says     string
		from, to time.Duration
	}{
		"the searcher":            {func(p Paths) string { return p.Open }, "", 4 * time.Second, 7 * time.Second},
		"the searcher, half way":  {func(p Paths) string { return p.Open }, "\x05\x01\x00\x05\x01", 4 * time.Second, 7 * time.Second},
		"the search tool":         {func(p Paths) string { return p.Engines }, "", 4 * time.Second, 7 * time.Second},
		"who asks for a lease":    {func(p Paths) string { return p.Lease }, "", time.Second, 4 * time.Second},
		"who writes half of LET ": {func(p Paths) string { return p.Lease }, "LE", time.Second, 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			start := time.Now()
			var held []net.Conn
			for range waiting {
				conn, err := net.Dial("unix", c.socket(r.paths))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(start.Add(c.to))
				_, _ = io.WriteString(conn, c.says)
				held = append(held, conn)
			}
			for _, conn := range held {
				if !closed(conn) {
					t.Fatal("it keeps its place after", c.to)
				}
			}
			if d := time.Since(start); d < c.from {
				t.Errorf("closed after %v: the places were not all held", d)
			}
		})
	}
}

func TestAConnectionLastsFifteenSeconds(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	start := time.Now()
	c, _ := ask(t, r.paths.Open, "en.wikipedia.org", 443)
	_ = c.SetDeadline(start.Add(18 * time.Second))
	_, _ = c.Write(hello(t, "en.wikipedia.org"))
	go func() { // it is never idle
		for {
			if _, err := c.Write([]byte{1}); err != nil {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	if !closed(c) || time.Since(start) < 14*time.Second {
		t.Error("still open, or closed too soon, after", time.Since(start))
	}
	wait(t, "end on the other side", func() bool { _, n := r.count(); return n == 1 })
}

// The log is small, and a program taken over must not fill it.
func TestAReasonIsPrintedOnceAMinute(t *testing.T) {
	r := newRig(t, nil)
	for range 5 {
		_, _ = ask(t, r.paths.Open, "example.org", 443)
		_, _ = ask(t, r.paths.Engines, bing, 443)
	}
	wait(t, "two reasons", func() bool { return strings.Count(r.said(), "\n") >= 2 })
	if n := strings.Count(r.said(), "\n"); n != 2 {
		t.Errorf("%d lines for two reasons:\n%s", n, r.said())
	}
}

// A real TLS exchange, as the searcher makes it.
func TestAWholeExchange(t *testing.T) {
	roots, cert := authority(t, "en.wikipedia.org")
	r := newRig(t, func(r *rig) {
		r.answer = func(c net.Conn) {
			s := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
			b := make([]byte, 4)
			_, _ = io.ReadFull(s, b)
			_, _ = s.Write(append([]byte("you said "), b...))
			_ = s.Close()
		}
	})
	raw, got := ask(t, r.paths.Open, "en.wikipedia.org", 443)
	if got != socksOpen {
		t.Fatal(got)
	}
	c := tls.Client(raw, &tls.Config{ServerName: "en.wikipedia.org", RootCAs: roots})
	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(c); err != nil || string(b) != "you said ping" {
		t.Errorf("%q %v", b, err)
	}
}

func authority(t *testing.T, names ...string) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "bench"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, DNSNames: names, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestTheDoorRemovesItsOwnSocketOnly(t *testing.T) {
	dir := t.TempDir()
	path, kept := filepath.Join(dir, "s"), filepath.Join(dir, "kept")
	if err := os.WriteFile(kept, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	old.Close()
	l, err := Listen(path)
	if err != nil {
		t.Fatal("a socket left by a crash:", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o666 {
		t.Error("the mode of the socket:", info, err)
	}
	l.Close()
	for what, make := range map[string]func() error{
		"a file":   func() error { return os.WriteFile(path, []byte("x"), 0o600) },
		"a link":   func() error { return os.Symlink(kept, path) },
		"a folder": func() error { return os.Mkdir(path, 0o700) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		if l, err := Listen(path); err == nil {
			l.Close()
			t.Error(what, "was taken for the socket")
		}
		if _, err := os.Lstat(path); err != nil {
			t.Error(what, "was removed")
		}
		_ = os.Remove(path)
	}
	if b, _ := os.ReadFile(kept); string(b) != "kept" {
		t.Error("the file behind the link changed")
	}
}

func TestTheLists(t *testing.T) {
	for lang, want := range map[string]string{"fr": "fr.wikipedia.org", "": "en.wikipedia.org", "nb": "no.wikipedia.org", "xx": "en.wikipedia.org", "a": "en.wikipedia.org", "en fr": "en.wikipedia.org"} {
		if got := Wikipedia(lang); got != want || !openName(got) {
			t.Errorf("%q: %s", lang, got)
		}
	}
	for lang, want := range map[string]string{"fr": "fr.globalvoices.org", "en": "globalvoices.org", "zu": "globalvoices.org"} {
		if got := GlobalVoices(lang); got != want || !openName(got) {
			t.Errorf("%q: %s", lang, got)
		}
	}
	for _, engine := range []string{bing, brave, duck, "github.com", "wikipedia.org", "www.wikipedia.org", "met.no", "news.ycombinator.com"} {
		if openName(engine) {
			t.Error(engine, "is on the searcher's list")
		}
	}
}

func TestTheSearchersSideOfALease(t *testing.T) {
	r := newRig(t, func(r *rig) { r.door.desk.time = time.Second })
	ctx := t.Context()
	if _, err := Let(ctx, r.paths.Lease, "example.org"); !errors.Is(err, ErrNotLet) {
		t.Fatal("a name that is not on the list:", err)
	}
	first, err := Let(ctx, r.paths.Lease, bing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Let(ctx, r.paths.Lease, brave); !errors.Is(err, ErrNotLet) {
		t.Error("a second lease while the first is open:", err)
	}
	c, size := open(t, r, bing)
	wait(t, "the greeting at the engine", func() bool { return r.bytesOf(0) == size })
	if got, err := first.End(); err != nil || got != (Passed{Up: int64(size), Connections: 1}) {
		t.Errorf("the end: %+v, %v", got, err)
	}
	if !closed(c) {
		t.Error("a connection outlives its lease")
	}
	late, err := Let(ctx, r.paths.Lease, brave)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1300 * time.Millisecond) // the door ends it by itself
	if got, err := late.End(); err != nil || got != (Passed{}) {
		t.Errorf("the end of a lease whose time was up: %+v, %v", got, err)
	}
	if _, err := Let(ctx, r.paths.Lease+"-none", bing); err == nil || errors.Is(err, ErrNotLet) {
		t.Error("no door, and the answer is", err)
	}
}
