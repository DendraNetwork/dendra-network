package chaincli

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// NodeCheckEvery is how often the choice between this machine's node and the network's is read again (a chosen
// bound, not a measured one: a minute moves a miner to its own node soon after the sync ends, and back to the
// network's soon after its own stops, for one small local request).
const NodeCheckEvery = time.Minute

// NodeMaxLag is how old the newest block of this machine's node may be for the node to count as synced. CometBFT
// says catching_up=false once its block sync has ended, and keeps saying it when the node later loses its peers and
// stops: a node that has not moved for two minutes (24 blocks at 5 s) is behind, whatever the flag says. A clock of
// this machine ahead of the chain's makes a synced node look behind, and a clock behind it by more than the bound
// makes its blocks look dated ahead: either way the miner uses the network's node, the direction that costs nothing
// but a remote request.
const NodeMaxLag = 2 * time.Minute

// NodeStatusTimeout bounds one status reading of this machine's node; a query sent to it gets Timeout (runner.go).
const NodeStatusTimeout = 3 * time.Second

// nodeStatusBound bounds the status document of this machine's node.
const nodeStatusBound = 1 << 20

// NodeChoice is the node every call of this process goes to (R274): this machine's node (Local) while its status
// says it is synced, the network's (Remote, the declaration's node or the settings' node) otherwise. It is read
// again every Period at most, so a miner moves to its own node once the sync ends and back when it stops. A call
// made while a reading runs takes the last answer; before the first one, the network's node.
type NodeChoice struct {
	Local, Remote, ChainID string
	// Period is the delay between two readings; zero is NodeCheckEvery.
	Period time.Duration
	// Status reads Local's status document; nil is LocalStatus.
	Status func(local string) ([]byte, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Log receives one line each time the choice changes, and the first one.
	Log func(string)

	mu       sync.Mutex
	checked  time.Time
	useLocal bool
	probing  bool
	said     bool
}

// Node is the node a call made now goes to.
func (n *NodeChoice) Node() string {
	now := n.now()
	n.mu.Lock()
	period := n.Period
	if period <= 0 {
		period = NodeCheckEvery
	}
	due := !n.probing && (n.checked.IsZero() || now.Sub(n.checked) >= period || now.Before(n.checked))
	if !due {
		node := n.current()
		n.mu.Unlock()
		return node
	}
	n.probing = true
	n.mu.Unlock()

	read := n.Status
	if read == nil {
		read = LocalStatus
	}
	var why string
	if doc, err := read(n.Local); err == nil {
		why = LocalReady(doc, n.ChainID, now, NodeMaxLag)
	} else {
		why = "its status could not be read (" + err.Error() + ")"
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	n.probing = false
	n.checked = now
	changed := (why == "") != n.useLocal || !n.said
	n.useLocal = why == ""
	n.said = true
	if changed && n.Log != nil {
		if n.useLocal {
			n.Log(fmt.Sprintf("[node] using this machine's node %s: it is synced", n.Local))
		} else {
			n.Log(fmt.Sprintf("[node] using the network's node %s: this machine's node %s is not used yet, %s", n.Remote, n.Local, why))
		}
	}
	return n.current()
}

func (n *NodeChoice) current() string {
	if n.useLocal {
		return n.Local
	}
	return n.Remote
}

func (n *NodeChoice) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

// LocalReady reads the status document of this machine's node (the RPC's /status, inside its JSON-RPC envelope or
// not) and answers "" when the node may be used now, or why not: another network than chainID, a block sync under
// way (catching_up true, or not a JSON boolean: an absent flag is never read as synced), no block yet, or a newest
// block older than maxLag at now, or dated more than maxLag after it.
func LocalReady(doc []byte, chainID string, now time.Time, maxLag time.Duration) string {
	d, err := wire.Parse(doc)
	if err != nil {
		return "its status is not a JSON object"
	}
	_, why := syncedHeight(d, chainID, now, maxLag)
	return why
}

// syncedHeight checks the chain identity, sync state and block time before returning the height.
func syncedHeight(d wire.Object, chainID string, now time.Time, maxLag time.Duration) (uint64, string) {
	if r := wire.Obj(d["result"]); r != nil {
		d = r
	}
	info, sync := wire.Obj(d["node_info"]), wire.Obj(d["sync_info"])
	if info == nil || sync == nil {
		return 0, "its status carries no node_info and sync_info"
	}
	if net := wire.Text(info["network"]); net == "" || net != chainID {
		return 0, fmt.Sprintf("it serves the network %q, not %q", net, chainID)
	}
	catching, ok := sync["catching_up"].(bool)
	if !ok {
		return 0, "its status does not say whether it is catching up"
	}
	if catching {
		return 0, "it is catching up"
	}
	h, ok := wire.UintValue(sync["latest_block_height"])
	if !ok || h == 0 {
		return 0, "it has no block yet"
	}
	at, err := time.Parse(time.RFC3339Nano, wire.Text(sync["latest_block_time"]))
	if err != nil {
		return 0, "its newest block carries no readable time"
	}
	if lag := now.Sub(at); lag > maxLag {
		return 0, fmt.Sprintf("its newest block (height %d) is %s old", h, lag.Round(time.Second))
	}
	// A block dated further ahead than maxLag says nothing of the node's progress: this machine's clock runs behind,
	// and a node that stopped would look synced until the clock caught up. The network's node is used then.
	if ahead := at.Sub(now); ahead > maxLag {
		return 0, fmt.Sprintf("its newest block (height %d) is dated %s ahead of this machine's clock", h, ahead.Round(time.Second))
	}
	return h, ""
}

// LiveHeight retries a stale local status on the configured network RPC. The
// height drives a verdict deadline, so the final RPC must pass the same checks.
func (c *Chain) LiveHeight() (int64, error) {
	out, _, err := command("", true, append([]string{"status"}, c.NodeFlags()...)...)
	if err != nil {
		return 0, err
	}
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return 0, err
	}
	h, why := syncedHeight(d, c.ChainID, time.Now(), NodeMaxLag)
	if why != "" {
		return 0, errors.New(why)
	}
	if h > 0x7fffffffffffffff {
		return 0, errors.New("latest height out of range")
	}
	return int64(h), nil
}

// LocalStatus reads the status document of this machine's node over its RPC: tcp:// is the RPC's HTTP, to a
// loopback host only (wire.CheckTransport holds it), bounded in time and size.
func LocalStatus(local string) ([]byte, error) {
	u, err := url.Parse(local)
	if err != nil {
		return nil, err
	}
	if !wire.LocalHost(u.Hostname()) {
		return nil, errors.New("the local node requires a loopback host")
	}
	if u.Scheme == "tcp" {
		u.Scheme = "http"
	}
	b, code, err := wire.NetworkJSON("GET", u.JoinPath("status").String(), nil, nil, NodeStatusTimeout, nodeStatusBound)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("HTTP %d", code)
	}
	return b, nil
}

var choice atomic.Pointer[NodeChoice]

// Choose routes every call of Command that names the network's node (n.Remote) to n.Node(). nil stops the routing.
func Choose(n *NodeChoice) { choice.Store(n) }

// route is args with every --node that names n.Remote replaced by the node chosen now; args itself is not changed.
// A call that names another node, or none, is left as it is, and so is every argument after a "--" terminator,
// which is a positional value, never a flag.
func (n *NodeChoice) route(args []string) []string {
	if n == nil || n.Remote == "" {
		return args
	}
	var out []string
	node := ""
	pick := func() string {
		if node == "" {
			node = n.Node()
		}
		return node
	}
	for i, a := range args {
		if a == "--" {
			break
		}
		switch {
		case a == "--node" && i+1 < len(args) && args[i+1] == n.Remote:
			if out == nil {
				out = append([]string{}, args...)
			}
			out[i+1] = pick()
		case strings.HasPrefix(a, "--node=") && strings.TrimPrefix(a, "--node=") == n.Remote:
			if out == nil {
				out = append([]string{}, args...)
			}
			out[i] = "--node=" + pick()
		}
	}
	if out == nil {
		return args
	}
	return out
}
