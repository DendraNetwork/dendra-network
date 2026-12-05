// Package mesh exchanges signed reachability measurements between full nodes and their witnesses.
package mesh

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/libs/protoio"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/conn"
	pb "github.com/cometbft/cometbft/proto/tendermint/p2p"
	"github.com/cometbft/cometbft/version"
)

const Verified = "verified reachable"
const lifetime = 180
const MaxPeers = 128

type Observation struct {
	ID         string          `json:"id"`
	Chain      string          `json:"chain"`
	Address    string          `json:"address"`
	At         int64           `json:"at"`
	Nonce      string          `json:"nonce"`
	Height     int64           `json:"height"`
	LastBlock  int64           `json:"last_block"`
	CatchingUp bool            `json:"catching_up"`
	Peers      map[string]bool `json:"peers"`
}

// A missing direction cannot confirm either end of a session.
func (o *Observation) UnmarshalJSON(data []byte) error {
	type fields Observation
	var raw struct {
		fields
		Peers map[string]*bool `json:"peers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Peers == nil {
		return fmt.Errorf("missing peer list")
	}
	result := Observation(raw.fields)
	result.Peers = make(map[string]bool, len(raw.Peers))
	for id, direction := range raw.Peers {
		if direction == nil {
			return fmt.Errorf("missing peer direction")
		}
		result.Peers[id] = *direction
	}
	*o = result
	return nil
}

type request struct {
	Observation Observation
	Key         []byte
	Signature   []byte
}
type Entry struct {
	ID, Address string
	Expires     int64
}
type Reply struct {
	Request         Observation
	State           string
	Issued, Expires int64
	Version         int
	Directory       []Entry
}
type signedReply struct {
	Reply     Reply
	Signature []byte
}

func message(kind string, value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return append([]byte("dendra-mesh-v1/"+kind+"\n"), data...)
}
func signReply(key ed25519.PrivKey, p Reply) signedReply {
	sig, _ := key.Sign(message("reply", p))
	return signedReply{p, sig}
}
func (s signedReply) valid(key crypto.PubKey, r Observation, now time.Time) bool {
	p := s.Reply
	return key.VerifySignature(message("reply", p), s.Signature) &&
		string(message("observation", p.Request)) == string(message("observation", r)) &&
		p.Issued >= r.At-30 && p.Issued <= now.Unix()+30 && p.Expires > now.Unix() && p.Expires > p.Issued && p.Expires <= p.Issued+lifetime && len(p.Directory) <= MaxPeers
}
func validID(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 20 && strings.ToLower(s) == s
}

// PublicIP checks the address ranges usable by the public transport.
func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is4() {
		b := ip.As4()
		return b[0] != 0 && b[0] < 224 && !(b[0] == 100 && b[1] >= 64 && b[1] < 128) && !netip.MustParsePrefix("198.18.0.0/15").Contains(ip)
	}
	iid := ip.As16()
	if iid[11] == 0xff && iid[12] == 0xfe {
		return false
	}
	return netip.MustParsePrefix("2000::/3").Contains(ip) && !netip.MustParsePrefix("2001:db8::/32").Contains(ip)
}

// callbackTarget pins the connection to the HTTP source, including when a node advertises a name.
func callbackTarget(ctx context.Context, remote, address string) (string, error) {
	source, err := netip.ParseAddrPort(remote)
	if err != nil || !PublicIP(source.Addr()) {
		return "", fmt.Errorf("non-public source")
	}
	host, port, err := net.SplitHostPort(address)
	n, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || n < 1024 || len(host) > 253 || host == "" {
		return "", fmt.Errorf("invalid endpoint")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err == nil {
		for _, ip := range ips {
			if ip.Unmap() == source.Addr().Unmap() {
				return net.JoinHostPort(ip.Unmap().String(), port), nil
			}
		}
	}
	return "", fmt.Errorf("endpoint differs from request source")
}

func exchange(c net.Conn, key crypto.PrivKey, chain string) (string, string, error) {
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return "", "", err
	}
	sc, err := conn.MakeSecretConnection(c, key)
	if err != nil {
		return "", "", err
	}
	id := p2p.PubKeyToID(sc.RemotePubKey())
	info := p2p.DefaultNodeInfo{DefaultNodeID: p2p.PubKeyToID(key.PubKey()), Network: chain, ListenAddr: c.LocalAddr().String(), Moniker: "dendra-witness", Version: "1", ProtocolVersion: p2p.ProtocolVersion{P2P: version.P2PProtocol, Block: version.BlockProtocol}, Channels: []byte{0x40}}
	written := make(chan error, 1)
	go func() { _, err := protoio.NewDelimitedWriter(sc).WriteMsg(info.ToProto()); written <- err }()
	var peer pb.DefaultNodeInfo
	_, err = protoio.NewDelimitedReader(sc, p2p.MaxNodeInfoSize()).ReadMsg(&peer)
	if e := <-written; err == nil {
		err = e
	}
	if err != nil {
		return "", "", err
	}
	if peer.DefaultNodeID != string(id) {
		return "", "", fmt.Errorf("identity mismatch")
	}
	// Match the block protocol and reactor channels negotiated by a full node.
	if peer.Network == chain {
		other, err := p2p.DefaultNodeInfoFromToProto(&peer)
		if err != nil {
			return "", "", err
		}
		if err = info.CompatibleWith(other); err != nil {
			return "", "", err
		}
	}
	return string(id), peer.Network, nil
}
func callback(ctx context.Context, key crypto.PrivKey, target, id, chain string) string {
	c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", target)
	if err != nil {
		return "outbound only"
	}
	defer c.Close()
	actual, network, err := exchange(c, key, chain)
	if err != nil {
		return "TCP reached, handshake failed"
	}
	if actual != id {
		return "wrong ID"
	}
	if network != chain {
		return "wrong network"
	}
	return Verified
}

func confirmedEdges(reports map[string]Observation, now int64) int {
	edges := 0
	for id, r := range reports {
		if r.At <= now-lifetime {
			continue
		}
		for other, direction := range r.Peers {
			remote, ok := reports[other]
			if id >= other || !ok || remote.At <= now-lifetime {
				continue
			}
			if reverse, seen := remote.Peers[id]; seen && reverse != direction {
				edges++
			}
		}
	}
	return edges
}
