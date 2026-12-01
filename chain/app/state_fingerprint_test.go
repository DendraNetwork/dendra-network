package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	emissionkeeper "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The state fingerprint bench. A fresh application runs a fixed script of signed transactions through
// FinalizeBlock and Commit, the path of every block on a node. The script uses only messages and fields
// that exist on the trees it compares, and builds every key from a fixed secret, so two trees that differ
// by a rule run the same bytes and their states can be compared key by key.
//
// With DENDRA_FINGERPRINT_OUT set to a directory, the test writes there the app hash of each height
// (apphash.txt), each transaction's CheckTx and FinalizeBlock outcome (txs.txt), a few decoded facts per
// height (facts.txt) and, per height, every key of every KV store as `store|key_hex|sha256(value)|
// collection|actors` (dump-NN.txt), the collection named from the module's collections schema where it
// has one. Without it, the test checks that the script is deterministic and that the rules of the fee
// invariants change hold on this tree.
//
// The script, one block per line:
//
//	2  five miners register with a valid encryption key and declare as judges, with no fee; a paid transfer
//	3  a client opens a job (paid)
//	4  the job's primary commits, with no fee
//	5  a registration with an empty encryption key, with no fee
//	6  before the block, the optimistic settlement at the full hold is written in the state, outside any
//	   transaction, as an upgrade's migration would: a vote does not change verification_mode
//	   (x/jobs/keeper/msg_update_params.go::UpdateParams). Then two governance proposals in that mode:
//	   hold_bps 5000, then 10000 (paid)
//	7  the delegator votes yes on both (paid)
//	8  a sealed verdict for miner m1, by its operator and by an outsider, with no fee
//	9  a revealed verdict, the same two ways
//	10 the voting period ends and x/gov executes both proposals; a paid transfer
//	11 an empty block
//
// In a block the SDK's fee rule asks no minimum gas price (`ante.go::validatorMinGasPriceFee` checks
// it only when IsCheckTx), so a transaction with no fee that is not exempt still runs in a block. The
// mempool's answer is measured apart: the transactions marked `check` also go through CheckTx against a
// validator price of fingerprintMinGasPrice.

const (
	fingerprintChainID         = "state-fingerprint"
	fingerprintGas             = 1_500_000
	fingerprintStake           = 100_000
	fingerprintJob             = "fp-job"
	fingerprintHeights         = 11
	fingerprintVoting          = 4 * time.Second
	fingerprintMinGasPrice     = "0.001udndr"
	fingerprintHold5000        = "Optimistic mode at hold_bps 5000"
	fingerprintHold10000       = "Optimistic mode at hold_bps 10000"
	fingerprintRedundantHeight = 2 // the first block with transactions, before which the redundant settlement is written
	fingerprintArmHeight       = 6 // the block of the proposals, before which the optimistic settlement is armed
)

var fingerprintStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// fingerprintFee pays the validator price of fingerprintMinGasPrice for fingerprintGas.
func fingerprintFee() sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("udndr", 2_000)) }

type fingerprintActor struct {
	name    string
	key     *secp256k1.PrivKey
	addr    sdk.AccAddress
	address string
	id      string
}

// fingerprintLabel names what a key may hold: an actor's address or miner id, a module account, the validator.
type fingerprintLabel struct {
	name   string
	addr   []byte
	bech32 string
	id     string
}

type fingerprintWorld struct {
	order  []string
	actors map[string]fingerprintActor
	byID   map[string]string
	labels []fingerprintLabel
	valKey cmted25519.PrivKey
}

