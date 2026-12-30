package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	dbm "github.com/cometbft/cometbft-db"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	db "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	snapshottypes "github.com/cosmos/cosmos-sdk/store/v2/snapshots/types"
)

// The release signer pins the entire archive before the SDK opens it.
// Comet commits only part of the consensus parameters in the block header.
type releasePoint struct {
	Priorities [3]string             `json:"proposer_priority_hashes"`
	Chain      string                `json:"chain_id"`
	Genesis    string                `json:"genesis_sha256"`
	Height     int64                 `json:"height"`
	Hash       string                `json:"hash"`
	Snapshot   int64                 `json:"snapshot_height"`
	Size       int64                 `json:"archive_bytes"`
	Digest     string                `json:"archive_sha256"`
	Params     types.ConsensusParams `json:"consensus_params"`
	Life       int64                 `json:"trust_seconds"`
}

type snapshotSource struct {
	expires time.Time
	signers string
	client  *http.Client
	restore func(dir, file string, height int64) error
}

func (h *nodeHome) releasePoint(server string, floor uint64) (releasePoint, error) {
	var p releasePoint
	n := h.network
	name := n.Name + "-checkpoint"
	url := server + "/snapshots/" + name + ".conf"
	data, err := h.get(url, 64<<10)
	if err != nil {
		return p, fmt.Errorf("%s: %w", url, err)
	}
	sig, err := h.get(url+netsig.SigSuffix, netsig.MaxSigBytes)
	if err != nil {
		return p, fmt.Errorf("checkpoint signature: %w", err)
	}
	signers, err := os.ReadFile(h.snapshot.signers)
	if err != nil {
		return p, err
	}
	if _, err = netsig.Verify(signers, name, data, sig); err != nil {
		return p, err
	}
	return parsePoint(data, n.ChainID, n.GenesisSHA256, floor)
}

const archiveBound = 512 << 20

func parsePoint(data []byte, chain, genesis string, floor uint64) (releasePoint, error) {
	var p releasePoint
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	// Require every field, including zero-valued consensus settings.
	canonical, _ := json.Marshal(p)
	if !bytes.Equal(bytes.TrimSpace(data), canonical) || p.Chain != chain || p.Genesis != genesis {
		return p, fmt.Errorf("read checkpoint for %q (%s), expected canonical fields for %q (%s)", p.Chain, p.Genesis, chain, genesis)
	}
	if p.Height <= 0 || p.Height > p.Snapshot || p.Snapshot > math.MaxInt64-3 || uint64(p.Height) < floor || !upperHash.MatchString(p.Hash) {
		return p, fmt.Errorf("read checkpoint %d/%s and snapshot %d, expected a block from %d through the snapshot with a 64-digit hash", p.Height, p.Hash, p.Snapshot, max(1, floor))
	}
	if p.Size <= 0 || p.Size > archiveBound || !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(p.Digest) {
		return p, fmt.Errorf("archive size %d and digest %q, expected 1 to %d bytes and a SHA-256 digest", p.Size, p.Digest, archiveBound)
	}
	if limit := int64(maxCheckpointLife / time.Second); p.Life <= 0 || p.Life > limit {
		return p, fmt.Errorf("read a trust period of %d s, expected 1 to %d", p.Life, limit)
	}
	return p, p.Params.ValidateBasic()
}

