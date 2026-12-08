//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

var checkNames = map[string]string{
	"C1": "Node RPC", "C2": "Node synchronization", "C3": "Registration and signing",
	"C4": "Availability proofs", "C5": "Work queue", "C7": "Inference engine",
	"C8": "Capacity report", "C9": "Miner processes", "C10": "Judge engine",
	"C11": "Judge seat", "C12": "Judge memory",
}

var sampleTiming = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,128}: ([0-9]{1,5}) token\(s\) in ([0-9]{1,4}\.[0-9]) s;`)

func (i *installation) selfTest(ctx context.Context, t target, verb string) (string, error) {
	if t.State != "running" {
		return "", errors.New("start this slot before running the test")
	}
	d := i.doc(ctx, t.CID, minerBin, "status", "--json")
	id := word(value(d, "blocks", "identity", "id"))
	if id == "" || value(d, "schema") != "1" {
		return "", errors.New("the miner identity could not be read")
	}
	args := []string{"exec", t.CID, minerBin, "selftest", "--json", "--no-write", "--deadline-s", "20"}
	want := "C7,C10"
	if verb == "health-check" {
		want = "C1,C2,C3,C4,C5,C8,C9,C11,C12"
		args = append(args, "--quick", "--height-wait", "12")
	}
	raw, err := i.run(ctx, append(args, "--only", want, "--id", id)...)
	rc := 0
	if err != nil {
		var exit interface{ ExitCode() int }
		if !errors.As(err, &exit) || (exit.ExitCode() != 1 && exit.ExitCode() != 3) {
			return "", errors.New("the test did not return a reading. Check whether another test is running")
		}
		rc = exit.ExitCode()
	}
	d = decode(raw)
	if value(d, "schema") != "1" || d["tool"] != "dendra-miner selftest" || d["miner_id"] != id || value(d, "rc") != strconv.Itoa(rc) {
		return "", errors.New("the test returned an unreadable report")
	}
	var lines []string
	seen := map[string]bool{}
	checks, _ := d["checks"].([]any)
	for _, entry := range checks {
		check, _ := entry.(map[string]any)
		id := value(check, "id")
		label := checkNames[id]
		state := map[string]string{"ok": "Passed", "ko": "Failed", "unmeasured": "Unmeasured"}[value(check, "state")]
		if label == "" || state == "" || seen[id] || !strings.Contains(","+want+",", ","+id+",") {
			return "", errors.New("the test returned an unreadable report")
		}
		seen[id] = true
		line := label + ": " + state + "."
		if id == "C7" && state == "Passed" {
			if m := sampleTiming.FindStringSubmatch(value(check, "measured")); m != nil {
				line += fmt.Sprintf(" Sample answer: %s tokens in %s seconds.", m[1], m[2])
			}
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "No checks were measured for this slot.", nil
	}
	return strings.Join(lines, "\n"), nil
}

func (i *installation) reachability(ctx context.Context, t target) (string, error) {
	root := t
	if t.Slot != 0 {
		var err error
		root, err = i.target(ctx, 0)
		if err != nil {
			return "", err
		}
	}
	switch root.Env["DENDRA_NODE_MODE"] {
	case "off":
		return "This rig uses a remote RPC. There is no local node peer port to test.", nil
	case "on":
		if root.State != "running" {
			return "", errors.New("start slot 0 to reach the local node")
		}
	default:
		return "", errors.New("the node install mode could not be read")
	}
	peers := i.doc(ctx, root.CID, minerBin, "app-peers")
	in, inOK := wire.UintValue(peers["incoming"])
	out, outOK := wire.UintValue(peers["outgoing"])
	if !inOK || !outOK {
		return "", errors.New("the local node did not report its peers")
	}
	d := i.doc(ctx, root.CID, minerBin, "status", "--json")
	state := value(d, "blocks", "p2p", "inbound_status")
	now := time.Now()
	until, _ := strconv.ParseInt(value(d, "blocks", "p2p", "proof_expires"), 10, 64)
	reading := "No inbound peers were observed. Outside reachability is unconfirmed."
	if in > 0 {
		reading = "Peers have connected to this node. Outside reachability is unconfirmed."
	}
	if value(d, "schema") == "1" && recent(value(d, "blocks", "p2p", "checked_at"), now, 3*time.Minute) && until > now.Unix() {
		switch state {
		case "verified reachable":
			reading = "An outside peer verified that it could reach the node."
		case "outbound only":
			reading = "The outside callback could not connect. Check the router's forwarding rule for the node peer port."
		}
	}
	return fmt.Sprintf("%s\nInbound peers: %d. Outbound peers: %d.", reading, in, out), nil
}

// WritePeerCounts reads the node's RPC inside the installed slot 0 container.
func WritePeerCounts(w io.Writer) error {
	raw, code, err := wire.NetworkJSON("GET", "http://127.0.0.1:26657/net_info", nil, nil, 4*time.Second, 1<<20)
	if err != nil || code != 200 {
		return errors.New("the local node did not report its peers")
	}
	return writePeerCounts(w, raw)
}

func writePeerCounts(w io.Writer, raw []byte) error {
	d := decode(raw)
	result, ok := d["result"].(map[string]any)
	n, counted := wire.UintValue(result["n_peers"])
	list, listed := result["peers"].([]any)
	if d["error"] != nil || !ok || !counted || uint64(len(list)) != n || (!listed && (n != 0 || result["peers"] != nil)) {
		return errors.New("the node's peer list is unreadable")
	}
	var outgoing uint64
	for _, row := range list {
		peer, _ := row.(map[string]any)
		direction, ok := peer["is_outbound"].(bool)
		if !ok {
			return errors.New("the node's peer direction is unreadable")
		}
		if direction {
			outgoing++
		}
	}
	return json.NewEncoder(w).Encode(map[string]uint64{"incoming": n - outgoing, "outgoing": outgoing})
}
