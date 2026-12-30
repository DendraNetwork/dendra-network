package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	ct "github.com/cometbft/cometbft/rpc/core/types"
)

type LocalNode interface {
	Status(context.Context) (*ct.ResultStatus, error)
	NetInfo(context.Context) (*ct.ResultNetInfo, error)
	DialPeers(context.Context, []string, bool, bool, bool) (*ct.ResultDialPeers, error)
}
type Result struct {
	Relayed             bool              `json:"relayed,omitempty"`
	Process             string            `json:"process"`
	Inbound             string            `json:"inbound_status"`
	Address             string            `json:"address,omitempty"`
	AnnouncementStatus  string            `json:"announcement_status,omitempty"`
	AnnouncementExpires int64             `json:"announcement_expires,omitempty"`
	Checked             int64             `json:"checked_at"`
	ProofTime           int64             `json:"proof_at,omitempty"`
	ProofExpires        int64             `json:"proof_expires,omitempty"`
	Height              *int64            `json:"height,omitempty"`
	LastBlock           *int64            `json:"last_block,omitempty"`
	Incoming            *int              `json:"incoming,omitempty"`
	Outgoing            *int              `json:"outgoing,omitempty"`
	Witnesses           map[string]string `json:"witnesses,omitempty"`
}

func decodeWitnessKey(s string) (ed25519.PubKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PubKeySize {
		return nil, errors.New("invalid Ed25519 key")
	}
	return ed25519.PubKey(b), nil
}
func observe(ctx context.Context, node LocalNode, key *p2p.NodeKey, witnesses []string) (Observation, error) {
	st, err := node.Status(ctx)
	if err != nil {
		return Observation{}, err
	}
	netinfo, err := node.NetInfo(ctx)
	if err != nil {
		return Observation{}, err
	}
	if st.NodeInfo.ID() != key.ID() {
		return Observation{}, errors.New("RPC and node key disagree")
	}
	skip := map[string]bool{}
	for _, v := range witnesses {
		_, pub, err := Endpoint(v)
		if err == nil {
			skip[string(p2p.PubKeyToID(pub))] = true
		}
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return Observation{}, err
	}
	o := Observation{ID: string(key.ID()), Chain: st.NodeInfo.Network, Address: strings.TrimPrefix(st.NodeInfo.ListenAddr, "tcp://"), At: time.Now().Unix(), Nonce: hex.EncodeToString(nonce), Height: st.SyncInfo.LatestBlockHeight, LastBlock: st.SyncInfo.LatestBlockTime.Unix(), CatchingUp: st.SyncInfo.CatchingUp, Peers: map[string]bool{}}
	for _, p := range netinfo.Peers {
		id := string(p.NodeInfo.ID())
		if !validID(id) {
			return Observation{}, errors.New("invalid peer ID")
		}
		if !skip[id] {
			if prev, exists := o.Peers[id]; exists && prev != p.IsOutbound {
				return Observation{}, errors.New("conflicting peer direction")
			}
			o.Peers[id] = p.IsOutbound
		}
	}
	return o, nil
}
func ask(ctx context.Context, client *http.Client, endpoint string, key *p2p.NodeKey, o Observation) (signedReply, error) {
	uri, pub, err := Endpoint(endpoint)
	if err != nil {
		return signedReply{}, err
	}
	sig, err := key.PrivKey.Sign(message("observation", o))
	if err != nil {
		return signedReply{}, err
	}
	data, _ := json.Marshal(request{o, key.PrivKey.PubKey().Bytes(), sig})
	req, err := http.NewRequestWithContext(ctx, "POST", uri, bytes.NewReader(data))
	if err != nil {
		return signedReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return signedReply{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return signedReply{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var s signedReply
	data, err = io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &s) != nil || !s.valid(pub, o, time.Now()) || s.Reply.Version != 1 {
		return s, errors.New("invalid witness proof")
	}
	return s, nil
}

// LocalRoutes holds the operator's private routes for rigs whose router cannot loop back through its WAN port.
func LocalRoutes(value string) (map[string]netip.AddrPort, error) {
	routes := make(map[string]netip.AddrPort)
	if value == "" {
		return routes, nil
	}
	for _, peer := range strings.Split(value, ",") {
		id, endpoint, ok := strings.Cut(peer, "@")
		addr, err := netip.ParseAddrPort(endpoint)
		if !ok || !validID(id) || err != nil || !addr.Addr().IsPrivate() || addr.Addr().Zone() != "" || addr.Port() < 1024 || len(routes) >= MaxPeers {
			return nil, errors.New("invalid private peer route")
		}
		if _, ok := routes[id]; ok {
			return nil, errors.New("duplicate private peer route")
		}
		routes[id] = addr
	}
	return routes, nil
}

func missingPeers(o Observation, entries []Entry, now int64, initiatorOnly bool, limit int, routes map[string]netip.AddrPort) []string {
	// Keep at least half the outbound capacity for PEX. Count connected outbound peers across rounds.
	budget := min(4, limit/2)
	for _, out := range o.Peers {
		if out {
			budget--
		}
	}
	var peers []string
	for _, e := range entries {
		addr, err := netip.ParseAddrPort(e.Address)
		if err != nil || !PublicIP(addr.Addr()) || addr.Port() < 1024 || !validID(e.ID) || e.ID == o.ID || (initiatorOnly && o.ID > e.ID) || e.Expires <= now || e.Expires > now+lifetime {
			continue
		}
		if _, ok := o.Peers[e.ID]; ok {
			continue
		}
		if len(peers) >= budget {
			break
		}
		endpoint := e.Address
		if local, ok := routes[e.ID]; ok {
			endpoint = local.String()
		}
		peers = append(peers, e.ID+"@"+endpoint)
	}
	return peers
}

// A dual-stack witness must see the address family of the advertised peer port.
func witnessFamily(address string) string {
	addr, err := netip.ParseAddrPort(address)
	if err != nil {
		return "tcp"
	}
	if addr.Addr().Unmap().Is4() {
		return "tcp4"
	}
	return "tcp6"
}

func witnessClient(network string, pub ed25519.PubKey) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = identityTLS(pub)
	dialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, _ string, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{Transport: transport, Timeout: 9 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Run keeps RPC peer management inside the process. The HTTP RPC keeps its unsafe methods disabled.
func Run(ctx context.Context, node LocalNode, key *p2p.NodeKey, witnesses, privateIDs []string, path string, limit int, routes map[string]netip.AddrPort, manual string, log func(string)) {
	clients := map[string]*http.Client{}
	for _, endpoint := range witnesses {
		_, pub, err := Endpoint(endpoint)
		if err != nil {
			continue
		}
		for _, family := range []string{"tcp", "tcp4", "tcp6"} {
			client := witnessClient(family, pub)
			clients[family+" "+endpoint] = client
			defer client.CloseIdleConnections()
		}
	}
	cache := readProofs(path + ".proofs")

	for ctx.Err() == nil {
		o, err := observe(ctx, node, key, witnesses)
		result := Result{Relayed: os.Getenv("DENDRA_P2P_RELAY") == "on", Process: "RPC unavailable", Inbound: "not measured", Checked: time.Now().Unix()}
		if err == nil {

			o.Address = candidateAddress(manual, time.Now())
			for _, id := range privateIDs {
				delete(o.Peers, id)
			}
			result.Process = "running"
			if o.CatchingUp {
				result.Process = "catching up"
			}
			result.Height = &o.Height
			result.Incoming, result.Outgoing = new(int), new(int)
			result.LastBlock = &o.LastBlock
			for _, out := range o.Peers {
				if out {
					(*result.Outgoing)++
				} else {
					(*result.Incoming)++
				}
			}
			result.Witnesses = map[string]string{}
			entries := map[string]Entry{}
			for _, endpoint := range witnesses {
				uri, pub, e := Endpoint(endpoint)
				if e != nil {
					continue
				}
				response, e := ask(ctx, clients[witnessFamily(o.Address)+" "+endpoint], endpoint, key, o)
				if e == nil {
					cache[endpoint] = response
					result.Witnesses[uri] = response.Reply.State
				} else {
					result.Witnesses[uri] = "witness unavailable"
				}
				old := cache[endpoint]
				p := old.Reply
				if p.Request.ID != o.ID || p.Request.Chain != o.Chain || p.Version != 1 || !pub.VerifySignature(message("reply", p), old.Signature) {
					continue
				}
				if old.valid(pub, p.Request, time.Now()) {
					for _, entry := range p.Directory {
						if entry.Expires > entries[entry.ID].Expires {
							entries[entry.ID] = entry
						}
					}
				}
				if p.Request.Address != o.Address {
					continue
				}
				state := p.State
				if p.Expires <= time.Now().Unix() {
					state = "proof expired"
				}
				if result.Inbound == Verified || (result.Inbound != "not measured" && state != "verified reachable" && result.ProofTime >= p.Issued) {
					continue
				}
				result.Inbound, result.ProofTime, result.ProofExpires = state, p.Issued, p.Expires
			}
			list := make([]Entry, 0, len(entries))
			for _, id := range privateIDs {
				delete(entries, id)
			}
			for _, entry := range entries {
				list = append(list, entry)
			}
			// Prefer explicit LAN routes when the outbound budget is small.
			sort.SliceStable(list, func(i, j int) bool { _, a := routes[list[i].ID]; _, b := routes[list[j].ID]; return a && !b })
			var missing []string
			if len(list) > 0 {
				// Witness requests take time. Count all live connections immediately before dialing.
				info, err := node.NetInfo(ctx)
				if err == nil {
					local := o
					local.Peers = make(map[string]bool, len(info.Peers))
					for _, peer := range info.Peers {
						local.Peers[string(peer.NodeInfo.ID())] = peer.IsOutbound
					}
					missing = missingPeers(local, list, time.Now().Unix(), result.Inbound == Verified, limit, routes)
				}
			}
			if len(missing) > 0 {
				if _, err := node.DialPeers(ctx, missing, false, false, false); err != nil {
					log(err.Error())
				}
			}
			if len(cache) > 0 {
				if err := writeState(path+".proofs", cache); err != nil {
					log(err.Error())
				}
			}
			now := time.Now()
			candidate := candidateAddress(manual, now)
			if candidate != o.Address {
				result.Inbound, result.ProofTime, result.ProofExpires = "not measured", 0, 0
			}
			if len(witnesses) > 0 {
				selected, err := confirmedAnnouncement(ctx, path, cache, witnesses, o.ID, o.Chain, candidate, now)
				if err != nil {
					log(err.Error())
				}
				result.Address, result.AnnouncementStatus, result.AnnouncementExpires = selected.address, selected.status, selected.until
				if result.Inbound == Verified && selected.status != "current callback" {
					result.Inbound, result.ProofTime, result.ProofExpires = "not measured", 0, 0
				}
			} else {
				result.Address = candidate
			}
		}
		if err := writeState(path, result); err != nil {
			log(err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}
func writeState(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".mesh-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	e := f.Close()
	if err != nil {
		return err
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

// RouterAddress reads a fresh candidate supplied by the host.
func RouterAddress(path string, now time.Time) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", os.IsNotExist(err)
	}
	var r struct {
		Address string `json:"external_address"`
		At      int64  `json:"checked_at"`
		State   string `json:"state"`
	}
	if json.Unmarshal(data, &r) != nil {
		return "", false
	}
	if r.At <= now.Unix()-180 || r.At > now.Unix()+15 || (r.State != "mapped" && r.State != "direct") {
		return "", true
	}
	addr, err := netip.ParseAddrPort(r.Address)
	if err != nil || !PublicIP(addr.Addr()) || addr.Port() < 1024 {
		return "", false
	}
	return r.Address, true
}