func newFingerprintWorld(t *testing.T) *fingerprintWorld {
	t.Helper()
	w := &fingerprintWorld{
		order:  []string{"delegator", "client", "outsider", "m1", "m2", "m3", "m4", "m5", "b"},
		actors: map[string]fingerprintActor{},
		byID:   map[string]string{},
		valKey: cmted25519.GenPrivKeyFromSecret([]byte("dendra state fingerprint validator")),
	}
	for _, name := range w.order {
		key := secp256k1.GenPrivKeyFromSecret([]byte("dendra state fingerprint " + name))
		addr := sdk.AccAddress(key.PubKey().Address())
		id, err := jobstypes.DeriveMinerID(addr)
		require.NoError(t, err)
		w.actors[name] = fingerprintActor{name: name, key: key, addr: addr, address: addr.String(), id: id}
		w.byID[id] = name
		w.labels = append(w.labels, fingerprintLabel{name: name, addr: addr, bech32: addr.String(), id: id})
	}
	for _, module := range []string{jobstypes.ModuleName, authtypes.FeeCollectorName, distrtypes.ModuleName,
		stakingtypes.BondedPoolName, stakingtypes.NotBondedPoolName, govtypes.ModuleName, emissiontypes.ModuleName} {
		addr := authtypes.NewModuleAddress(module)
		w.labels = append(w.labels, fingerprintLabel{name: "module:" + module, addr: addr, bech32: addr.String()})
	}
	val := sdk.ValAddress(w.valKey.PubKey().Address())
	w.labels = append(w.labels, fingerprintLabel{name: "validator", addr: val, bech32: val.String()})
	sort.Slice(w.labels, func(i, j int) bool { return w.labels[i].name < w.labels[j].name })
	return w
}

// tags lists the labels whose address (raw or bech32) or miner id the key contains.
func (w *fingerprintWorld) tags(key []byte) string {
	var tags []string
	for _, l := range w.labels {
		if bytes.Contains(key, l.addr) || bytes.Contains(key, []byte(l.bech32)) || (l.id != "" && bytes.Contains(key, []byte(l.id))) {
			tags = append(tags, l.name)
		}
	}
	return strings.Join(tags, ",")
}

func (w *fingerprintWorld) label(minerID string) string {
	if name, ok := w.byID[minerID]; ok {
		return name
	}
	return minerID
}

func fingerprintHex(s string) string {
	sum := sha256.Sum256([]byte("dendra state fingerprint " + s))
	return hex.EncodeToString(sum[:])
}

// fingerprintGenesis builds the genesis with this binary: one validator bonded by the delegator, every actor
// funded, and a voting period of fingerprintVoting so that x/gov executes the proposals within the script.
func fingerprintGenesis(t *testing.T, w *fingerprintWorld) ([]byte, *cmttypes.ValidatorSet) {
	t.Helper()
	codecApp := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()},
		baseapp.SetChainID(fingerprintChainID))
	defer codecApp.Close()
	cdc := codecApp.AppCodec()
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(w.valKey.PubKey(), 1)})
	accounts := make([]authtypes.GenesisAccount, 0, len(w.order))
	balances := make([]banktypes.Balance, 0, len(w.order)+1)
	for i, name := range w.order {
		a := w.actors[name]
		accounts = append(accounts, authtypes.NewBaseAccount(a.addr, a.key.PubKey(), uint64(i), 0))
		coins := sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1_000_000_000)))
		if name == "delegator" {
			coins = coins.Add(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000)))
		}
		balances = append(balances, banktypes.Balance{Address: a.address, Coins: coins})
	}
	// The emission module refuses a genesis whose Reserve its account does not hold.
	balances = append(balances, banktypes.Balance{
		Address: authtypes.NewModuleAddress(emissiontypes.ModuleName).String(),
		Coins:   sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(emissionkeeper.GenesisReserveU))),
	})
	genesis, err := simtestutil.GenesisStateWithValSet(cdc, codecApp.DefaultGenesis(), valSet, accounts, balances...)
	require.NoError(t, err)
	var gov govv1.GenesisState
	cdc.MustUnmarshalJSON(genesis[govtypes.ModuleName], &gov)
	voting, expedited := fingerprintVoting, fingerprintVoting/2
	gov.Params.VotingPeriod, gov.Params.ExpeditedVotingPeriod = &voting, &expedited
	genesis[govtypes.ModuleName] = cdc.MustMarshalJSON(&gov)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet
}

