package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestDialNodeShareNetwork(t *testing.T) {
	local := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.IPv4(172, 19, 0, 3), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.IPv4(10, 214, 57, 19), Mask: net.CIDRMask(27, 32)},
		}, nil
	}
	addrs, _ := local()
	for _, addr := range []string{"10.214.57.1", "172.19.0.2"} {
		if nodeShareOnLink(net.ParseIP(addr), addrs) {
			t.Errorf("accepted %s from an unfiltered interface list", addr)
		}
	}
	if nodeShareOnLink(net.ParseIP("10.214.57.1"), addrs[1:]) {
		t.Fatal("the gateway was accepted as a peer")
	}
	// Even a DNS answer matching the reserved address needs the sharing interface.
	_, err := dialNodeShare(func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.214.57.2")}, nil
	},
		func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.IPv4(10, 214, 57, 19), Mask: net.CIDRMask(16, 32)}}, nil
		},
		func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("dialed on a different subnet")
			return nil, nil
		})
	if err == nil {
		t.Fatal("missing sharing interface was accepted")
	}
	for _, tc := range []struct {
		names []string
		want  bool
	}{
		{[]string{"10.214.57.2"}, true},
		{[]string{"10.214.57.2", "10.214.57.3"}, false},
		{[]string{"10.214.57.1"}, false},
		{[]string{"172.19.0.2"}, false},
		{[]string{"10.214.57.3"}, false},
	} {
		called := false
		lookup := func(context.Context, string, string) ([]net.IP, error) {
			var ips []net.IP
			for _, name := range tc.names {
				ips = append(ips, net.ParseIP(name))
			}
			return ips, nil
		}
		_, err := dialNodeShare(lookup, local, func(_ context.Context, network, addr string) (net.Conn, error) {
			called = true
			if network != "tcp4" || addr != "10.214.57.2:26657" {
				t.Errorf("unexpected dial to %s %s", network, addr)
			}
			return nil, nil
		})
		if called != tc.want || (err == nil) != tc.want {
			t.Errorf("DNS %v: dialed %t, error %v", tc.names, called, err)
		}
	}
}

type rpcPeer struct {
	net.Conn
	addr     *net.TCPAddr
	deadline time.Time
}

func (p *rpcPeer) RemoteAddr() net.Addr          { return p.addr }
func (p *rpcPeer) SetDeadline(d time.Time) error { p.deadline = d; return p.Conn.SetDeadline(d) }

func TestForwardNodeRPCDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, in := net.Pipe()
		out, node := net.Pipe()
		defer client.Close()
		defer node.Close()
		a, b := &rpcPeer{Conn: in}, &rpcPeer{Conn: out}
		go forwardNodeRPC(a, b)
		synctest.Wait()
		start := time.Now()
		for i := range 5 {
			want := min(30*time.Second, 2*time.Minute-time.Since(start))
			if a.deadline != start.Add(time.Since(start)+want) || b.deadline != a.deadline {
				t.Fatalf("deadlines after %s: %v, %v", time.Since(start), a.deadline, b.deadline)
			}
			time.Sleep(23 * time.Second)
			from, to := client, node
			if i%2 != 0 {
				from, to = to, from
			}
			go func() { _, _ = from.Write([]byte{1}) }()
			if _, err := io.ReadFull(to, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		time.Sleep(5 * time.Second)
		if _, err := client.Read(make([]byte, 1)); err != io.EOF || time.Since(start) != 2*time.Minute {
			t.Fatalf("active connection after %s: %v", time.Since(start), err)
		}
	})
}

func TestForwardNodeRPCIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, in := net.Pipe()
		out, node := net.Pipe()
		defer client.Close()
		defer node.Close()
		start := time.Now()
		go forwardNodeRPC(in, out)
		_ = client.SetReadDeadline(start.Add(31 * time.Second))
		if _, err := client.Read(make([]byte, 1)); err != io.EOF || time.Since(start) != 30*time.Second {
			t.Fatalf("quiet connection after %s: %v", time.Since(start), err)
		}
	})
}

type rpcListener struct {
	net.Listener
	pending chan net.Conn
}

func (l rpcListener) Accept() (net.Conn, error) {
	conn, ok := <-l.pending
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func TestNodeShareClientLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := rpcListener{pending: make(chan net.Conn)}
		defer close(listener.pending)
		dials := make(chan net.Conn, 100)
		go serveNodeRPC(listener, func() (net.Conn, error) {
			conn, other := net.Pipe()
			dials <- other
			return conn, nil
		}, true)
		defer func() {
			for len(dials) > 0 {
				(<-dials).Close()
			}
		}()
		connect := func(ip int, want bool) net.Conn {
			t.Helper()
			before := len(dials)
			client, in := net.Pipe()
			listener.pending <- &rpcPeer{Conn: in, addr: &net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("10.214.57.%d", ip)), Port: 1000 + before}}
			synctest.Wait()
			if (len(dials) > before) != want {
				t.Errorf("source %d after %d dials: expected admission %t", ip, before, want)
			}
			if !want {
				_ = client.SetReadDeadline(time.Now())
				if _, err := client.Read(make([]byte, 1)); err != io.EOF {
					t.Errorf("refused client still open: %v", err)
				}
			}
			return client
		}
		connect(1, false).Close()
		connect(12, false).Close()
		for ip := 17; ip < 21; ip++ {
			for range 16 {
				defer connect(ip, true).Close()
			}
			if ip == 17 {
				connect(ip, false).Close()
				synctest.Wait()
			}
		}
		connect(21, false).Close()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		defer connect(17, true).Close()
	})
}
