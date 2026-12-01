package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/std"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	txsigning "github.com/cosmos/cosmos-sdk/x/tx/signing"
	"google.golang.org/protobuf/types/known/anypb"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// keeperNode is a node over the real x/jobs keeper and the SDK's real iavl store: a height is a committed store
// version, a point read is the store's own versioned query, a prefix read is the store's own (which walks the latest
// state), and a broadcast is decoded and signature-checked by the SDK, then executed by the keeper's message server
// in the next block, as a CheckTx then a block would.

const (
	testChainID = "dendra-bench-1"
	testE       = 100
	testCommit  = 30
	testMargin  = 10
)

type chainAccount struct{ number, seq uint64 }

type mempoolTx struct {
	bz      []byte
	atBlock int64 // the first block that may include it
}

// nodeEmission is the x/emission the node's keeper reads: the node's own emission params, the ones its queries
// answer. PostJudgeWeights and PostTrapRoot bound a period by the height plus epoch_blocks
// (x/jobs/keeper/msg_server_judge_weights.go::maxPostablePeriod) and refuse every period without x/emission.
// Nothing else of the module is reached by the messages this node runs.
type nodeEmission struct{ n *keeperNode }

func (e *nodeEmission) PresenceEpochBlocks(context.Context) (uint64, bool, error) {
	return e.n.emission.EpochBlocks, false, nil
}
func (*nodeEmission) PresenceWindowStart(context.Context) (uint64, error) { return 0, nil }
func (*nodeEmission) PayWork(context.Context, sdk.AccAddress, uint64) (uint64, error) {
	return 0, errors.New("PayWork is not reached by this node")
}
func (*nodeEmission) PayAvail(context.Context, sdk.AccAddress, uint64) (uint64, error) {
	return 0, errors.New("PayAvail is not reached by this node")
}
func (*nodeEmission) AvailPoolBalance(context.Context) (uint64, error) { return 0, nil }
func (*nodeEmission) AddJudgeFees(context.Context, uint64) error {
	return errors.New("AddJudgeFees is not reached by this node")
}

type keeperNode struct {
	t        *testing.T
	tc       testutil.TestContext
	ctx      sdk.Context
	k        jobskeeper.Keeper
	srv      jobstypes.MsgServer
	txc      client.TxConfig
	t0       time.Time
	emission emissiontypes.Params
	accounts map[string]*chainAccount
	balances map[string]uint64
	mempool  []mempoolTx
	fates    map[string]txFate
	gasUsed  uint64

	// faults
	heightLie    int64 // added to every height the node reports
	dropAnswer   bool  // the next broadcast is taken and its answer lost
	holdBlocks   int64 // a taken transaction waits this many blocks more before a block includes it
	bumpOnCall   int   // the AppHeight call of this rank commits a block first (a block during a read)
	appCalls     int
	broadcasts   int
	refuseSimNow bool
	seqLag       uint64 // the queries' sequence is this far behind the mempool's
}

func newKeeperNode(t *testing.T, signer string) *keeperNode {
	t.Helper()
	reg := codectestutil.CodecOptions{AccAddressPrefix: addressPrefix, ValAddressPrefix: addressPrefix + "valoper"}.NewInterfaceRegistry()
	std.RegisterInterfaces(reg)
	jobstypes.RegisterInterfaces(reg)
	authtypes.RegisterInterfaces(reg)
	cdc := codec.NewProtoCodec(reg)
	key := storetypes.NewKVStoreKey(jobstypes.StoreKey)
	tc := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_judge_weights"))
	em := &nodeEmission{}
	k := jobskeeper.NewKeeper(runtime.NewKVStoreService(key), cdc, addresscodec.NewBech32Codec(addressPrefix),
		authtypes.NewModuleAddress(jobstypes.GovModuleName), nil, em, nil)
	n := &keeperNode{t: t, tc: tc, k: k, srv: jobskeeper.NewMsgServerImpl(k), txc: authtx.NewTxConfig(cdc, authtx.DefaultSignModes),
		t0: time.Unix(1_900_000_000, 0).UTC(), accounts: map[string]*chainAccount{}, balances: map[string]uint64{},
		fates: map[string]txFate{}, gasUsed: 80_000,
		emission: emissiontypes.Params{Model: emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE, EpochBlocks: testE}}
	em.n = n
	n.ctx = tc.Ctx.WithChainID(testChainID).WithBlockHeight(1).WithBlockTime(n.timeOf(1))
	p := jobstypes.DefaultParams()
	p.JudgePayMode = jobstypes.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED
	p.JudgeShareBps = 800
	p.JudgeWeightsSigner = signer
	p.SealedVerdicts = true
	p.VerdictCommitBlocks = testCommit
	p.VerdictRevealBlocks = 10
	p.AuditMaxRounds = 1
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := k.Params.Set(n.ctx, p); err != nil {
		t.Fatal(err)
	}
	n.accounts[signer] = &chainAccount{number: 7}
	n.balances[signer] = 10_000_000
	tc.CMS.Commit() // version 1
	return n
}

