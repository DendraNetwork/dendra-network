package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cjson "github.com/cometbft/cometbft/libs/json"
	proto "github.com/cometbft/cometbft/proto/tendermint/types"
	pv "github.com/cometbft/cometbft/proto/tendermint/version"
	core "github.com/cometbft/cometbft/rpc/core/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
	db "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	st "github.com/cosmos/cosmos-sdk/store/v2/types"
)

func snapshotStore(t *testing.T, dir, value string) []byte {
	t.Helper()
	d, err := db.NewDB("application", db.GoLevelDBBackend, filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := rootmulti.NewStore(d, log.NewNopLogger())
	k := st.NewKVStoreKey("test")
	s.MountStoreWithDB(k, st.StoreTypeIAVL, nil)
	if err := s.LoadLatestVersion(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInitialVersion(4); err != nil {
		t.Fatal(err)
	}
	s.GetKVStore(k).Set([]byte("state"), []byte(value))
	return s.Commit().Hash
}

// The signer changes at block three. A direct jump from one to four has
// no voting power in common. A verifier has to follow the intermediate set.
func TestSignedNodeArrival(t *testing.T) {
	for _, fault := range []string{"none", "priority", "numeric genesis", "bad root vote", "zero size", "too large", "missing params", "broken link", "old", "future", "wrong hash", "wrong signer", "bad vote", "wrong chain", "wrong genesis", "bad archive", "false state", "below floor", "bad params", "wrong height", "bad transition", "no life", "too long a life", "days later", "days too late", "resumed"} {
		t.Run(fault, func(t *testing.T) {
			w := newNIWorld(t)
			w.net.StateSyncRPC = []string{niSrvA}
			h := w.nodeHome()
			if fault == "numeric genesis" {
				w.answers[niGenURL] = strings.Replace(niGenesis, `"initial_height":"1"`, `"initial_height":1`, 1)
				w.net.GenesisSHA256 = sha(w.answers[niGenURL])
			}
			signers := netsigtest.WriteSigners(t, filepath.Join(t.TempDir(), "networks"))
			appHash := snapshotStore(t, t.TempDir(), "correct")
			archive := "snapshot bytes"
			params := types.DefaultConsensusParams()
			base := time.Now().UTC().Add(-time.Hour)
			if fault == "old" {
				base = base.Add(-22*time.Hour - time.Minute)
			}
			if fault == "future" {
				base = base.Add(2 * time.Hour)
			}
			life := int64(23 * 3600)
			switch fault {
			case "no life":
				life = 0
			case "too long a life":
				life = 13*24*3600 + 1
			case "days later":
				base, life = base.Add(-12*24*time.Hour), 13*24*3600
			case "days too late":
				base, life = base.Add(-13*24*time.Hour), 13*24*3600
			}
			a, b := ed25519.GenPrivKey(), ed25519.GenPrivKey()
			key := func(i int64) ed25519.PrivKey {
				if i < 3 {
					return a
				}
				return b
			}
			set := func(i int64) *types.ValidatorSet {
				return types.NewValidatorSet([]*types.Validator{types.NewValidator(key(i).PubKey(), 10)})
			}
			var last types.BlockID
			var hash string
			for i := int64(1); i <= 6; i++ {
				vals := set(i)
				header := &types.Header{Version: pv.Consensus{Block: version.BlockProtocol}, ChainID: niChain, Height: i, Time: base.Add(time.Duration(i) * time.Second), LastBlockID: last, ValidatorsHash: vals.Hash(), NextValidatorsHash: set(i + 1).Hash(), ConsensusHash: params.Hash(), ProposerAddress: key(i).PubKey().Address(), AppHash: bytes.Repeat([]byte{7}, 32)}
				if i == 5 {
					header.AppHash = appHash
				}
				if fault == "broken link" && i == 5 {
					header.LastBlockID = types.BlockID{}
				}
				if fault == "bad transition" && i == 2 {
					header.NextValidatorsHash = vals.Hash()
				}
				last = types.BlockID{Hash: header.Hash(), PartSetHeader: types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{1}, 32)}}
				if i == 1 {
					hash = fmt.Sprintf("%X", []byte(last.Hash))
				}
				vote := types.Vote{Type: proto.PrecommitType, Height: i, BlockID: last, Timestamp: header.Time, ValidatorAddress: header.ProposerAddress}
				vote.Signature, _ = key(i).Sign(types.VoteSignBytes(niChain, vote.ToProto()))
				if fault == "bad vote" && i == 5 || fault == "bad root vote" && i == 1 {
					vote.Signature[0] ^= 1
				}
				commit := &types.Commit{Height: i, BlockID: last, Signatures: []types.CommitSig{vote.CommitSig()}}
				save := func(url string, result any) {
					data, e := cjson.Marshal(result)
					if e != nil {
						t.Fatal(e)
					}
					w.answers[niSrvA+url] = `{"result":` + string(data) + "}"
				}
				save(fmt.Sprintf("/commit?height=%d", i), core.NewResultCommit(header, commit, true))
				if fault == "priority" && i == 5 {
					vals.Validators[0].ProposerPriority++
				}
				save(fmt.Sprintf("/validators?height=%d&per_page=100&page=1", i), core.ResultValidators{BlockHeight: i, Validators: vals.Validators, Count: 1, Total: 1})
			}
			point := releasePoint{Chain: niChain, Genesis: w.net.GenesisSHA256, Height: 1, Hash: hash, Snapshot: 4, Size: int64(len(archive)), Digest: sha(archive), Params: *params, Life: life}
			for i := range point.Priorities {
				point.Priorities[i] = fmt.Sprintf("%X", set(4+int64(i)).ProposerPriorityHash())
			}
			name := "mainnet-checkpoint"
			switch fault {
			case "zero size":
				point.Size = 0
			case "too large":
				point.Size = (512 << 20) + 1
			case "wrong chain":
				point.Chain = "other"
			case "wrong genesis":
				point.Genesis = sha("foreign")
			case "wrong hash":
				point.Hash = niHashB
			case "wrong signer":
				name = "foreign-checkpoint"
			case "wrong height":
				w.answers[niSrvA+"/commit?height=5"] = w.answers[niSrvA+"/commit?height=6"]
			case "bad params":
				point.Params.Block.MaxGas = 500
			case "below floor":
				h.replayFloor = func() (uint64, error) { return 5, nil }
			case "bad archive":
				archive = "corrupted data"
			}
			data, _ := json.Marshal(point)
			if fault == "missing params" {
				data = bytes.Replace(data, []byte(`"vote_extensions_enable_height":0`), nil, 1)
			}
			sig, err := netsig.Sign(netsigtest.Key(), name, data)
			if err != nil {
				t.Fatal(err)
			}
			url := niSrvA + "/snapshots/mainnet-checkpoint.conf"
			w.answers[url], w.answers[url+".sig"] = string(data), string(sig)
			// An interrupted arrival left a staging copy and the start of another archive. The keys beside them stay.
			leftovers := []string{".snapshot-77/data/state.db/x", sha("another") + ".part"}
			own := []string{"config/node_key.json", "data/priv_validator_state.json", "notes.part", ".snapshot-mine/data"}
			if fault == "none" {
				for _, name := range append(leftovers, own...) {
					path := filepath.Join(h.home, name)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if fault == "resumed" {
				if err := os.MkdirAll(h.home, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(h.home, point.Digest+".part"), []byte(archive), 0600); err != nil {
					t.Fatal(err)
				}
			}
			restored := false
			h.snapshot = &snapshotSource{signers: signers, client: &http.Client{Transport: selftestTransport(func(r *http.Request) (*http.Response, error) {
				if fault == "too large" || fault == "zero size" {
					t.Fatal("attempted an unbounded download")
				}
				if fault == "resumed" {
					t.Fatal("fetched again an archive that was already complete")
				}
				if r.URL.String() != niSrvA+"/snapshots/"+point.Digest+".tar.gz" {
					t.Fatal(r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(archive))}, nil
			})}, restore: func(dir, file string, height int64) error {
				restored = true
				if height != 4 || dir == h.home {
					t.Fatalf("restore at %d in %s", height, dir)
				}
				state := "correct"
				if fault == "false state" {
					state = "lie"
				}
				snapshotStore(t, dir, state)
				if err := os.Mkdir(filepath.Join(dir, "data", "snapshots"), 0700); err != nil {
					t.Fatal(err)
				}
				return nil
			}}
			err = prepareNodeHome(h)
			if fault == "below floor" {
				if err == nil || w.inits != 0 {
					t.Fatal("the migration floor was bypassed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rec, err := readNodeRecord(filepath.Join(h.home, "config", nodeRecordName))
			if err != nil {
				t.Fatal(err)
			}
			if fault != "none" && fault != "numeric genesis" && fault != "days later" && fault != "resumed" {
				for _, url := range w.gets {
					if (fault == "zero size" || fault == "too large") && strings.Contains(url, "/commit?") {
						t.Fatal("started verification before bounding the archive")
					}
					if (fault == "old" || fault == "future" || fault == "days too late") && strings.Contains(url, "/commit?height=4") {
						t.Fatal("followed an expired or future checkpoint")
					}
				}
				if rec.Arrival != "replay from the genesis" || !strings.Contains(w.out.String(), "replay") || restored != (fault == "false state") {
					t.Fatalf("%s, restored %t: %s", rec.Arrival, restored, w.out.String())
				}
				if _, err := os.Stat(filepath.Join(h.home, "data", "application.db")); !os.IsNotExist(err) {
					t.Fatal("a refused database reached the home")
				}
				return
			}
			if rec.Arrival != "verified snapshot" || rec.Trust != nil || !restored {
				t.Fatal(w.out.String())
			}
			if left, err := filepath.Glob(filepath.Join(h.home, ".snapshot-[0-9]*")); err != nil || len(left) != 0 {
				t.Fatalf("the restored home kept a staging copy: %v, %v", left, err)
			}
			if fault == "none" {
				for _, name := range own {
					if _, err := os.Stat(filepath.Join(h.home, name)); err != nil {
						t.Fatalf("the cleanup took %s", name)
					}
				}
				if parts, _ := filepath.Glob(filepath.Join(h.home, "*.part")); len(parts) != 1 {
					t.Fatalf("archives left: %v", parts)
				}
			}
			dir := filepath.Join(h.home, "data")
			stateDB, err := dbm.NewDB("state", dbm.GoLevelDBBackend, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer stateDB.Close()
			states := sm.NewStore(stateDB, sm.StoreOptions{})
			state, err := states.Load()
			offline, e := states.GetOfflineStateSyncHeight()
			if err != nil || e != nil || offline != 4 || state.LastBlockHeight != 4 || !bytes.Equal(state.AppHash, appHash) || !bytes.Equal(state.NextValidators.Hash(), set(6).Hash()) {
				t.Fatalf("state %+v, offline %d, %v %v", state, offline, err, e)
			}
			blocks, err := dbm.NewDB("blockstore", dbm.GoLevelDBBackend, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer blocks.Close()
			if store.NewBlockStore(blocks).LoadSeenCommit(4) == nil {
				t.Fatal("missing seen commit")
			}
			reads := len(w.gets)
			if err := prepareNodeHome(h); err != nil || len(w.gets) != reads {
				t.Fatal("a prepared home fetched the snapshot again", err)
			}
		})
	}
}

func TestNodeSnapshotRanges(t *testing.T) {
	for _, bad := range []bool{false, true} {
		dir := t.TempDir()
		point := releasePoint{Size: 6, Digest: sha("abcdef")}
		calls := 0
		source := snapshotSource{client: &http.Client{Transport: selftestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("abc"))}, nil
			}
			if r.Header.Get("Range") != "bytes=3-5" {
				t.Fatal(r.Header)
			}
			value := "bytes 3-5/6"
			if bad {
				value = "bytes 2-4/6"
			}
			return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {value}}, Body: io.NopCloser(strings.NewReader("def"))}, nil
		})}}
		path, err := source.download(dir, niSrvA, point)
		if (err == nil) == bad || calls != 2 {
			t.Fatalf("wrong range %t, calls %d, %v", bad, calls, err)
		}
		if !bad {
			b, _ := os.ReadFile(path)
			if string(b) != "abcdef" {
				t.Fatal("incomplete file")
			}
		}
	}
}

