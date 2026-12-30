package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	core "github.com/cometbft/cometbft/rpc/core/types"
)

type checkpointRun func(...string) (string, error)

var snapshotRow = regexp.MustCompile(`^height: ([1-9][0-9]{0,17}) format: ([1-9][0-9]{0,8}) chunks: ([1-9][0-9]{0,8})$`)

// The SDK owns the live lock. Open only ordinary files below the snapshot
// root and let the SDK open its database only in the private copy.
func copySnapshotFile(root *os.Root, dir, name string, left *int64) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > *left {
		return fmt.Errorf("%s has mode %v and size %d, expected a regular file within %d bytes", name, info.Mode(), info.Size(), *left)
	}
	src, err := root.Open(name)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(src, info.Size()+1))
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if n != info.Size() {
		return fmt.Errorf("%s changed from %d to %d bytes during the copy", name, info.Size(), n)
	}
	*left -= n
	return closeErr
}

func dumpCheckpoint(src, work string, head, floor uint64, run checkpointRun) (int64, error) {
	root, err := os.OpenRoot(src)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	dir := filepath.Join(work, "data", "snapshots")
	if err = os.MkdirAll(filepath.Join(dir, "metadata.db"), 0700); err != nil {
		return 0, err
	}
	index, err := root.Open("metadata.db")
	if err != nil {
		return 0, err
	}
	names, err := index.Readdirnames(4097)
	index.Close()
	if err != nil || len(names) > 4096 {
		return 0, fmt.Errorf("read %d index files (%v), expected at most 4096", len(names), err)
	}
	left := int64(64 << 20)
	for _, name := range names {
		if err = copySnapshotFile(root, dir, filepath.Join("metadata.db", name), &left); err != nil {
			return 0, err
		}
	}
	rows, err := run("snapshots", "list", "--home", work)
	if err != nil {
		return 0, err
	}
	var height uint64
	var chunks int
	for _, line := range strings.Split(strings.TrimSpace(rows), "\n") {
		m := snapshotRow.FindStringSubmatch(line)
		if m == nil {
			return 0, fmt.Errorf("read %q, expected the snapshot height, format and chunk count", line)
		}
		h, _ := strconv.ParseUint(m[1], 10, 64)
		if m[2] == "3" && h > height && h+2 <= head && h >= floor {
			height = h
			chunks, _ = strconv.Atoi(m[3])
		}
	}
	if height == 0 || chunks > 4096 {
		return 0, fmt.Errorf("snapshot %d with %d chunks, expected format 3 with 1 to 4096 chunks at or above %d and two commits by %d", height, chunks, max(1, floor), head)
	}
	h := strconv.FormatUint(height, 10)
	if err = os.MkdirAll(filepath.Join(dir, h, "3"), 0700); err != nil {
		return 0, err
	}
	left = archiveBound
	for i := 0; i < chunks; i++ {
		if err = copySnapshotFile(root, dir, filepath.Join(h, "3", strconv.Itoa(i)), &left); err != nil {
			return 0, err
		}
	}
	_, err = run("snapshots", "dump", h, "3", "--home", work, "--output", filepath.Join(work, "dump"))
	return int64(height), err
}

func stakingPeriod(server string, run checkpointRun) (time.Duration, error) {
	raw, err := run("query", "staking", "params", "--node", server, "--output", "json")
	if err != nil {
		return 0, err
	}
	doc, err := wire.Parse([]byte(raw))
	if err != nil {
		return 0, err
	}
	value := wire.Text(wire.Obj(doc["params"])["unbonding_time"])
	d, err := time.ParseDuration(value)
	if err != nil || d < 24*time.Hour+time.Second {
		return 0, fmt.Errorf("read unbonding time %q, expected at least one day and one second", value)
	}
	return d, nil
}

func archiveInfo(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, io.LimitReader(f, archiveBound+1))
	if err != nil {
		return 0, "", err
	}
	if size < 1 || size > archiveBound {
		return 0, "", fmt.Errorf("read %d archive bytes, expected 1 to %d", size, archiveBound)
	}
	return size, fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func (h *nodeHome) localHead() (uint64, error) {
	server := h.network.StateSyncRPC[0]
	if !regexp.MustCompile(`^http://127[.]0[.]0[.]1:[1-9][0-9]{0,4}$`).MatchString(server) {
		return 0, fmt.Errorf("read %q, expected the local access node on 127.0.0.1", server)
	}
	status, err := h.get(server+"/status", trustStatusBound)
	if err != nil {
		return 0, err
	}
	_, head, ok := statusHead(status)
	if why := chaincli.LocalReady(status, h.network.ChainID, time.Now(), chaincli.NodeMaxLag); !ok || why != "" {
		return 0, fmt.Errorf("local node at %d: %s, expected a synced node on %s", head, why, h.network.ChainID)
	}
	return head, nil
}