// fingerprintOptimistic arms the optimistic mode with every requirement of that mode met, at the given hold.
func fingerprintOptimistic(p jobstypes.Params, hold uint64) jobstypes.Params {
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.CommitteeRevealDelay = 1
	p.HoldBps = hold
	return p
}

type fingerprintTx struct {
	label string
	paid  bool
	check bool
	build func(c *fingerprintChain) (signer string, msg sdk.Msg)
}

// fingerprintScript is the fixed script, by height. Labels name the case they measure: a and e must leave
// the same state on any tree, b, c and d are the rules under comparison.
func fingerprintScript() map[int64][]fingerprintTx {
	register := func(name, enc string) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			a := c.world.actors[name]
			return name, &jobstypes.MsgCreateMiner{Creator: a.address, Operator: a.address, MinerId: a.id,
				Stake: fingerprintStake, EncPubkey: enc}
		}
	}
	declare := func(name string) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			a := c.world.actors[name]
			return name, &jobstypes.MsgDeclareJudge{Creator: a.address, MinerId: a.id, Judge: true}
		}
	}
	send := func(c *fingerprintChain) (string, sdk.Msg) {
		from, to := c.world.actors["client"], c.world.actors["outsider"]
		return "client", &banktypes.MsgSend{FromAddress: from.address, ToAddress: to.address,
			Amount: sdk.NewCoins(sdk.NewInt64Coin("udndr", 1_000))}
	}
	open := func(c *fingerprintChain) (string, sdk.Msg) {
		return "client", &jobstypes.MsgOpenJob{Creator: c.world.actors["client"].address, JobId: fingerprintJob, Fee: 1_000}
	}
	commit := func(c *fingerprintChain) (string, sdk.Msg) {
		q, err := jobskeeper.NewQueryServerImpl(c.app.JobsKeeper).AssignedCommittee(c.ctx(),
			&jobstypes.QueryAssignedCommitteeRequest{JobId: fingerprintJob})
		require.NoError(c.t, err)
		require.NotEmpty(c.t, q.Members, "the job's committee is anchored at its opening")
		primary := c.world.label(q.Members[0])
		a, ok := c.world.actors[primary]
		require.True(c.t, ok, "the primary %s is one of the script's miners", q.Members[0])
		return primary, &jobstypes.MsgCreateCommit{Creator: a.address, JobId: fingerprintJob + "__" + a.id, ResultCommit: appEmbeddingHashOf("1,0"), AnswerHash: appTestAnswerHash}
	}
	propose := func(title string, hold uint64) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			ctx := c.ctx()
			p, err := c.app.JobsKeeper.Params.Get(ctx)
			require.NoError(c.t, err)
			gp, err := c.app.GovKeeper.Params.Get(ctx)
			require.NoError(c.t, err)
			gov := authtypes.NewModuleAddress(govtypes.ModuleName)
			require.Equal(c.t, []byte(gov), c.app.JobsKeeper.GetAuthority(), "x/jobs is governed by x/gov")
			update := &jobstypes.MsgUpdateParams{Authority: gov.String(), Params: fingerprintOptimistic(p, hold)}
			msg, err := govv1.NewMsgSubmitProposal([]sdk.Msg{update}, sdk.NewCoins(gp.MinDeposit...),
				c.world.actors["delegator"].address, "", title, "State fingerprint bench", false)
			require.NoError(c.t, err)
			return "delegator", msg
		}
	}
	vote := func(title string) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			id, ok := uint64(0), false
			require.NoError(c.t, c.app.GovKeeper.Proposals.Walk(c.ctx(), nil, func(pid uint64, p govv1.Proposal) (bool, error) {
				if p.Title == title {
					id, ok = pid, true
				}
				return ok, nil
			}))
			require.True(c.t, ok, "the proposal %q was submitted", title)
			return "delegator", govv1.NewMsgVote(c.world.actors["delegator"].addr, id, govv1.OptionYes, "")
		}
	}
	seal := func(signer string) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			return signer, &jobstypes.MsgSealVerdict{Creator: c.world.actors[signer].address, JobId: fingerprintJob,
				MinerId: c.world.actors["m1"].id, Jury: jobstypes.JuryKind_JURY_KIND_AUDIT, Round: 1, Seal: fingerprintHex("seal")}
		}
	}
	reveal := func(signer string) func(*fingerprintChain) (string, sdk.Msg) {
		return func(c *fingerprintChain) (string, sdk.Msg) {
			return signer, &jobstypes.MsgRevealVerdict{Creator: c.world.actors[signer].address, JobId: fingerprintJob,
				MinerId: c.world.actors["m1"].id, Jury: jobstypes.JuryKind_JURY_KIND_AUDIT, Round: 1,
				Vote: jobstypes.VerdictVote_VERDICT_VOTE_VALID, Salt: fingerprintHex("salt")}
		}
	}

	miners := []string{"m1", "m2", "m3", "m4", "m5"}
	script := map[int64][]fingerprintTx{}
	for _, m := range miners {
		script[2] = append(script[2], fingerprintTx{label: "a-register-" + m, check: m == "m1", build: register(m, fingerprintHex("enc "+m))})
	}
	for _, m := range miners {
		script[2] = append(script[2], fingerprintTx{label: "e-declare-judge-" + m, build: declare(m)})
	}
	script[2] = append(script[2], fingerprintTx{label: "e-send", paid: true, build: send})
	script[3] = []fingerprintTx{{label: "e-open-job", paid: true, build: open}}
	script[4] = []fingerprintTx{{label: "e-commit-primary", build: commit}}
	script[5] = []fingerprintTx{{label: "b-register-no-enc", check: true, build: register("b", "")}}
	script[6] = []fingerprintTx{
		{label: "c-propose-hold-5000", paid: true, build: propose(fingerprintHold5000, 5000)},
		{label: "c-propose-hold-10000", paid: true, build: propose(fingerprintHold10000, 10000)},
	}
	script[7] = []fingerprintTx{
		{label: "c-vote-hold-5000", paid: true, build: vote(fingerprintHold5000)},
		{label: "c-vote-hold-10000", paid: true, build: vote(fingerprintHold10000)},
	}
	script[8] = []fingerprintTx{
		{label: "d-seal-operator", check: true, build: seal("m1")},
		{label: "d-seal-outsider", check: true, build: seal("outsider")},
	}
	script[9] = []fingerprintTx{
		{label: "d-reveal-operator", check: true, build: reveal("m1")},
		{label: "d-reveal-outsider", check: true, build: reveal("outsider")},
	}
	script[10] = []fingerprintTx{{label: "e-send-after-vote", paid: true, build: send}}
	return script
}