func (n *keeperNode) version() int64 { return n.tc.CMS.LastCommitID().Version }

func (n *keeperNode) timeOf(h int64) time.Time { return n.t0.Add(time.Duration(h-1) * 5 * time.Second) }

// block commits one block: the transactions the mempool holds for it run first, each in a cache a failing message
// throws away, with the fee taken from the signer.
func (n *keeperNode) block() {
	h := n.version() + 1
	n.ctx = n.ctx.WithBlockHeight(h).WithBlockTime(n.timeOf(h))
	var keep []mempoolTx
	for _, m := range n.mempool {
		if m.atBlock > h {
			keep = append(keep, m)
			continue
		}
		n.execute(m.bz, h)
	}
	n.mempool = keep
	n.tc.CMS.Commit()
}

// to commits blocks up to height h.
func (n *keeperNode) to(h int64) {
	for n.version() < h {
		n.block()
	}
}

func (n *keeperNode) execute(bz []byte, h int64) {
	hash := strings.ToUpper(hex.EncodeToString(txHash(bz)))
	tx, err := n.txc.TxDecoder()(bz)
	if err != nil {
		n.fates[hash] = txFate{height: h, code: 2}
		return
	}
	if ft, ok := tx.(sdk.FeeTx); ok {
		if signer, err := bech32.ConvertAndEncode(addressPrefix, ft.FeePayer()); err == nil {
			fee := ft.GetFee().AmountOf(denom).Uint64()
			if n.balances[signer] < fee {
				n.fates[hash] = txFate{height: h, code: 5}
				return
			}
			n.balances[signer] -= fee
		}
	}
	cache, write := n.ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
	if err := n.run(cache, tx); err != nil {
		_, code, _ := errorsmod.ABCIInfo(err, false)
		n.fates[hash] = txFate{height: h, code: code, log: err.Error()}
		return
	}
	write()
	f := txFate{height: h}
	for _, e := range cache.EventManager().Events() {
		ev := txEvent{kind: e.Type, attrs: map[string]string{}}
		for _, a := range e.Attributes {
			ev.attrs[a.Key] = a.Value
		}
		f.events = append(f.events, ev)
	}
	n.fates[hash] = f
}

