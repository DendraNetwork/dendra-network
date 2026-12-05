package mesh

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"time"
)

// A DNS callback confirms one resolved endpoint. Only that numeric endpoint can be announced.
func (s signedReply) confirmedEndpoint(pin, id, chain, candidate string, now time.Time) string {
	p := s.Reply
	if id == "" || chain == "" || p.Version != 1 || p.State != Verified || p.Request.ID != id || p.Request.Chain != chain || p.Request.Address != candidate || PublicP2PAddress(candidate) != "" {
		return ""
	}
	_, key, err := Endpoint(pin)
	if err != nil || !s.valid(key, p.Request, now) {
		return ""
	}
	host, port, _ := net.SplitHostPort(candidate)
	literal, _ := netip.ParseAddr(host)
	for _, entry := range p.Directory {
		addr, err := netip.ParseAddrPort(entry.Address)
		if err != nil || entry.ID != id || !PublicIP(addr.Addr()) || entry.Expires <= now.Unix() || entry.Expires > p.Expires {
			continue
		}
		if strconv.Itoa(int(addr.Port())) != port || (literal.IsValid() && literal.Unmap() != addr.Addr().Unmap()) {
			continue
		}
		return addr.String()
	}
	return ""
}

func readProofs(path string) map[string]signedReply {
	cache := map[string]signedReply{}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &cache) != nil || cache == nil {
		return map[string]signedReply{}
	}
	return cache
}

const announcementLifetime = 24 * time.Hour

type announcement struct {
	address, status string
	until           int64
}

// ConfirmedAddress reads the live mesh announcement from the proof files.
func ConfirmedAddress(path string, witnesses []string, id, chain, candidate string, now time.Time) string {
	selected, _ := confirmedAnnouncement(context.Background(), path, readProofs(path+".proofs"), witnesses, id, chain, candidate, now)
	return selected.address
}

func confirmedAnnouncement(ctx context.Context, path string, cache map[string]signedReply, witnesses []string, id, chain, candidate string, now time.Time) (announcement, error) {
	if PublicP2PAddress(candidate) != "" {
		return announcement{status: "no current local address"}, nil
	}
	var selected string
	var current announcement
	var rejected int64
	for _, pin := range witnesses {
		proof := cache[pin]
		p := proof.Reply
		if p.Version == 1 && p.State != Verified && p.Request.ID == id && p.Request.Chain == chain &&
			p.Request.Address == candidate && p.Issued > rejected && p.Issued <= now.Unix()+30 {
			_, key, err := Endpoint(pin)
			if err == nil && proof.valid(key, p.Request, time.Unix(p.Issued, 0)) {
				rejected = p.Issued
			}
		}
		if addr := proof.confirmedEndpoint(pin, id, chain, candidate, now); addr != "" {
			until := p.Issued + int64(announcementLifetime/time.Second)
			if until > current.until {
				selected, current = pin, announcement{addr, "current callback", until}
			}
		}
	}
	status := "awaiting a confirmed address"
	path += ".announcement"
	saved := readProofs(path)
	for _, pin := range witnesses {
		proof, ok := saved[pin]
		issued := proof.Reply.Issued
		if !ok || issued <= 0 || issued > now.Unix()+30 {
			continue
		}
		addr := proof.confirmedEndpoint(pin, id, chain, proof.Reply.Request.Address, time.Unix(issued, 0))
		if addr == "" {
			continue
		}
		until := issued + int64(announcementLifetime/time.Second)
		if now.Unix() >= until {
			status = "saved announcement expired"
			continue
		}
		if selected != "" {
			if addr == current.address && until >= current.until {
				current.until = until
				return current, nil
			}
			continue
		}
		if !sameEndpoint(ctx, candidate, addr) {
			status = "local address differs from saved announcement"
			continue
		}
		if rejected >= issued {
			status = "last callback did not confirm the address"
			continue
		}
		return announcement{addr, "saved callback", until}, nil
	}
	if selected != "" {
		return current, writeState(path, map[string]signedReply{selected: cache[selected]})
	}
	return announcement{status: status}, nil
}

func sameEndpoint(ctx context.Context, candidate, address string) bool {
	endpoint, _ := netip.ParseAddrPort(address)
	host, port, _ := net.SplitHostPort(candidate)
	if port != strconv.Itoa(int(endpoint.Port())) {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap() == endpoint.Addr().Unmap()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := callbackTarget(ctx, address, candidate)
	return err == nil
}

var dnsName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,63}$`)

// PublicP2PAddress validates a candidate before sending it to a witness.
func PublicP2PAddress(v string) string {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return "not host:port"
	}
	if p, e := strconv.Atoi(port); e != nil || p < 1024 || p > 65535 || strconv.Itoa(p) != port {
		return "no port from 1024 to 65535"
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !PublicIP(ip) || ip.Zone() != "" {
			return "ineligible public peer address"
		}
		return ""
	}
	if !dnsName.MatchString(host) || len(host) > 253 {
		return "neither an IPv4 address nor a DNS name"
	}
	return ""
}

// Candidate reads the kit's current endpoint for a private witness callback.
func Candidate(now time.Time) string {
	return candidateAddress("", now)
}

func candidateAddress(configured string, now time.Time) string {
	manual := os.Getenv("DENDRA_EXTERNAL_ADDRESS")
	if manual == "" {
		manual = configured
	}
	if PublicP2PAddress(manual) == "" {
		return manual
	}
	addr, _ := RouterAddress(os.Getenv("DENDRA_ROUTER_RESULT"), now)
	return addr
}