type fingerprintTxResult struct {
	height int64
	index  int
	label  string
	signer string
	check  int64 // the CheckTx code, -1 when the transaction was not checked
	code   uint32
	gas    int64
	log    string
}

type fingerprintFact struct {
	height     int64
	kind, name string
	value      string
}

type fingerprintRecord struct {
	hashes []string
	txs    []fingerprintTxResult
	facts  []fingerprintFact
	dumps  map[int64][]string
}

func (r *fingerprintRecord) tx(t *testing.T, label string) fingerprintTxResult {
	t.Helper()
	for _, tx := range r.txs {
		if tx.label == label {
			return tx
		}
	}
	require.Failf(t, "no such transaction", "%s", label)
	return fingerprintTxResult{}
}

// fact returns the fact at that height, or "absent".
func (r *fingerprintRecord) fact(height int64, kind, name string) string {
	for _, f := range r.facts {
		if f.height == height && f.kind == kind && f.name == name {
			return f.value
		}
	}
	return "absent"
}

type fingerprintPrefix struct {
	prefix []byte
	name   string
}

type fingerprintChain struct {
	t      *testing.T
	app    *App
	valSet *cmttypes.ValidatorSet
	world  *fingerprintWorld
	rec    *fingerprintRecord
	dumps  bool
	schema map[string][]fingerprintPrefix
}

