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

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cjson "github.com/cometbft/cometbft/libs/json"
	proto "github.com/cometbft/cometbft/proto/tendermint/types"
	pv "github.com/cometbft/cometbft/proto/tendermint/version"
	core "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
)

func TestCheckpointProducer(t *testing.T) {
	for _, fault := range []string{"valid", "cap", "no margin", "missing duration", "changed duration", "missing priority", "malformed validator", "changed priority", "partial params", "wrong height", "bad vote", "false state", "migration", "missing chunk", "large index", "link", "late point", "truncated dump", "late commit", "catching up", "bad index", "different params", "lost head", "new archive bytes", "public source", "stale head", "no head"} {
		t.Run(fault, func(t *testing.T) {
			w := newNIWorld(t)
			h := w.nodeHome()
			home := t.TempDir()
			h.home = home
			server := "http://127.0.0.1:26657"
			if fault == "public source" {
				server = niSrvA
			}
			w.net.StateSyncRPC = []string{server}
			write := func(file, data string) {
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			src := t.TempDir()
			write(filepath.Join(src, "metadata.db", "CURRENT"), "index")
			if fault != "missing chunk" {
				write(filepath.Join(src, "4/3/0"), "archive")
			}
			switch fault {
			case "large index":
				if err := os.Truncate(filepath.Join(src, "metadata.db", "CURRENT"), (64<<20)+1); err != nil {
					t.Fatal(err)
				}
			case "link":
				if err := os.Symlink("CURRENT", filepath.Join(src, "metadata.db", "alias")); err != nil {
					t.Fatal(err)
				}
			}
			at := time.Now().UTC().Add(-time.Second)
			if fault == "stale head" {
				at = at.Add(-time.Hour)
			}
			w.answers[server+"/status"] = strings.Replace(niStatus(niChain, 6), `"sync_info":{`, `"sync_info":{"latest_block_time":"`+at.Format(time.RFC3339)+`",`, 1)
			if fault == "catching up" {
				w.answers[server+"/status"] = strings.Replace(w.answers[server+"/status"], "false", "true", 1)
			}
			if fault == "no head" {
				delete(w.answers, server+"/status")
			}
			params := types.DefaultConsensusParams()
			params.Version.App = 7
			save := func(path string, value any) {
				raw, err := cjson.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				w.answers[server+path] = `{"result":` + string(raw) + "}"
			}
			cp := core.ResultConsensusParams{BlockHeight: 5, ConsensusParams: *params}
			if fault == "wrong height" {
				cp.BlockHeight++
			}
			save("/consensus_params?height=5", cp)
			if fault == "partial params" {
				url := server + "/consensus_params?height=5"
				w.answers[url] = strings.Replace(w.answers[url], `"vote_extensions_enable_height":"0"`, "", 1)
			}
			key := ed25519.GenPrivKey()
			base := time.Now().UTC().Add(-time.Hour)
			if fault == "late point" {
				base = base.Add(-72 * time.Hour)
			}
			var last types.BlockID
			var hash string
			var priorities [3]string
			for i := int64(4); i <= 6; i++ {
				vals := types.NewValidatorSet([]*types.Validator{types.NewValidator(key.PubKey(), 10)})
				vals.Validators[0].ProposerPriority = i
				priorities[i-4] = fmt.Sprintf("%X", vals.ProposerPriorityHash())
				header := &types.Header{Version: pv.Consensus{Block: version.BlockProtocol}, ChainID: niChain, Height: i, Time: base.Add(time.Duration(i) * time.Second), LastBlockID: last, ValidatorsHash: vals.Hash(), NextValidatorsHash: vals.Hash(), ConsensusHash: params.Hash(), ProposerAddress: key.PubKey().Address(), AppHash: bytes.Repeat([]byte{7}, 32)}
				if i == 5 {
					header.AppHash = snapshotStore(t, t.TempDir(), "state")
				}
				last = types.BlockID{Hash: header.Hash(), PartSetHeader: types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{1}, 32)}}
				if i == 4 {
					hash = fmt.Sprintf("%X", []byte(last.Hash))
				}
				vote := types.Vote{Type: proto.PrecommitType, Height: i, BlockID: last, Timestamp: header.Time, ValidatorAddress: header.ProposerAddress}
				vote.Signature, _ = key.Sign(types.VoteSignBytes(niChain, vote.ToProto()))
				if fault == "bad vote" && i == 6 {
					vote.Signature[0] ^= 1
				}
				commit := &types.Commit{Height: i, BlockID: last, Signatures: []types.CommitSig{vote.CommitSig()}}
				if fault != "late commit" || i != 6 {
					save(fmt.Sprintf("/commit?height=%d", i), core.NewResultCommit(header, commit, true))
				}
				path := fmt.Sprintf("/validators?height=%d&per_page=100&page=1", i)
				if fault == "malformed validator" && i == 4 {
					vals.Validators[0].PubKey = ed25519.PubKey{1}
				}
				save(path, core.ResultValidators{BlockHeight: i, Validators: vals.Validators, Count: 1, Total: 1})
				if fault == "missing priority" && i == 4 {
					w.answers[server+path] = strings.Replace(w.answers[server+path], `,"proposer_priority":"4"`, "", 1)
				}
			}
			h.snapshot = &snapshotSource{restore: func(dir, file string, height int64) error {
				raw, err := os.ReadFile(file)
				if err != nil || string(raw) != "archive" || height != 4 {
					t.Fatalf("restore %d %q %v", height, raw, err)
				}
				value := "state"
				if fault == "false state" {
					value = "other"
				}
				snapshotStore(t, dir, value)
				switch fault {
				case "different params":
					cp.ConsensusParams.Version.App++
					save("/consensus_params?height=5", cp)
				case "lost head":
					delete(w.answers, server+"/status")
				case "new archive bytes":
					write(file, "changed")
				}
				return nil
			}}
			queries := 0
			run := func(args ...string) (string, error) {
				switch strings.Join(args[:2], " ") {
				case "snapshots list":
					if args[3] == src || !strings.HasPrefix(args[3], home+"/") {
						t.Fatal("the index is not private")
					}
					if fault == "large index" || fault == "link" {
						t.Fatal("opened an unsafe copy")
					}
					if fault == "bad index" {
						return "height: 4 format: 3 chunks: 1\nbroken", nil
					}
					return "height: 5 format: 3 chunks: 1\nheight: 4 format: 3 chunks: 1\nheight: 2 format: 3 chunks: 1\n", nil
				case "snapshots dump":
					if strings.Join(args[2:4], " ") != "4 3" {
						t.Fatal(args)
					}
					raw, err := os.ReadFile(filepath.Join(args[5], "data/snapshots/4/3/0"))
					if err != nil || string(raw) != "archive" {
						t.Fatal(args, err)
					}
					if fault == "truncated dump" {
						raw = nil
					}
					write(args[7], string(raw))
					return "", nil
				case "query staking":
					queries++
					if !strings.Contains(strings.Join(args, " "), "--node "+server) {
						t.Fatal(args)
					}
					switch fault {
					case "cap":
						return `{"params":{"unbonding_time":"1500000s"}}`, nil
					case "missing duration":
						return "{}", nil
					case "no margin":
						return `{"params":{"unbonding_time":"86400s"}}`, nil
					case "changed duration":
						if queries > 1 {
							return `{"params":{"unbonding_time":"90000s"}}`, nil
						}
					}
					return `{"params":{"unbonding_time":"345600s"}}`, nil
				}
				t.Fatal(args)
				return "", nil
			}
			floor := uint64(0)
			if fault == "migration" {
				floor = 5
			}
			original := h.get
			reads := 0
			h.get = func(url string, limit int64) ([]byte, error) {
				if !strings.HasPrefix(url, server+"/") {
					t.Fatal(url)
				}
				b, e := original(url, limit)
				if fault == "changed priority" && strings.Contains(url, "validators?height=5") {
					reads++
					if reads > 1 {
						b = bytes.Replace(b, []byte(`"proposer_priority":"5"`), []byte(`"proposer_priority":"9"`), 1)
					}
				}
				return b, e
			}
			out := filepath.Join(home, "ready")
			err := h.produceCheckpoint(src, out, []byte(niGenesis), floor, run)
			if fault != "valid" && fault != "cap" {
				if err == nil {
					t.Fatal("announced an unverified point")
				}
				if fault == "late point" && (!strings.Contains(err.Error(), base.Add(4*time.Second+72*time.Hour).Format(time.RFC3339)) || !strings.Contains(err.Error(), "days remaining")) {
					t.Fatal(err)
				}
				entries, _ := os.ReadDir(home)
				if len(entries) != 0 {
					t.Fatal("left files after refusal", entries)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			life := int64(259200)
			if fault == "cap" {
				life = 1123200
			}
			p := releasePoint{Chain: niChain, Genesis: sha(niGenesis), Height: 4, Snapshot: 4, Hash: hash, Priorities: priorities, Params: *params, Life: life, Size: 7, Digest: sha("archive")}
			want, _ := json.Marshal(p)
			got, err := os.ReadFile(filepath.Join(out, "mainnet-checkpoint.conf"))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("read %s, expected %s (%v)", got, want, err)
			}
			b, err := os.ReadFile(filepath.Join(out, p.Digest+".tar.gz"))
			if err != nil || string(b) != "archive" {
				t.Fatal(err)
			}
			has(t, w.out.String(), "dendra-updater network payload mainnet-checkpoint.conf | ssh-keygen -Y sign -n dendra-network -f \"$RELEASE_KEY\" > mainnet-checkpoint.conf.sig")
			if fault == "valid" {
				h.snapshot.signers = netsigtest.WriteSigners(t, filepath.Join(t.TempDir(), "networks"))
				sig, e := netsig.Sign(netsigtest.Key(), "mainnet-checkpoint", got)
				if e != nil {
					t.Fatal(e)
				}
				h.get = original
				write(filepath.Join(out, "mainnet-checkpoint.conf.sig"), string(sig))
				if _, err := h.checkPoint(0, out, run); err != nil {
					t.Fatal(err)
				}
				short := func(...string) (string, error) { return `{"params":{"unbonding_time":"90000s"}}`, nil }
				if _, err := h.checkPoint(0, out, short); err == nil {
					t.Fatal("the staking period shrank before publication")
				}
				url := server + "/snapshots/mainnet-checkpoint.conf"
				w.answers[url], w.answers[url+".sig"] = string(got), string(sig)
				for _, damage := range []string{"none", "signature", "range", "rotation", "signed rotation", "archive", "missing genesis", "wrong range byte"} {
					t.Run("check "+damage, func(t *testing.T) {
						h.get = original
						w.answers[url], w.answers[url+".sig"] = string(got), string(sig)
						if damage == "signature" {
							w.answers[url+".sig"] = "bad"
						}
						w.answers[niGenURL] = niGenesis
						if damage == "missing genesis" {
							delete(w.answers, niGenURL)
						}
						h.snapshot.client = &http.Client{Transport: selftestTransport(func(r *http.Request) (*http.Response, error) {
							resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
							body := "archive"
							if r.Header.Get("Range") == "bytes=0-0" {
								resp.StatusCode = 206
								resp.Header.Set("Content-Range", "bytes 0-0/7")
								body = "a"
								if damage == "wrong range byte" {
									body = "x"
								}
								if damage == "range" {
									resp.StatusCode = 200
								}
							} else if r.Header.Get("Range") == "bytes=1-6" {
								resp.StatusCode = 206
								resp.Header.Set("Content-Range", "bytes 1-6/7")
								body = "rchive"
								if damage == "archive" {
									body = "rchivf"
								}
							} else {
								t.Fatal("missing range resume", r.Header)
							}
							if damage == "rotation" {
								w.answers[url+".sig"] = "other"
							}
							if damage == "signed rotation" {
								// The next point is as valid as this one: only the bytes read first tell them apart.
								next := p
								next.Life--
								data, _ := json.Marshal(next)
								signed, e := netsig.Sign(netsigtest.Key(), "mainnet-checkpoint", data)
								if e != nil {
									t.Fatal(e)
								}
								w.answers[url], w.answers[url+".sig"] = string(data), string(signed)
							}
							resp.Body = io.NopCloser(strings.NewReader(body))
							return resp, nil
						})}
						receipt, err := h.checkPoint(0, "", nil)
						if (err == nil) != (damage == "none") {
							t.Fatalf("receipt %+v, error %v", receipt, err)
						}
						if err == nil && (receipt.Point != sha(string(got)) || receipt.Signature != sha(string(sig)) || !receipt.Expires.Equal(base.Add(4*time.Second+72*time.Hour))) {
							t.Fatal(receipt)
						}
					})
				}
			}

		})
	}
}
