package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	abci "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/node"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/types"
)

type loopbackState struct {
	abci.BaseApplication
	root  []byte
	delay time.Duration
}

func (a loopbackState) FinalizeBlock(ctx context.Context, r *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	time.Sleep(a.delay)
	res, err := a.BaseApplication.FinalizeBlock(ctx, r)
	res.AppHash = a.root
	return res, err
}

func TestNodeLoopbackPeers(t *testing.T) {
	// A listener that no other process dials can bind zero itself.
	// CometBFT reports configured addresses, so the two dialled endpoints
	// of the leader still require a concrete port.
	address := func(dialled bool) string {
		if !dialled {
			return "127.0.0.1:0"
		}
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback ports unavailable: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	rpc := address(true)
	val := types.NewMockPV()
	pub, err := val.GetPubKey()
	if err != nil {
		t.Fatal(err)
	}
	params := types.DefaultConsensusParams()
	gen := &types.GenesisDoc{GenesisTime: time.Now().UTC().Add(-time.Minute), ChainID: niChain, InitialHeight: 1, ConsensusParams: params, Validators: []types.GenesisValidator{{PubKey: pub, Power: 10}}}
	root := snapshotStore(t, t.TempDir(), "correct")
	launch := func(signer types.MockPV, rpc string, leader bool, delay time.Duration) *node.Node {
		dir := t.TempDir()
		for _, sub := range []string{"config", "data"} {
			if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
				t.Fatal(err)
			}
		}
		c := cfg.TestConfig().SetRoot(dir)
		c.P2P.ListenAddress = "tcp://" + address(leader)
		c.P2P.PexReactor = false
		c.P2P.AddrBookStrict = false
		c.RPC.ListenAddress = "tcp://" + rpc
		c.RPC.GRPCListenAddress = ""
		c.RPC.PprofListenAddress = ""
		c.Consensus.SkipTimeoutCommit = false
		c.Consensus.TimeoutCommit = 100 * time.Millisecond
		n, err := node.NewNode(c, signer, &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}, proxy.NewLocalClientCreator(loopbackState{root: root, delay: delay}), func() (*types.GenesisDoc, error) { g := *gen; return &g, nil }, cfg.DefaultDBProvider, node.DefaultMetricsProvider(c.Instrumentation), log.NewNopLogger())
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := n.Stop(); err != nil {
				t.Error(err)
			}
			n.Wait()
		})
		return n
	}
	wait := func(n *node.Node, height int64) {
		until := time.Now().Add(20 * time.Second)
		for n.BlockStore().Height() < height {
			if time.Now().After(until) {
				t.Fatalf("height %d, expected at least %d", n.BlockStore().Height(), height)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	leader := launch(val, rpc, true, 0)
	wait(leader, 10)
	follower := launch(types.NewMockPV(), address(false), false, 150*time.Millisecond)
	addr, err := p2p.NewNetAddressString(string(leader.NodeInfo().ID()) + "@" + leader.Config().P2P.ListenAddress[len("tcp://"):])
	if err != nil {
		t.Fatal(err)
	}
	if err = follower.Switch().DialPeerWithAddress(addr); err != nil {
		t.Fatal(err)
	}
	wait(follower, 3)
	peer := follower.Switch().Peers().Get(leader.NodeInfo().ID())
	if peer == nil {
		t.Fatal("the slow peer disconnected before the cut")
	}
	follower.Switch().StopPeerGracefully(peer)
	get := func(url string, limit int64) ([]byte, error) {
		data, code, e := wire.NetworkJSON("GET", url, nil, nil, 3*time.Second, limit)
		if e != nil || code != http.StatusOK {
			return nil, fmt.Errorf("%s returned %d (%v)", url, code, e)
		}
		return data, nil
	}
	proof := headerProof{"http://" + rpc, niChain, get, 64, time.Now(), 23 * time.Hour}
	p := releasePoint{Height: 1, Hash: fmt.Sprintf("%X", []byte(leader.BlockStore().LoadBlockMeta(1).BlockID.Hash)), Snapshot: 4, Params: *params}
	for i := range p.Priorities {
		p.Priorities[i] = fmt.Sprintf("%X", types.NewValidatorSet([]*types.Validator{types.NewValidator(pub, 10)}).ProposerPriorityHash())
	}
	state, commit, _, err := proof.verify(p)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	snapshotStore(t, dir, "lie")
	if err := bootstrapSnapshot(dir, state, commit); err == nil {
		t.Fatal("false state accepted")
	}
	proof.now = proof.now.Add(24 * time.Hour)
	if _, _, _, err := proof.verify(p); err == nil {
		t.Fatal("expired point accepted")
	}
}