// fingerprintSchemas maps each store to the prefixes of the collections its keeper declares.
func fingerprintSchemas(a *App) map[string][]fingerprintPrefix {
	out := map[string][]fingerprintPrefix{}
	add := func(store string, s collections.Schema) {
		for _, c := range s.ListCollections() {
			out[store] = append(out[store], fingerprintPrefix{prefix: c.GetPrefix(), name: c.GetName()})
		}
	}
	add(jobstypes.StoreKey, a.JobsKeeper.Schema)
	add(emissiontypes.StoreKey, a.EmissionKeeper.Schema)
	add(govtypes.StoreKey, a.GovKeeper.Schema)
	add(authtypes.StoreKey, a.AuthKeeper.Schema)
	add(distrtypes.StoreKey, a.DistrKeeper.Schema)
	if bank, ok := a.BankKeeper.(bankkeeper.BaseKeeper); ok {
		add(banktypes.StoreKey, bank.Schema)
	}
	return out
}

// collection names the collection whose prefix is the longest one the key starts with, "-" for none.
func (c *fingerprintChain) collection(store string, key []byte) string {
	name, best := "-", -1
	for _, p := range c.schema[store] {
		if len(p.prefix) > best && bytes.HasPrefix(key, p.prefix) {
			name, best = p.name, len(p.prefix)
		}
	}
	return name
}

func (c *fingerprintChain) ctx() sdk.Context {
	h := c.app.LastBlockHeight()
	return c.app.NewUncachedContext(false, cmtproto.Header{Height: h, ChainID: fingerprintChainID}).
		WithHeaderInfo(header.Info{Height: h, ChainID: fingerprintChainID})
}

// block signs the script's transactions of this height on the last committed state, checks the marked
// ones, finalizes the block, commits it and records what it left.
func (c *fingerprintChain) block(height int64, txs []fingerprintTx) {
	t := c.t
	ctx := c.ctx()
	seqs := map[string]uint64{}
	raw := make([][]byte, 0, len(txs))
	results := make([]fingerprintTxResult, 0, len(txs))
	for i, tx := range txs {
		signer, msg := tx.build(c)
		a := c.world.actors[signer]
		account := c.app.AuthKeeper.GetAccount(ctx, a.addr)
		require.NotNil(t, account, "%s has an account", signer)
		seq, ok := seqs[signer]
		if !ok {
			seq = account.GetSequence()
		}
		fee := sdk.NewCoins()
		if tx.paid {
			fee = fingerprintFee()
		}
		signed, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(height*1000+int64(i))), c.app.TxConfig(),
			[]sdk.Msg{msg}, fee, fingerprintGas, fingerprintChainID, []uint64{account.GetAccountNumber()}, []uint64{seq}, a.key)
		require.NoError(t, err)
		bz, err := c.app.TxConfig().TxEncoder()(signed)
		require.NoError(t, err)
		seqs[signer] = seq + 1
		result := fingerprintTxResult{height: height, index: i, label: tx.label, signer: signer, check: -1}
		if tx.check {
			rsp, err := c.app.CheckTx(&abci.RequestCheckTx{Tx: bz, Type: abci.CheckTxType_New})
			require.NoError(t, err)
			result.check = int64(rsp.Code)
		}
		raw = append(raw, bz)
		results = append(results, result)
	}
	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height, Time: fingerprintStart.Add(time.Duration(height-1) * time.Second),
		Hash: fingerprintHashOf(fmt.Sprintf("block %d", height)), Txs: raw,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	require.Len(t, rsp.TxResults, len(txs))
	for i, r := range rsp.TxResults {
		results[i].code, results[i].gas = r.Code, r.GasUsed
		results[i].log = r.Log
	}
	_, err = c.app.Commit()
	require.NoError(t, err)
	require.Equal(t, rsp.AppHash, c.app.LastCommitID().Hash, "the committed hash is the one FinalizeBlock announced")
	c.rec.hashes = append(c.rec.hashes, fmt.Sprintf("%d|%X", height, rsp.AppHash))
	c.rec.txs = append(c.rec.txs, results...)
	c.recordFacts(height)
	if c.dumps {
		c.rec.dumps[height] = c.dump()
	}
}