// A cut in the ordinary transfer switches to one MiB ranges. Keep the
// prefix on the volume across interruptions and recheck all bytes on reuse.
func (s snapshotSource) download(dir, server string, p releasePoint) (string, error) {
	path := filepath.Join(dir, p.Digest+".part")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	failures := 0
	for attempt := 0; offset < p.Size && attempt < 520; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", server+"/snapshots/"+p.Digest+".tar.gz", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept-Encoding", "identity")
		partial := offset > 0 || attempt > 0
		end := p.Size - 1
		if partial {
			end = min(end, offset+(1<<20)-1)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
		}
		resp, err := s.client.Do(req)
		if err != nil {
			failures++
			if failures >= 3 || ctx.Err() != nil {
				return "", err
			}
			continue
		}
		want := fmt.Sprintf("bytes %d-%d/%d", offset, end, p.Size)
		if partial && (resp.StatusCode != 206 || resp.Header.Get("Content-Range") != want) || !partial && resp.StatusCode != 200 {
			resp.Body.Close()
			return "", fmt.Errorf("HTTP %d with range %q, expected the archive or %s", resp.StatusCode, resp.Header.Get("Content-Range"), want)
		}
		n, e := io.Copy(f, io.LimitReader(resp.Body, end-offset+2))
		resp.Body.Close()
		offset += n
		if offset > end+1 {
			os.Remove(path)
		}
		if offset > end+1 || partial && n == 0 {
			return "", fmt.Errorf("read through byte %d, expected %s", offset-1, want)
		}
		if e != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	if offset != p.Size {
		if offset > p.Size {
			os.Remove(path)
		}
		return "", fmt.Errorf("received %d bytes, expected %d", offset, p.Size)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	sum := sha256.New()
	if _, err = io.Copy(sum, f); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != p.Digest {
		os.Remove(path)
		return "", fmt.Errorf("archive digest %s, expected %s", got, p.Digest)
	}
	return path, nil
}

func restoreSnapshot(dir, file string, height int64) error {
	runner, err := chaincli.NewRunner()
	if err != nil {
		return err
	}
	for _, args := range [][]string{{"snapshots", "load", file}, {"snapshots", "restore", strconv.FormatInt(height, 10), fmt.Sprint(snapshottypes.CurrentFormat)}} {
		_, stderr, err := runner.Run("", append(args, "--home", dir)...)
		if err != nil {
			return fmt.Errorf("snapshot %s failed: %s", args[1], chaincli.Cause(err, stderr))
		}
	}
	return nil
}

func bootstrapSnapshot(dir string, state sm.State, commit *types.Commit) error {
	data := filepath.Join(dir, "data")
	app, err := db.NewDB("application", db.GoLevelDBBackend, data)
	if err != nil {
		return err
	}
	defer app.Close()
	height := rootmulti.GetLatestVersion(app)
	if height != state.LastBlockHeight {
		return fmt.Errorf("restored height %d, expected %d", height, state.LastBlockHeight)
	}
	info, err := rootmulti.NewStore(app, log.NewNopLogger()).GetCommitInfo(height)
	if err != nil {
		return err
	}
	if info.Version != height || !bytes.Equal(info.Hash(), state.AppHash) {
		return fmt.Errorf("restored root %X at %d, expected %X from block %d", info.Hash(), info.Version, state.AppHash, height+1)
	}
	stateDB, err := dbm.NewDB("state", dbm.GoLevelDBBackend, data)
	if err != nil {
		return err
	}
	states := sm.NewStore(stateDB, sm.StoreOptions{})
	defer states.Close()
	blocks, err := dbm.NewDB("blockstore", dbm.GoLevelDBBackend, data)
	if err != nil {
		return err
	}
	blockStore := store.NewBlockStore(blocks)
	defer blockStore.Close()
	if err = states.Bootstrap(state); err != nil {
		return err
	}
	if err = blockStore.SaveSeenCommit(height, commit); err != nil {
		return err
	}
	return states.SetOfflineStateSyncHeight(height)
}

// dropLeftovers clears what an interrupted arrival left: its staging copies, and the start of another archive. The home
// has no record yet, so nothing refers to them. Every other file stays.
func (h *nodeHome) dropLeftovers(keep string) {
	entries, _ := os.ReadDir(h.home)
	for _, e := range entries {
		if name := e.Name(); e.IsDir() && stagingName.MatchString(name) || e.Type().IsRegular() && archivePart.MatchString(name) && name != keep {
			_ = os.RemoveAll(filepath.Join(h.home, name))
		}
	}
}

