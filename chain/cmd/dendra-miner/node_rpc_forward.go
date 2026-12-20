package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
)

func init() {
	verbs["node-rpc-forward"] = nodeRPCForwardCLI
	verbsWithoutNetwork["node-rpc-forward"] = true
}

const nodeRPCSocket = "/data/state/node-rpc.sock"
const nodeRPCForwardClients = 64
const nodeRPCPerCard = 16
const nodeRPCIdle = 30 * time.Second
const nodeRPCLifetime = 2 * time.Minute

// docker-compose.node-share.yml reserves the lower half for the relay and gateway.
const nodeShareIP = "10.214.57.2"

var nodeCardRange = netip.MustParsePrefix("10.214.57.16/28")

func nodeRPCForwardCLI(args []string) int {
	if len(args) != 1 {
		return exitRefused
	}
	var listenNetwork, listenAddr, targetNetwork, targetAddr string
	switch args[0] {
	case "socket":
		listenNetwork, listenAddr = "unix", nodeRPCSocket
		targetNetwork, targetAddr = "tcp4", "127.0.0.1:26657"
		// A stopped container can leave the socket behind in its volume.
		if fi, err := os.Lstat(listenAddr); err == nil && fi.Mode()&os.ModeSocket != 0 {
			if err := os.Remove(listenAddr); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return exitFailed
			}
		}
	case "share":
		listenNetwork, listenAddr = "tcp4", nodeShareIP+":26657"
		targetNetwork, targetAddr = "unix", nodeRPCSocket
	case "link":
		listenNetwork, listenAddr = "tcp4", "127.0.0.1:26657"
	default:
		return exitRefused
	}
	listener, err := net.Listen(listenNetwork, listenAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "node RPC listener:", err)
		return exitFailed
	}
	defer listener.Close()
	dial := func() (net.Conn, error) { return net.DialTimeout(targetNetwork, targetAddr, 3*time.Second) }
	if args[0] == "link" {
		dial = func() (net.Conn, error) {
			return dialNodeShare(net.DefaultResolver.LookupIP, net.InterfaceAddrs, (&net.Dialer{}).DialContext)
		}
	}
	return serveNodeRPC(listener, dial, args[0] == "share")
}

func serveNodeRPC(listener net.Listener, dial func() (net.Conn, error), share bool) int {
	var mu sync.Mutex
	clients := 0
	bySource := make(map[netip.Addr]int)
	for {
		incoming, err := listener.Accept()
		if err != nil {
			fmt.Fprintln(os.Stderr, "node RPC accept:", err)
			return exitFailed
		}
		var source netip.Addr
		if share {
			peer, ok := incoming.RemoteAddr().(*net.TCPAddr)
			if !ok || !nodeCardRange.Contains(peer.AddrPort().Addr().Unmap()) {
				_ = incoming.Close()
				continue
			}
			source = peer.AddrPort().Addr().Unmap()
		}
		mu.Lock()
		if clients >= nodeRPCForwardClients || (share && bySource[source] >= nodeRPCPerCard) {
			mu.Unlock()
			_ = incoming.Close()
			continue
		}
		clients++
		bySource[source]++
		mu.Unlock()
		go func() {
			defer func() {
				mu.Lock()
				clients--
				bySource[source]--
				mu.Unlock()
			}()
			defer incoming.Close()
			outgoing, err := dial()
			if err == nil {
				defer outgoing.Close()
				forwardNodeRPC(incoming, outgoing)
			}
		}()
	}
}

func dialNodeShare(
	lookup func(context.Context, string, string) ([]net.IP, error),
	addresses func() ([]net.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Docker can forward an unresolved name to upstream DNS. Accept only a directly attached peer,
	// so losing the share can never send the clear RPC stream through the default route.
	ips, err := lookup(ctx, "ip4", "node-share.")
	if err != nil {
		return nil, err
	}
	local, err := addresses()
	var bridge []net.Addr
	for _, addr := range local {
		if subnet, ok := addr.(*net.IPNet); ok {
			ip, _ := netip.AddrFromSlice(subnet.IP)
			if ones, bits := subnet.Mask.Size(); bits == 32 && ones == 27 && nodeCardRange.Contains(ip.Unmap()) {
				bridge = append(bridge, addr)
			}
		}
	}
	if err != nil || len(ips) != 1 || ips[0].String() != nodeShareIP || !nodeShareOnLink(ips[0], bridge) {
		return nil, fmt.Errorf("node-share did not resolve to the reserved address on the sharing bridge")
	}
	return dial(ctx, "tcp4", net.JoinHostPort(ips[0].String(), "26657"))
}

func nodeShareOnLink(ip net.IP, local []net.Addr) bool {
	// The caller must isolate one sharing interface before checking the peer.
	if len(local) != 1 || !ip.IsGlobalUnicast() || ip.To4() == nil {
		return false
	}
	subnet, ok := local[0].(*net.IPNet)
	if !ok || !subnet.Contains(ip) || subnet.IP.Equal(ip) {
		return false
	}
	base, ok := netip.AddrFromSlice(subnet.IP.Mask(subnet.Mask))
	peer, _ := netip.AddrFromSlice(ip)
	return ok && base.Unmap().Next() != peer.Unmap()
}

// A byte in either direction renews the idle deadline on both sockets.
type rpcReader struct {
	r     io.Reader
	touch func()
}

func (r rpcReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	if n > 0 {
		r.touch()
	}
	return n, err
}

func forwardNodeRPC(incoming, outgoing net.Conn) {
	end := time.Now().Add(nodeRPCLifetime)
	var mu sync.Mutex
	touch := func() {
		mu.Lock()
		defer mu.Unlock()
		deadline := time.Now().Add(nodeRPCIdle)
		if deadline.After(end) {
			deadline = end
		}
		// A socket refuses a deadline only once it or its peer is closed; its copy then ends on its own, still
		// bounded by the deadline set before. Closing here would drop bytes already read and not yet written.
		_ = incoming.SetDeadline(deadline)
		_ = outgoing.SetDeadline(deadline)
	}
	touch()
	upstream := make(chan struct{})
	go func() {
		_, _ = io.Copy(outgoing, rpcReader{incoming, touch})
		if half, ok := outgoing.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
		close(upstream)
	}()
	_, _ = io.Copy(incoming, rpcReader{outgoing, touch})
	_ = incoming.Close()
	_ = outgoing.Close()
	<-upstream
}