func fingerprintHashOf(s string) []byte {
	sum := sha256.Sum256([]byte("dendra state fingerprint " + s))
	return sum[:]
}

// recordFacts decodes, at this height, what the rules under comparison write.
func (c *fingerprintChain) recordFacts(h int64) {
	t, ctx, k := c.t, c.ctx(), c.app.JobsKeeper
	add := func(kind, name, value string) {
		c.rec.facts = append(c.rec.facts, fingerprintFact{height: h, kind: kind, name: name, value: value})
	}
	require.NoError(t, k.FreeUse.Walk(ctx, nil, func(id string, u jobstypes.FreeUse) (bool, error) {
		add("free_use", c.world.label(id), fmt.Sprintf("%d,%d", u.Height, u.Count))
		return false, nil
	}))
	if u, err := k.FreeUseBlock.Get(ctx); err == nil {
		add("free_use_block", "-", fmt.Sprintf("%d,%d", u.Height, u.Count))
	} else {
		require.ErrorIs(t, err, collections.ErrNotFound)
	}
	var miners []string
	require.NoError(t, k.Miner.Walk(ctx, nil, func(id string, _ jobstypes.Miner) (bool, error) {
		miners = append(miners, c.world.label(id))
		return false, nil
	}))
	sort.Strings(miners)
	add("miners", "-", strings.Join(miners, ","))
	p, err := k.Params.Get(ctx)
	require.NoError(t, err)
	add("params", "-", fmt.Sprintf("mode=%d,hold=%d", p.VerificationMode, p.HoldBps))
	require.NoError(t, c.app.GovKeeper.Proposals.Walk(ctx, nil, func(id uint64, p govv1.Proposal) (bool, error) {
		add("proposal", p.Title, fmt.Sprintf("%d,%s,%s", id, p.Status, p.FailedReason))
		return false, nil
	}))
	for _, l := range c.world.labels {
		if l.name == "b" || l.name == "m1" || l.name == "module:"+jobstypes.ModuleName {
			add("balance", l.name, c.app.BankKeeper.GetBalance(ctx, l.addr, "udndr").Amount.String())
		}
	}
	// x/staking stores at each height a header whose AppHash is the state root of the height before
	// (baseapp/abci.go, FinalizeBlock: `AppHash: app.LastCommitID().Hash`), so one divergence makes every
	// later record differ. The embedded hash and a digest of the rest tell that propagation from a change.
	hi, err := c.app.StakingKeeper.GetHistoricalInfo(ctx, h)
	require.NoError(t, err)
	embedded := hi.Header.AppHash
	hi.Header.AppHash = nil
	bz, err := c.app.AppCodec().Marshal(&hi)
	require.NoError(t, err)
	rest := sha256.Sum256(bz)
	add("historical_info", "-", fmt.Sprintf("%X,%x", embedded, rest))
}

// dump lists every key of every KV store, stores by name and keys in store order.
func (c *fingerprintChain) dump() []string {
	keys := c.app.GetStoreKeys()
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name() < keys[j].Name() })
	var lines []string
	for _, key := range keys {
		if _, ok := key.(*storetypes.KVStoreKey); !ok {
			continue
		}
		it := c.app.CommitMultiStore().GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			sum := sha256.Sum256(it.Value())
			lines = append(lines, fmt.Sprintf("%s|%x|%x|%s|%s", key.Name(), it.Key(), sum,
				c.collection(key.Name(), it.Key()), c.world.tags(it.Key())))
		}
		require.NoError(c.t, it.Close())
	}
	return lines
}

