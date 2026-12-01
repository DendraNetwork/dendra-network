package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// nodeTrustLag is how far below the servers' lowest head the trust point of a state sync sits: the value of
// deploy/join.sh (STATESYNC_TRUST_LAG_BLOCKS), an order of magnitude owned as such. With snapshots every
// nodeSnapshotInterval blocks (half the lag), the trust point sits below the newest snapshot a synced peer offers,
// so that the light client verifies forward from it, far inside the trust period.
const nodeTrustLag = 1000

// The bounds of the documents a trust point is read from: a status, and a block, which carries its transactions.
const (
	trustStatusBound = 1 << 20
	trustBlockBound  = 16 << 20
)

// The outcomes of a trust point: three answers, never two (deploy/join.sh::statesync_trust_point). agree: every
// server, on two hosts at least, served the same block over TLS. none: no server is named, they stand on one host, or
// the chain is not longer than the lag; the node replays from the genesis. unknown: a server that did not answer or a document that does not
// read; an unanswered question is never an agreement, and node-init stops so that a later start asks again. refused:
// a server of another network, or two servers that disagree; the anchors contradict each other.
const (
	trustAgree   = "agree"
	trustNone    = "none"
	trustUnknown = "unknown"
	trustRefused = "refused"
)

var (
	upperHash = regexp.MustCompile(`^[0-9A-F]{64}$`)
	// trustServer is a server of a trust point as deploy/join.sh (SS_RPC_RE) takes one: https, a host, an optional
	// port and path, no query, no user, no trailing slash.
	trustServer = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~-]+)*$`)
)

// trustPoint is the pair a state sync starts from, and the servers that served it.
type trustPoint struct {
	Height  uint64   `json:"trust_height"`
	Hash    string   `json:"trust_hash"`
	Servers []string `json:"rpc_servers"`
}

// deriveTrust reads the trust point of a state sync from servers (the network file's statesync_rpc: https URLs of
// CometBFT RPCs), never from network-info.txt. get reads one https URL with its bound. Every server is asked, even
// after a bad answer: a refusal anywhere outranks an unknown elsewhere. It answers the outcome, why, and on agree the
// point.
func deriveTrust(servers []string, chainID string, lag uint64, get func(url string, limit int64) ([]byte, error)) (string, string, *trustPoint) {
	var list []string
	seen := map[string]bool{}
	for _, s := range servers {
		s = strings.TrimRight(s, "/")
		if !seen[s] {
			seen[s] = true
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return trustNone, "the network file names no statesync_rpc server", nil
	}
	hosts := map[string]bool{}
	for _, srv := range list {
		if !trustServer.MatchString(srv) {
			return trustRefused, srv + " is not an https URL of a host and a path", nil
		}
		hosts[trustHost(srv)] = true
	}
	// A trust point one host serves is that host's word alone: a light client started from a forged hash follows the
	// fork it names. Two hosts must agree, or the node replays from the genesis, which checks every block itself.
	if len(hosts) < 2 {
		return trustNone, fmt.Sprintf("the network file names %d statesync_rpc host, and a trust point needs two that agree: the node replays from the genesis", len(hosts)), nil
	}
	var head uint64
	unknown, refused := "", ""
	for _, srv := range list {
		b, err := get(srv+"/status", trustStatusBound)
		if err != nil {
			unknown = firstOf(unknown, fmt.Sprintf("%s/status did not answer over TLS (%v)", srv, err))
			continue
		}
		net, h, ok := statusHead(b)
		if !ok {
			unknown = firstOf(unknown, srv+"/status is not a readable status document")
			continue
		}
		if net != chainID {
			refused = firstOf(refused, fmt.Sprintf("%s serves the network %q, not %q", srv, net, chainID))
			continue
		}
		// A head of zero is a server that holds no block yet, not a young chain: the record a replay writes is never
		// asked again, so such an answer is unknown and the next start asks once more.
		if h == 0 {
			unknown = firstOf(unknown, srv+"/status holds no block yet")
			continue
		}
		if head == 0 || h < head {
			head = h
		}
	}
	if refused != "" {
		return trustRefused, refused, nil
	}
	if unknown != "" {
		return trustUnknown, unknown, nil
	}
	if head <= lag {
		return trustNone, fmt.Sprintf("the servers' head (%d) is not above the trust lag (%d blocks): the node replays from the genesis, a short replay", head, lag), nil
	}
	height := head - lag
	first := ""
	for _, srv := range list {
		b, err := get(srv+"/block?height="+strconv.FormatUint(height, 10), trustBlockBound)
		if err != nil {
			unknown = firstOf(unknown, fmt.Sprintf("%s did not serve block %d over TLS (%v)", srv, height, err))
			continue
		}
		h, hash, ok := blockHash(b)
		if !ok {
			unknown = firstOf(unknown, fmt.Sprintf("%s/block?height=%d is not a readable block document", srv, height))
			continue
		}
		if h != height {
			unknown = firstOf(unknown, fmt.Sprintf("%s served block %d when %d was asked", srv, h, height))
			continue
		}
		if first == "" {
			first = hash
		} else if hash != first {
			refused = firstOf(refused, fmt.Sprintf("the servers disagree on block %d: %s, and %s from %s", height, first, hash, srv))
		}
	}
	if refused != "" {
		return trustRefused, refused, nil
	}
	if unknown != "" {
		return trustUnknown, unknown, nil
	}
	why := fmt.Sprintf("the %d servers of the network file, on %d hosts, served the same block %d over TLS", len(list), len(hosts), height)
	return trustAgree, why, &trustPoint{Height: height, Hash: first, Servers: list}
}

// trustHost is the host of a server trustServer accepted, in lower case: two paths or two ports of one host are one
// witness.
func trustHost(srv string) string {
	h := strings.TrimPrefix(srv, "https://")
	if i := strings.IndexAny(h, ":/"); i >= 0 {
		h = h[:i]
	}
	return strings.ToLower(h)
}

func firstOf(held, next string) string {
	if held != "" {
		return held
	}
	return next
}

// rpcResult is the result of a JSON-RPC answer, or the document itself when it carries no envelope.
func rpcResult(b []byte) wire.Object {
	d, err := wire.Parse(b)
	if err != nil {
		return nil
	}
	if r := wire.Obj(d["result"]); r != nil {
		return r
	}
	return d
}

// statusHead reads a /status document: its network and its newest height, digits only (an omitted height is not
// read as zero here: a head of zero gives no trust point, and says nothing of the server).
func statusHead(b []byte) (string, uint64, bool) {
	d := rpcResult(b)
	info, sync := wire.Obj(d["node_info"]), wire.Obj(d["sync_info"])
	if info == nil || sync == nil {
		return "", 0, false
	}
	net := wire.Text(info["network"])
	h, ok := wire.UintValue(sync["latest_block_height"])
	if net == "" || strings.ContainsAny(net, " \t\r\n") || !ok {
		return "", 0, false
	}
	return net, h, true
}

// blockHash reads a /block document: the height of its header and the hash of block_id, never another `hash` of the
// document (last_block_id and every part-set header carry one too).
func blockHash(b []byte) (uint64, string, bool) {
	d := rpcResult(b)
	block, id := wire.Obj(d["block"]), wire.Obj(d["block_id"])
	header := wire.Obj(block["header"])
	if header == nil || id == nil {
		return 0, "", false
	}
	h, ok := wire.UintValue(header["height"])
	hash := strings.ToUpper(wire.Text(id["hash"]))
	if !ok || !upperHash.MatchString(hash) {
		return 0, "", false
	}
	return h, hash, true
}