func TestNodeSnapshotResumeAfterRestart(t *testing.T) {
	dir := t.TempDir()
	point := releasePoint{Size: 6, Digest: sha("abcdef")}
	path := filepath.Join(dir, point.Digest+".part")
	if err := os.WriteFile(path, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	requests := 0
	source := snapshotSource{client: &http.Client{Transport: selftestTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Header.Get("Range") != "bytes=2-5" {
			t.Fatal("prefix was lost", r.Header)
		}
		if requests == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 2-5/6"}}, Body: io.NopCloser(strings.NewReader("cdef"))}, nil
	})}}
	if _, err := source.download(dir, niSrvA, point); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("abcdefg"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := source.download(dir, niSrvA, point); err == nil {
		t.Fatal("oversized cache accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("corrupt cache would poison the next start")
	}
}

func TestNodeSnapshotInterruptedInstall(t *testing.T) {
	for _, name := range []string{"state.db", "application.db", "blockstore.db"} {
		w := newNIWorld(t)
		if err := os.MkdirAll(filepath.Join(w.home, "data", name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := w.run(); err == nil || len(w.gets) != 0 || w.inits != 0 {
			t.Errorf("started preparing a home with %s and no record: %v", name, err)
		}
	}
	w := newNIWorld(t)
	h := w.nodeHome()
	r := &nodeRecord{Pending: ".snapshot-1234", Arrival: "verified snapshot", ChainID: w.net.ChainID, GenesisSHA256: w.net.GenesisSHA256}
	// The first database has moved. The other two are still in staging.
	for _, path := range []string{"data/application.db", r.Pending + "/data/state.db", r.Pending + "/data/blockstore.db", "config"} {
		if err := os.MkdirAll(filepath.Join(w.home, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	markers := map[string]os.FileInfo{}
	for _, path := range []string{"config/node_key.json", "data/priv_validator_state.json", "config/priv_validator_key.json"} {
		file := filepath.Join(w.home, path)
		if err := os.WriteFile(file, []byte("marker"), 0600); err != nil {
			t.Fatal(err)
		}
		markers[file], _ = os.Stat(file)
	}
	cfg := filepath.Join(w.home, "config")
	record := filepath.Join(cfg, nodeRecordName)
	if err := h.finishSnapshot(record, r); err != nil {
		t.Fatal(err)
	}
	for file, old := range markers {
		if now, err := os.Stat(file); err != nil || !os.SameFile(old, now) || now.Size() != old.Size() {
			t.Fatalf("the identity marker changed: %s", file)
		}
	}
	for _, name := range []string{"state.db", "application.db", "blockstore.db"} {
		if _, err := os.Stat(filepath.Join(w.home, "data", name)); err != nil {
			t.Fatal(err)
		}
	}
	if saved, err := readNodeRecord(record); err != nil || saved == nil || saved.Pending != "" {
		t.Fatalf("installation still pending: %+v, %v", saved, err)
	}
}