// runFingerprint starts a fresh chain from the script's genesis and runs the whole script.
func runFingerprint(t *testing.T, dumps bool) *fingerprintRecord {
	t.Helper()
	world := newFingerprintWorld(t)
	state, valSet := fingerprintGenesis(t, world)
	a := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()},
		baseapp.SetChainID(fingerprintChainID), baseapp.SetMinGasPrices(fingerprintMinGasPrice))
	defer a.Close()
	_, err := a.InitChain(&abci.RequestInitChain{
		ChainId: fingerprintChainID, Time: fingerprintStart, InitialHeight: 1,
		ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state,
	})
	require.NoError(t, err)
	c := &fingerprintChain{t: t, app: a, valSet: valSet, world: world, dumps: dumps,
		rec: &fingerprintRecord{dumps: map[int64][]string{}}, schema: fingerprintSchemas(a)}
	script := fingerprintScript()
	for h := int64(1); h <= fingerprintHeights; h++ {
		if h == fingerprintRedundantHeight {
			c.writeRedundant()
		}
		if h == fingerprintArmHeight {
			c.armOptimistic()
		}
		c.block(h, script[h])
	}
	return c.rec
}

// writeRedundant writes the redundant settlement the script was written on (redundant_params_fixture_test.go::
// appRedundant) into the application's own store, read by the next block. Since G160 the genesis is optimistic
// (types/params.go::DefaultParams) and Validate refuses mode 0 at InitGenesis, so the set is written after the
// genesis, once block 1, which carries no transaction, is committed: the script's transactions run on the set
// they ran on before G160, until armOptimistic arms mode 1.
func (c *fingerprintChain) writeRedundant() {
	ctx := c.ctx()
	p, err := c.app.JobsKeeper.Params.Get(ctx)
	require.NoError(c.t, err)
	redundant := appRedundant(p)
	appRequireSettable(c.t, redundant)
	require.NoError(c.t, c.app.JobsKeeper.Params.Set(ctx, redundant))
}

// armOptimistic writes the optimistic settlement at the full hold into the application's own store, read by
// the next block, the way an upgrade's migration sets it: a vote may not change verification_mode, so the
// proposals of case c are voted in that mode instead of switching to it.
func (c *fingerprintChain) armOptimistic() {
	ctx := c.ctx()
	p, err := c.app.JobsKeeper.Params.Get(ctx)
	require.NoError(c.t, err)
	armed := fingerprintOptimistic(p, 10000)
	require.NoError(c.t, armed.Validate(), "the armed set is one a migration may write")
	require.NoError(c.t, c.app.JobsKeeper.Params.Set(ctx, armed))
}

func writeFingerprint(t *testing.T, dir string, r *fingerprintRecord) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	write := func(name string, lines []string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	}
	clean := strings.NewReplacer("|", "/", "\n", " ", "\r", " ")
	write("apphash.txt", r.hashes)
	var txs []string
	for _, tx := range r.txs {
		text := clean.Replace(tx.log)
		if len(text) > 300 {
			text = text[:300]
		}
		txs = append(txs, fmt.Sprintf("%d|%d|%s|%s|%d|%d|%d|%s", tx.height, tx.index, tx.label, tx.signer, tx.check, tx.code, tx.gas, text))
	}
	write("txs.txt", txs)
	var facts []string
	for _, f := range r.facts {
		facts = append(facts, fmt.Sprintf("%d|%s|%s|%s", f.height, f.kind, f.name, clean.Replace(f.value)))
	}
	write("facts.txt", facts)
	for h, lines := range r.dumps {
		write(fmt.Sprintf("dump-%02d.txt", h), lines)
	}
}