func (h *nodeHome) stageSnapshot(floor uint64, genesis []byte) (string, error) {
	server := h.network.StateSyncRPC[0]
	p, err := h.releasePoint(server, floor)
	if err != nil {
		return "", err
	}
	return h.stagePoint(server, p, genesis)
}

func (h *nodeHome) stagePoint(server string, p releasePoint, genesis []byte) (string, error) {
	gen, err := wire.Parse(genesis)
	initial, ok := wire.UintValue(gen["initial_height"])
	if err != nil || !ok || initial != 1 {
		return "", fmt.Errorf("genesis starts at %v, expected height 1", gen["initial_height"])
	}
	proof := headerProof{server, h.network.ChainID, h.get, 64, time.Now(), time.Duration(p.Life) * time.Second}
	state, commit, expiry, err := proof.verify(p)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(h.home, 0700); err != nil {
		return "", err
	}
	h.dropLeftovers(p.Digest + ".part")
	archive, err := h.snapshot.download(h.home, server, p)
	if err != nil {
		return "", err
	}
	defer os.Remove(archive)
	dir, err := os.MkdirTemp(h.home, ".snapshot-")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	if err = os.MkdirAll(filepath.Join(dir, "config"), 0700); err != nil {
		return "", err
	}
	if err = wire.PrivateWrite(filepath.Join(dir, "config", "genesis.json"), genesis); err != nil {
		return "", err
	}
	if err = h.snapshot.restore(dir, archive, p.Snapshot); err != nil {
		return "", err
	}
	if err = bootstrapSnapshot(dir, state, commit); err != nil {
		return "", err
	}
	if !time.Now().Before(expiry) {
		return "", fmt.Errorf("checkpoint expired at %s, expected a current point", expiry)
	}
	// Only the freshly created SDK import directory holds a duplicate copy.
	if err = os.RemoveAll(filepath.Join(dir, "data", "snapshots")); err != nil {
		return "", err
	}
	keep = true
	h.snapshot.expires = expiry
	h.say("checkpoint expires at %s (%.2f days remaining)", expiry.UTC().Format(time.RFC3339Nano), time.Until(expiry).Hours()/24)
	h.say("verified the state at block %d against the signed header at %d", p.Snapshot, p.Snapshot+1)
	return filepath.Base(dir), nil
}

var (
	stagingName = regexp.MustCompile(`^\.snapshot-[0-9]+$`)
	archivePart = regexp.MustCompile(`^[0-9a-f]{64}\.part$`)
)

var snapshotDatabases = [...]string{"application.db", "state.db", "blockstore.db"}

// The record precedes the three renames. A power cut can leave any prefix
// installed. Only the verified staging directory can supply the rest.
func (h *nodeHome) finishSnapshot(record string, r *nodeRecord) error {
	if !stagingName.MatchString(r.Pending) || r.Arrival != "verified snapshot" || r.Trust != nil {
		return fmt.Errorf("unexpected pending snapshot %q, check %s", r.Pending, record)
	}
	data := filepath.Join(h.home, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		return err
	}
	dir := filepath.Join(h.home, r.Pending)
	for _, name := range snapshotDatabases {
		src, dst := filepath.Join(dir, "data", name), filepath.Join(data, name)
		if _, err := os.Lstat(src); os.IsNotExist(err) {
			if fi, e := os.Lstat(dst); e == nil && fi.IsDir() {
				continue
			}
			return fmt.Errorf("missing verified %s, check %s", name, record)
		}
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			return fmt.Errorf("%s already exists, expected a fresh home. Check %s", dst, record)
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	r.Pending = ""
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := wire.PrivateWrite(record, append(b, '\n')); err != nil {
		return err
	}
	// The home no longer refers to the staging copy. One that cannot be removed only takes room.
	_ = os.RemoveAll(dir)
	return nil
}
