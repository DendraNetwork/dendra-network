package searchdoor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"
)

func prefixes(list ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// The IPv4 ranges that are not the public internet: private, loopback, link-local, shared by a provider, set aside for
// tests, for documents or for translation, multicast and reserved.
var closed4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.168.0.0/16", "192.175.48.0/24",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3")

// IPv6 hands out public addresses in one range, and these parts of it are not: protocols and tunnels, documents, and 6to4,
// which holds an IPv4 address.
var (
	open6   = netip.MustParsePrefix("2000::/3")
	closed6 = prefixes("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
)

// publicAddress says that an address is on the public internet. It reads an IPv4 address written as an IPv6 one as IPv4.
func publicAddress(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.Zone() != "" {
		return false
	}
	closed := closed4
	if a.Is6() {
		if !open6.Contains(a) {
			return false
		}
		closed = closed6
	}
	return !slices.ContainsFunc(closed, func(p netip.Prefix) bool { return p.Contains(a) })
}

var (
	errNoAddress = errors.New("the name leads to no public address")
	errNoAnswer  = errors.New("the site does not answer")
)

// Time for one address, so that one that is silent leaves time for the next.
const dialTime = 3 * time.Second

func lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func dial(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", to.String())
}

// near lists the networks that this machine is on. In the kit the door has a bridge of its own, but on a rented machine it
// shares the network of the host, whose neighbours can have public addresses.
func near() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// connect finds the addresses of a name and connects to the first public one that answers. The address that was checked is
// the one that is dialled: nothing looks the name up again in between, so an answer that changes cannot slip past.
func (d *Door) connect(ctx context.Context, host string) (net.Conn, error) {
	ctx, stop := context.WithTimeout(ctx, connectTime)
	defer stop()
	own, err := d.near()
	if err != nil {
		return nil, errNoAddress // it is not known which addresses are the neighbours'
	}
	addrs, err := d.lookup(ctx, host+".") // with the dot, the search domains of the home are left out
	if err != nil {
		return nil, errNoAnswer
	}
	// IPv4 first: a container often has no IPv6 road.
	slices.SortStableFunc(addrs, func(a, b netip.Addr) int { return a.Unmap().BitLen() - b.Unmap().BitLen() })
	err = errNoAddress
	for _, a := range addrs {
		if a = a.Unmap(); !publicAddress(a) || slices.ContainsFunc(own, func(p netip.Prefix) bool { return p.Contains(a) }) {
			continue
		}
		one, stop := context.WithTimeout(ctx, dialTime)
		c, dialErr := d.dial(one, netip.AddrPortFrom(a, 443))
		stop()
		if dialErr == nil {
			return c, nil
		}
		err = errNoAnswer
	}
	return nil, err
}
