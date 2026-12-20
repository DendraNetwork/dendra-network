package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestSharedRPCForwardingKeepsTheSyncGate(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	const local = "tcp://127.0.0.1:26657"
	const remote = "https://rpc.invalid"
	for _, tc := range []struct {
		name, chain, want string
		catchingUp        bool
		lag               time.Duration
	}{
		{"catching up", "dendra", remote, true, 0},
		{"wrong chain", "another", remote, false, 0},
		{"old head", "dendra", remote, false, 3 * time.Minute},
		{"current head", "dendra", local, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(addr string) ([]byte, error) {
				if addr != local {
					return nil, fmt.Errorf("unexpected local address %q", addr)
				}
				client, from := net.Pipe()
				defer client.Close()
				_ = client.SetDeadline(time.Now().Add(time.Second))
				for range 3 {
					to, next := net.Pipe()
					go forwardNodeRPC(from, to)
					from = next
				}
				go func() {
					defer from.Close()
					r, err := http.ReadRequest(bufio.NewReader(from))
					if err != nil || r.URL.Path != "/status" {
						return
					}
					body := fmt.Sprintf(`{"result":{"node_info":{"network":%q},"sync_info":{"catching_up":%t,"latest_block_height":"100","latest_block_time":%q}}}`,
						tc.chain, tc.catchingUp, now.Add(-tc.lag).Format(time.RFC3339))
					fmt.Fprintf(from, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				}()
				r, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:26657/status", nil)
				if err := r.Write(client); err != nil {
					return nil, err
				}
				response, err := http.ReadResponse(bufio.NewReader(client), r)
				if err != nil {
					return nil, err
				}
				defer response.Body.Close()
				return io.ReadAll(response.Body)
			}
			choice := &chaincli.NodeChoice{Local: local, Remote: remote, ChainID: "dendra", Status: read, Now: func() time.Time { return now }}
			if got := choice.Node(); got != tc.want {
				t.Fatalf("node = %q, want %q", got, tc.want)
			}
		})
	}
}

// closingPeer hands out its bytes once, then behaves like a socket whose peer has gone: every later deadline is
// refused, as net.Pipe refuses one after the remote end closed.
type closingPeer struct {
	net.Conn
	data      []byte
	deadlines int
}

func (c *closingPeer) Read(b []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := copy(b, c.data)
	c.data = c.data[n:]
	return n, nil
}

func (c *closingPeer) Write(b []byte) (int, error) { return len(b), nil }
func (c *closingPeer) Close() error                { return nil }
func (c *closingPeer) SetDeadline(time.Time) error {
	c.deadlines++
	if c.deadlines > 1 {
		return io.ErrClosedPipe
	}
	return nil
}

func TestForwardNodeRPCDeliversTheLastBytesOfAClosingPeer(t *testing.T) {
	client, incoming := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	go forwardNodeRPC(incoming, &closingPeer{data: []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")})
	got, err := io.ReadAll(client)
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read: %v", err)
	}
	if want := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"; string(got) != want {
		t.Fatalf("client received %q, want %q: the forwarder dropped bytes it had already read", got, want)
	}
}

func TestNodeShareRejectsAnAddressOutsideTheDockerBridges(t *testing.T) {
	// net.InterfaceAddrs gives the container's own address with its mask, as built here; the share must be a peer,
	// never this container itself.
	bridge := &net.IPNet{IP: net.ParseIP("172.22.0.4").To4(), Mask: net.CIDRMask(24, 32)}
	for address, want := range map[string]bool{"172.22.0.5": true, "172.22.0.4": false, "172.23.0.5": false, "203.0.113.8": false, "127.0.0.1": false} {
		if got := nodeShareOnLink(net.ParseIP(address), []net.Addr{bridge}); got != want {
			t.Errorf("on-link check for %s = %t, want %t", address, got, want)
		}
	}
}
