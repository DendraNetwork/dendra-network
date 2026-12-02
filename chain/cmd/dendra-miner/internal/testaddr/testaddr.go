// Package testaddr builds the addresses of the tests. The transport, peer and port mapping rules need hosts of
// private and carrier ranges: each one is written as its range and its place in it.
package testaddr

import "net/netip"

// Host is the address n places after the first one of the range. It panics on a prefix that does not parse.
func Host(prefix string, n int) string {
	a := netip.MustParsePrefix(prefix).Addr()
	for ; n > 0; n-- {
		a = a.Next()
	}
	return a.String()
}