// Comet only commits part of these settings. Recheck all fields on
// the local node after the import and again at publication.
func (h *nodeHome) confirmPoint(p releasePoint, archive string) error {
	head, err := h.localHead()
	if err != nil {
		return err
	}
	if head < uint64(p.Snapshot+2) {
		return fmt.Errorf("local head %d, expected at least %d", head, p.Snapshot+2)
	}
	v := headerProof{server: h.network.StateSyncRPC[0], get: h.get, budget: 1}
	var params core.ResultConsensusParams
	if err = v.rpc(fmt.Sprintf("/consensus_params?height=%d", p.Snapshot+1), &params); err != nil {
		return err
	}
	if params.BlockHeight != p.Snapshot+1 || !reflect.DeepEqual(params.ConsensusParams, p.Params) {
		return fmt.Errorf("read consensus parameters %+v at %d, expected %+v at %d", params.ConsensusParams, params.BlockHeight, p.Params, p.Snapshot+1)
	}
	size, digest, err := archiveInfo(archive)
	if err != nil {
		return err
	}
	if digest != p.Digest || size != p.Size {
		return fmt.Errorf("archive now has digest %s and size %d, expected %s and %d", digest, size, p.Digest, p.Size)
	}
	if !time.Now().Before(h.snapshot.expires) {
		return fmt.Errorf("point ended at %s, expected a current point", h.snapshot.expires)
	}
	return nil
}

func (h *nodeHome) produceCheckpoint(src, out string, genesis []byte, floor uint64, run checkpointRun) (err error) {
	n := h.network
	server := n.StateSyncRPC[0]
	name := n.Name + "-checkpoint"
	if _, err = netsig.Payload(n.Name, nil); err != nil {
		return err
	}
	head, err := h.localHead()
	if err != nil {
		return err
	}
	period, err := stakingPeriod(server, run)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(h.home, ".produce-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	height, err := dumpCheckpoint(src, work, head, floor, run)
	if err != nil {
		return err
	}
	dump := filepath.Join(work, "dump")
	size, digest, err := archiveInfo(dump)
	if err != nil {
		return err
	}
	p := releasePoint{Chain: n.ChainID, Genesis: n.GenesisSHA256, Height: height, Snapshot: height, Size: size, Digest: digest, Life: int64(min(period-24*time.Hour, maxCheckpointLife) / time.Second)}
	v := headerProof{server: server, chain: n.ChainID, get: h.get, budget: 64}
	for i := range p.Priorities {
		b, e := v.block(height + int64(i))
		if e != nil {
			return e
		}
		if i == 0 {
			p.Hash = fmt.Sprintf("%X", []byte(b.Hash()))
		}
		p.Priorities[i] = fmt.Sprintf("%X", b.ValidatorSet.ProposerPriorityHash())
	}
	var params core.ResultConsensusParams
	if err = v.rpc(fmt.Sprintf("/consensus_params?height=%d", height+1), &params); err != nil {
		return err
	}
	if params.BlockHeight != height+1 {
		return fmt.Errorf("read consensus parameters at %d, expected %d", params.BlockHeight, height+1)
	}
	p.Params = params.ConsensusParams
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ready := filepath.Join(work, "ready")
	if err = os.Mkdir(ready, 0700); err != nil {
		return err
	}
	file := name + ".conf"
	path := filepath.Join(ready, file)
	if err = os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	archive := filepath.Join(ready, digest+".tar.gz")
	if err = os.Rename(dump, archive); err != nil {
		return err
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return err
	}
	p, err = parsePoint(data, n.ChainID, n.GenesisSHA256, floor)
	if err != nil {
		return err
	}
	// Use the kit's preloaded archive path, including the digest, commit
	// signatures, restored root, Comet bootstrap and final expiry check.
	kit := *h
	kit.home = work
	if err = os.Link(archive, filepath.Join(work, p.Digest+".part")); err != nil {
		return err
	}
	if _, err = kit.stagePoint(server, p, genesis); err != nil {
		return err
	}
	after, err := stakingPeriod(server, run)
	if err != nil || after != period {
		return fmt.Errorf("read unbonding time %s (%v), expected unchanged %s", after, err, period)
	}
	if err = h.confirmPoint(p, archive); err != nil {
		return err
	}
	if err = os.Rename(ready, out); err != nil {
		return err
	}
	fmt.Fprintf(h.out, "Ready in %s. Sign there with the release key:\ndendra-updater network payload %s | ssh-keygen -Y sign -n dendra-network -f \"$RELEASE_KEY\" > %s.sig\n", out, file, file)
	return nil
}