// requireFingerprintPremises checks what the script assumes on every tree it compares: the transactions of
// cases a, c and e run, the handler refuses every verdict (no jury is seated, and the outsider holds no
// seat), and the proposal at hold 10000 passes.
func requireFingerprintPremises(t *testing.T, r *fingerprintRecord) {
	t.Helper()
	for _, tx := range r.txs {
		switch {
		case strings.HasPrefix(tx.label, "a-"), strings.HasPrefix(tx.label, "c-"), strings.HasPrefix(tx.label, "e-"):
			require.Zero(t, tx.code, "%s at height %d: %s", tx.label, tx.height, tx.log)
		case strings.HasSuffix(tx.label, "-operator"):
			require.Contains(t, tx.log, "no sealed jury is open", tx.label)
		case strings.HasSuffix(tx.label, "-outsider"):
			require.Contains(t, tx.log, "only the miner's operator may vote", tx.label)
		}
		if strings.HasPrefix(tx.label, "d-") {
			require.NotZero(t, tx.code, tx.label)
		}
	}
	require.Zero(t, r.tx(t, "a-register-m1").check, "a registration with a valid key is free in the mempool")
	require.True(t, strings.HasPrefix(r.fact(fingerprintHeights, "proposal", fingerprintHold10000), "2,PROPOSAL_STATUS_PASSED,"))
	require.Equal(t, "mode=1,hold=10000", r.fact(fingerprintHeights, "params", "-"))
	require.NotContains(t, r.fact(fingerprintHeights, "proposal", fingerprintHold5000), "VOTING_PERIOD")
}

// requireFingerprintRules checks the rules of the fee invariants change on this tree.
func requireFingerprintRules(t *testing.T, r *fingerprintRecord) {
	t.Helper()
	insufficient := int64(sdkerrors.ErrInsufficientFee.ABCICode())

	// b: a registration without an encryption key is not free work. The mempool refuses it at the ante
	// under a validator price; in a block it runs and the handler refuses it. No miner, no bond, no quota.
	b := r.tx(t, "b-register-no-enc")
	require.Equal(t, insufficient, b.check, "b in CheckTx")
	require.NotZero(t, b.code, "b in the block")
	require.Contains(t, b.log, "enc_pubkey")
	require.NotContains(t, strings.Split(r.fact(fingerprintHeights, "miners", "-"), ","), "b")
	require.Equal(t, "absent", r.fact(fingerprintHeights, "free_use", "b"))
	require.Equal(t, "1000000000", r.fact(fingerprintHeights, "balance", "b"), "b paid neither a bond nor a fee")

	// c: in optimistic mode, a partial hold is refused at execution; the full hold passes.
	p := r.fact(fingerprintHeights, "proposal", fingerprintHold5000)
	require.True(t, strings.HasPrefix(p, "1,PROPOSAL_STATUS_FAILED,"), p)
	require.Contains(t, p, "hold_bps")

	// d: a verdict signed by the miner's operator is free work, one by anyone else is not.
	require.Zero(t, r.tx(t, "d-seal-operator").check)
	require.Equal(t, insufficient, r.tx(t, "d-seal-outsider").check)
	require.Zero(t, r.tx(t, "d-reveal-operator").check)
	require.Equal(t, insufficient, r.tx(t, "d-reveal-outsider").check)
	require.Equal(t, "8,1", r.fact(8, "free_use", "m1"), "the operator's seal used m1's quota, the outsider's did not")
	require.Equal(t, "8,1", r.fact(8, "free_use_block", "-"))
	require.Equal(t, "9,1", r.fact(9, "free_use", "m1"))
	require.Equal(t, "9,1", r.fact(9, "free_use_block", "-"))
}

// TestStateFingerprint runs the script twice on fresh chains: the app hash of every height must repeat.
// With DENDRA_FINGERPRINT_OUT it writes the first run there and checks the script's premises only, so
// that the base tree can be fingerprinted too; without it, it also checks this tree's rules.
func TestStateFingerprint(t *testing.T) {
	out := os.Getenv("DENDRA_FINGERPRINT_OUT")
	first := runFingerprint(t, out != "")
	if out != "" {
		writeFingerprint(t, out, first)
	}
	second := runFingerprint(t, false)
	require.Equal(t, first.hashes, second.hashes, "two fresh chains on the same script give the same app hash at every height")
	require.Equal(t, first.txs, second.txs)
	requireFingerprintPremises(t, first)
	if out != "" {
		return
	}
	requireFingerprintRules(t, first)
}