func (n *keeperNode) run(ctx sdk.Context, tx sdk.Tx) error {
	for _, m := range tx.GetMsgs() {
		var err error
		switch msg := m.(type) {
		case *jobstypes.MsgPostJudgeWeights:
			_, err = n.srv.PostJudgeWeights(ctx, msg)
		case *jobstypes.MsgPostTrapRoot:
			_, err = n.srv.PostTrapRoot(ctx, msg)
		default:
			err = fmt.Errorf("unexpected message %T", m)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// check is CheckTx's part: the SDK decodes the bytes, names the signer, and verifies the signature over the account
// number, the sequence and the chain id (the check the card attestor's own equivalence test runs).
func (n *keeperNode) check(tx sdk.Tx, bump bool, lag uint64) uint32 {
	sigTx, ok := tx.(authsigning.SigVerifiableTx)
	if !ok {
		return 2
	}
	sigs, err := sigTx.GetSignaturesV2()
	if err != nil || len(sigs) != 1 || sigs[0].PubKey == nil {
		return 4
	}
	signers, err := sigTx.GetSigners()
	if err != nil || len(signers) != 1 || !bytes.Equal(sigs[0].PubKey.Address(), signers[0]) {
		return 8
	}
	addr, err := bech32.ConvertAndEncode(addressPrefix, signers[0])
	if err != nil {
		return 9
	}
	acc := n.accounts[addr]
	if acc == nil {
		return 9
	}
	seq := acc.seq - lag
	if sigs[0].Sequence != seq {
		return 32
	}
	anyPk, err := codectypes.NewAnyWithValue(sigs[0].PubKey)
	if err != nil {
		return 4
	}
	data := txsigning.SignerData{Address: addr, ChainID: testChainID, AccountNumber: acc.number, Sequence: seq,
		PubKey: &anypb.Any{TypeUrl: anyPk.TypeUrl, Value: anyPk.Value}}
	adaptable, ok := tx.(authsigning.V2AdaptableTx)
	if !ok {
		return 2
	}
	if authsigning.VerifySignature(n.ctx, sigs[0].PubKey, data, sigs[0].Data, n.txc.SignModeHandler(), adaptable.GetSigningTxData()) != nil {
		return 4
	}
	if bump {
		acc.seq++
	}
	return 0
}

func (n *keeperNode) Status(context.Context) (nodeStatus, error) {
	h := n.version() + n.heightLie
	return nodeStatus{chainID: testChainID, latestHeight: h, latestTime: n.timeOf(h), earliestHeight: 1, earliestTime: n.t0}, nil
}

func (n *keeperNode) AppHeight(context.Context) (int64, error) {
	n.appCalls++
	if n.bumpOnCall > 0 && n.appCalls == n.bumpOnCall {
		n.block()
	}
	return n.version() + n.heightLie, nil
}

func (n *keeperNode) HeaderTime(_ context.Context, h int64) (time.Time, error) {
	if h < 1 || h > n.version()+n.heightLie {
		return time.Time{}, errors.New("no such header")
	}
	return n.timeOf(h), nil
}

func (n *keeperNode) Query(_ context.Context, path string, data []byte, height int64) ([]byte, error) {
	if strings.HasPrefix(path, "/store/") {
		q, ok := n.tc.CMS.(storetypes.Queryable)
		if !ok {
			n.t.Fatal("the store answers no query")
		}
		resp, err := q.Query(&storetypes.RequestQuery{Path: strings.TrimPrefix(path, "/store"), Data: data, Height: height})
		if err != nil {
			return nil, err
		}
		return checkAnswer(path, height, resp.Code, resp.Log, resp.Height, resp.Value)
	}
	ctx := n.ctx
	if height > 0 {
		if height > n.version() {
			return checkAnswer(path, height, 1, "height in the future", 0, nil)
		}
		ms, err := n.tc.CMS.CacheMultiStoreWithVersion(height)
		if err != nil {
			return checkAnswer(path, height, 1, err.Error(), 0, nil)
		}
		ctx = n.ctx.WithMultiStore(ms).WithBlockHeight(height)
	}
	var out interface{ Marshal() ([]byte, error) }
	switch path {
	case "/dendra.jobs.v1.Query/Params":
		p, err := n.k.Params.Get(ctx)
		if err != nil {
			return nil, err
		}
		out = &jobstypes.QueryParamsResponse{Params: p}
	case "/dendra.emission.v1.Query/Params":
		out = &emissiontypes.QueryParamsResponse{Params: n.emission}
	case "/cosmos.auth.v1beta1.Query/Account":
		var req authtypes.QueryAccountRequest
		if req.Unmarshal(data) != nil {
			return nil, errors.New("bad request")
		}
		acc := n.accounts[req.Address]
		if acc == nil {
			return checkAnswer(path, height, 22, "account not found", height, nil)
		}
		a, err := codectypes.NewAnyWithValue(&authtypes.BaseAccount{Address: req.Address, AccountNumber: acc.number, Sequence: acc.seq - n.seqLag})
		if err != nil {
			return nil, err
		}
		out = &authtypes.QueryAccountResponse{Account: a}
	case "/cosmos.bank.v1beta1.Query/Balance":
		var req banktypes.QueryBalanceRequest
		if req.Unmarshal(data) != nil {
			return nil, errors.New("bad request")
		}
		c := sdk.NewCoin(req.Denom, sdkmath.NewIntFromUint64(n.balances[req.Address]))
		out = &banktypes.QueryBalanceResponse{Balance: &c}
	case "/app/simulate":
		tx, err := n.txc.TxDecoder()(data)
		if err != nil {
			return checkAnswer(path, height, 2, "undecodable", 0, nil)
		}
		if code := n.check(tx, false, n.seqLag); code != 0 {
			return checkAnswer(path, height, code, "check failed", 0, nil)
		}
		cache, _ := n.ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
		if err := n.run(cache, tx); err != nil || n.refuseSimNow {
			return checkAnswer(path, height, 18, fmt.Sprint("failed to simulate tx: ", err), 0, nil)
		}
		return []byte(`{"gas_info":{"gas_wanted":"0","gas_used":"` + strconv.FormatUint(n.gasUsed, 10) + `"},"result":{}}`), nil
	default:
		return nil, fmt.Errorf("unexpected query %s", path)
	}
	bz, err := out.Marshal()
	if err != nil {
		return nil, err
	}
	return bz, nil
}

func (n *keeperNode) Broadcast(_ context.Context, bz []byte) ([]byte, uint32, string, error) {
	n.broadcasts++
	hash := txHash(bz)
	tx, err := n.txc.TxDecoder()(bz)
	if err != nil {
		return hash, 2, "undecodable", nil
	}
	if code := n.check(tx, true, 0); code != 0 {
		return hash, code, "refused by the check", nil
	}
	n.mempool = append(n.mempool, mempoolTx{bz: append([]byte(nil), bz...), atBlock: n.version() + 1 + n.holdBlocks})
	if n.dropAnswer {
		n.dropAnswer = false
		return nil, 0, "", errors.New("answer lost")
	}
	return hash, 0, "", nil
}

func (n *keeperNode) Tx(_ context.Context, hash []byte) (txFate, bool, error) {
	f, ok := n.fates[strings.ToUpper(hex.EncodeToString(hash))]
	return f, ok, nil
}

// Seeding the jury state the way the keeper keeps it.

func (n *keeperNode) setUnits(id string, u uint64) {
	if err := n.k.JudgeSeatUnits.Set(n.ctx, id, u); err != nil {
		n.t.Fatal(err)
	}
}

// openJury writes a sealed jury in its commit phase: its round, its anchored members, and the seals given.
func (n *keeperNode) openJury(jury, members string, sealers ...string) {
	h := n.ctx.BlockHeight()
	if err := n.k.VerdictRounds.Set(n.ctx, jury, jobstypes.VerdictRound{JuryKey: jury, Round: 1, CommitEnd: h + testCommit,
		RevealEnd: h + testCommit + 10, MaxRounds: 1, CommitBlocks: testCommit, RevealBlocks: 10}); err != nil {
		n.t.Fatal(err)
	}
	n.anchor(jury, members, sealers...)
}

// anchor writes members and seals with no round: a jury in the open, or one that concluded.
func (n *keeperNode) anchor(jury, members string, sealers ...string) {
	if err := n.k.AuditCommittee.Set(n.ctx, jury, members); err != nil {
		n.t.Fatal(err)
	}
	for _, mid := range sealers {
		if err := n.k.VerdictSeals.Set(n.ctx, collections.Join(jury, mid), jobstypes.VerdictSeal{JuryKey: jury, MinerId: mid,
			Round: 1, Seal: strings.Repeat("ab", 32), ChainId: testChainID}); err != nil {
			n.t.Fatal(err)
		}
	}
}

func newTestService(t *testing.T, n *keeperNode, key *secp256k1.PrivKey) *service {
	t.Helper()
	addr, err := addressOf(key)
	if err != nil {
		t.Fatal(err)
	}
	return &service{r: reader{n: n}, key: key, addr: addr,
		cfg: config{margin: testMargin, gasPrice: sdkmath.LegacyMustNewDecFromStr("0.0025"), maxFee: 1_000_000, chainID: testChainID, pendingBlocks: 10},
		now: func() time.Time { return n.timeOf(n.version()).Add(2 * time.Second) },
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func testKey(t *testing.T) (*secp256k1.PrivKey, string) {
	t.Helper()
	k := secp256k1.GenPrivKey()
	addr, err := addressOf(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, addr
}
