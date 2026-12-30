package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
)

var registeredPlanName = regexp.MustCompile(`^epoch-([1-9][0-9]*)(-[a-z0-9]+)+$`)

// The signed image contains the plan names from the tree that built dendrad.
// A new home on an upgraded binary needs a trust point after its last migration.
func imageReplayFloor(node string) (uint64, error) {
	return replayFloorAt(node, "/app/built-for")
}

func replayFloorAt(node, dir string) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(dir, "upgrade-plans"))
	if err != nil {
		return 0, err
	}
	epoch := kit.Version(filepath.Join(dir, "CONSENSUS_EPOCH"))
	if epoch == nil || *epoch == 0 {
		return 0, fmt.Errorf("unreadable image epoch")
	}
	return registeredReplayFloor(string(b), *epoch, func(plan string) (uint64, error) {
		r := chaincli.Runner{}
		out, _, err := r.Run("", "query", "upgrade", "applied", "--output", "json", "--node", node, "--", plan)
		if err != nil {
			return 0, err
		}
		doc, err := parse([]byte(out))
		if err != nil {
			return 0, err
		}
		for k := range doc {
			if k != "height" {
				return 0, fmt.Errorf("unexpected applied plan field %q", k)
			}
		}
		h, ok := zeroUint(doc, "height")
		if !ok {
			return 0, fmt.Errorf("invalid applied height for %s", plan)
		}
		return h, nil
	})
}

func registeredReplayFloor(manifest string, epoch uint64, applied func(string) (uint64, error)) (uint64, error) {
	line, ok := strings.CutPrefix(strings.TrimSuffix(manifest, "\n"), "plans=")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return 0, fmt.Errorf("invalid registered plan manifest")
	}
	plans := strings.Fields(line)
	if len(plans) == 0 {
		return 0, nil
	}
	var highest uint64
	for _, plan := range plans {
		m := registeredPlanName.FindStringSubmatch(plan)
		if m == nil {
			return 0, fmt.Errorf("invalid registered plan %q", plan)
		}
		target, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil || target > epoch {
			return 0, fmt.Errorf("invalid epoch in %s", plan)
		}
		if target < epoch {
			continue
		}
		height, err := applied(plan)
		if err != nil {
			return 0, fmt.Errorf("read applied height of %s: %w", plan, err)
		}
		highest = max(highest, height)
	}
	if highest == 0 {
		return 0, fmt.Errorf("the network has applied no registered plan for this image epoch")
	}
	return highest, nil
}

// The host announces its last snapshot interval in network-info. This is a
// readiness signal. The independently agreed block hash remains the trust root.
func (h *nodeHome) checkPublishedSnapshot(floor uint64) error {
	info, err := h.get(h.network.ConfigURL, 128<<10)
	if err != nil {
		return fmt.Errorf("read the published snapshot height: %w", err)
	}
	var height uint64
	found := false
	for line := range strings.SplitSeq(string(info), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "STATESYNC_TRUST_HEIGHT=")
		if !ok {
			continue
		}
		if found {
			return fmt.Errorf("network-info repeats the snapshot height")
		}
		found = true
		height, err = strconv.ParseUint(value, 10, 63)
		if err != nil {
			return fmt.Errorf("unreadable published snapshot height")
		}
	}
	if height < floor {
		return fmt.Errorf("wait for a published snapshot at or after the migration at block %d (announced height %d)", floor, height)
	}
	return nil
}

// A read-only recovery probe in a verified node image, with no network or keys.
func init() {
	verbsWithoutNetwork["node-halt-record"] = true
	verbs["node-halt-record"] = func(args []string) int {
		if len(args) != 0 {
			return exitRefused
		}
		n, err := config.LoadNetwork(config.NetworkDir, "mainnet")
		if err == nil {
			err = checkHaltHome("/data/state", n)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitRefused
		}
		b, err := os.ReadFile("/data/state/data/upgrade-info.json")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitFailed
		}
		os.Stdout.Write(b)
		return 0
	}
}

func checkHaltHome(home string, network *config.Network) error {
	cfg := filepath.Join(home, "config")
	rec, err := readNodeRecord(filepath.Join(cfg, nodeRecordName))
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("the halted home has no preparation record")
	}
	h := nodeHome{network: network}
	return h.checkPrepared(cfg, rec)
}
