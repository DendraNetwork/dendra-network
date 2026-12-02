package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const sanctionReplays = 24

type sanctionActor struct {
	key     cryptotypes.PrivKey
	address string
	id      string
}

type sanctionMessage struct {
	actor sanctionActor
	msg   sdk.Msg
}

// Compare stores in name/key order so the first diagnostic is reproducible.
func sanctionFirstDifference(a, b *App) string {
	keys := a.GetStoreKeys()
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name() < keys[j].Name() })
	for _, key := range keys {
		if _, ok := key.(*storetypes.KVStoreKey); !ok {
			continue
		}
		left := a.CommitMultiStore().GetKVStore(key).Iterator(nil, nil)
		right := b.CommitMultiStore().GetKVStore(b.GetKey(key.Name())).Iterator(nil, nil)
		var difference string
		for left.Valid() || right.Valid() {
			switch {
			case !left.Valid():
				difference = fmt.Sprintf("store=%s key=%X absent on left", key.Name(), right.Key())
			case !right.Valid():
				difference = fmt.Sprintf("store=%s key=%X absent on right", key.Name(), left.Key())
			case !bytes.Equal(left.Key(), right.Key()):
				first := left.Key()
				if bytes.Compare(right.Key(), first) < 0 {
					first = right.Key()
				}
				difference = fmt.Sprintf("store=%s key=%X missing on one side", key.Name(), first)
			case !bytes.Equal(left.Value(), right.Value()):
				difference = fmt.Sprintf("store=%s key=%X left=%X right=%X", key.Name(), left.Key(), left.Value(), right.Value())
			}
			if difference != "" {
				break
			}
			left.Next()
			right.Next()
		}
		left.Close()
		right.Close()
		if difference != "" {
			return difference
		}
	}
	return "no differing persistent KV key"
}

func sanctionCompare(t *testing.T, a, b *guardChain, height int64, left, right []byte) {
	t.Helper()
	if !bytes.Equal(left, right) {
		t.Fatalf("sanction replay diverged at height %d: %s; hashes %X / %X", height,
			sanctionFirstDifference(a.app, b.app), left, right)
	}
}

// sanctionResponseDifference names the first field of two FinalizeBlock responses to one block that the
// next headers commit to, or returns "" when two nodes holding them would sign the same next block. The
// app hash is not enough: CometBFT also carries the results hash (Code, Data, GasWanted and GasUsed of
// every transaction, types.NewResults) as LastResultsHash, the validator updates through
// NextValidatorsHash and the consensus parameter updates through ConsensusHash. Two nodes at one app
// hash whose GasUsed differs fork at the next block. Logs, events, infos and codespaces stay out, as
// they stay out of consensus.
func sanctionResponseDifference(left, right *abci.ResponseFinalizeBlock) string {
	if !bytes.Equal(left.AppHash, right.AppHash) {
		return fmt.Sprintf("app hash %X / %X", left.AppHash, right.AppHash)
	}
	if l, r := cmttypes.NewResults(left.TxResults).Hash(), cmttypes.NewResults(right.TxResults).Hash(); !bytes.Equal(l, r) {
		if len(left.TxResults) != len(right.TxResults) {
			return fmt.Sprintf("results hash %X / %X: %d / %d transaction results", l, r, len(left.TxResults), len(right.TxResults))
		}
		for i, x := range left.TxResults {
			y := right.TxResults[i]
			if x.Code != y.Code || !bytes.Equal(x.Data, y.Data) || x.GasWanted != y.GasWanted || x.GasUsed != y.GasUsed {
				return fmt.Sprintf("results hash %X / %X: tx %d code %d / %d, data %X / %X, gas_wanted %d / %d, gas_used %d / %d",
					l, r, i, x.Code, y.Code, x.Data, y.Data, x.GasWanted, y.GasWanted, x.GasUsed, y.GasUsed)
			}
		}
		return fmt.Sprintf("results hash %X / %X with no differing transaction field", l, r)
	}
	// Each update is compared in its wire form, inside an otherwise empty response.
	updates := []struct {
		name  string
		left  abci.ResponseFinalizeBlock
		right abci.ResponseFinalizeBlock
	}{
		{"validator updates", abci.ResponseFinalizeBlock{ValidatorUpdates: left.ValidatorUpdates}, abci.ResponseFinalizeBlock{ValidatorUpdates: right.ValidatorUpdates}},
		{"consensus parameter updates", abci.ResponseFinalizeBlock{ConsensusParamUpdates: left.ConsensusParamUpdates}, abci.ResponseFinalizeBlock{ConsensusParamUpdates: right.ConsensusParamUpdates}},
	}
	for _, u := range updates {
		l, lErr := u.left.Marshal()
		r, rErr := u.right.Marshal()
		if lErr != nil || rErr != nil {
			return fmt.Sprintf("%s cannot be encoded: %v / %v", u.name, lErr, rErr)
		}
		if !bytes.Equal(l, r) {
			return fmt.Sprintf("%s %X / %X", u.name, l, r)
		}
	}
	return ""
}

// sanctionCompareResponses stops the replay at the first block whose two responses differ on a field the
// chain commits to, with the first differing store key when the app hash is the field.
func sanctionCompareResponses(t *testing.T, a, b *guardChain, height int64, left, right *abci.ResponseFinalizeBlock) {
	t.Helper()
	if difference := sanctionResponseDifference(left, right); difference != "" {
		if !bytes.Equal(left.AppHash, right.AppHash) {
			difference += "; " + sanctionFirstDifference(a.app, b.app)
		}
		t.Fatalf("sanction replay diverged at height %d: %s", height, difference)
	}
}

// Transactions are signed once from the left state; both nodes receive identical bytes.
func sanctionBlock(t *testing.T, a, b *guardChain, messages ...sanctionMessage) {
	t.Helper()
	height := a.app.LastBlockHeight() + 1
	sanctionBlockAt(t, a, b, guardStart.Add(time.Duration(height-1)*time.Second), messages...)
}

// sanctionBlockAt is sanctionBlock at the block time the caller chooses, later than the previous block's.
func sanctionBlockAt(t *testing.T, a, b *guardChain, when time.Time, messages ...sanctionMessage) {
	t.Helper()
	height := a.app.LastBlockHeight() + 1
	seqs := map[string]uint64{}
	txs := make([][]byte, 0, len(messages))
	for i, message := range messages {
		addr := sdk.AccAddress(message.actor.key.PubKey().Address())
		account := a.app.AuthKeeper.GetAccount(a.headCtx(), addr)
		require.NotNil(t, account)
		seq, ok := seqs[message.actor.address]
		if !ok {
			seq = account.GetSequence()
		}
		tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(height*1000+int64(i))), a.app.TxConfig(),
			[]sdk.Msg{message.msg}, sdk.NewCoins(), 20_000_000, guardChainID,
			[]uint64{account.GetAccountNumber()}, []uint64{seq}, message.actor.key)
		require.NoError(t, err)
		encoded, err := a.app.TxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		txs = append(txs, encoded)
		seqs[message.actor.address] = seq + 1
	}
	var responses [2]*abci.ResponseFinalizeBlock
	for i, chain := range []*guardChain{a, b} {
		// Same seam as committee_seed_source_test: bypass VRF aggregation, never the draw.
		ctx := chain.headCtx()
		require.NoError(t, chain.app.JobsKeeper.SetDecentralizedSeed(ctx, height, guardHash(fmt.Sprintf("sanction seed %d", height))))
		require.NoError(t, chain.app.JobsKeeper.SetDecentralizedSeedContributors(ctx, height, 2))
		require.NoError(t, chain.app.JobsKeeper.SetDecentralizedSeedContributorPower(ctx, height, 10000))
		response, err := chain.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: height, Time: when,
			Hash: guardHash(fmt.Sprintf("sanction block %d", height)), Txs: txs,
			NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		responses[i] = response
	}
	sanctionCompareResponses(t, a, b, height, responses[0], responses[1])
	for node, response := range responses {
		require.Len(t, response.TxResults, len(messages))
		for i, result := range response.TxResults {
			require.Zero(t, result.Code, "height %d node %d tx %d %T: %s", height, node, i, messages[i].msg, result.Log)
		}
	}
	a.commit(t)
	b.commit(t)
	sanctionCompare(t, a, b, height, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
}

// sanctionResolve runs the authority's MsgResolveDispute on both nodes, at the height and time of their head block, as
// fee_conservation_test.go::fcRun.resolve does: no signed transaction carries a message of the authority, and both
// nodes write the same thing before the next block, which commits it.
func sanctionResolve(t *testing.T, a, b *guardChain, jobID string, upheld bool) {
	t.Helper()
	for _, c := range []*guardChain{a, b} {
		authority := sdk.AccAddress(c.app.JobsKeeper.GetAuthority()).String()
		at := guardStart.Add(time.Duration(c.app.LastBlockHeight()-1) * time.Second)
		_, err := jobskeeper.NewMsgServerImpl(c.app.JobsKeeper).ResolveDispute(c.headCtx().WithBlockTime(at),
			&jobstypes.MsgResolveDispute{Authority: authority, JobId: jobID, Upheld: upheld})
		require.NoError(t, err)
	}
}

func sanctionGenesis(t *testing.T) ([]byte, *cmttypes.ValidatorSet, []sanctionActor, map[string]sanctionActor) {
	t.Helper()
	state, validators := guardGenesis(t)
	codecApp := newGuardApp(t, dbm.NewMemDB())
	defer codecApp.Close()
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	var auth authtypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[authtypes.ModuleName], &auth)
	var bank banktypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bank)
	actors := make([]sanctionActor, 21)
	byID := map[string]sanctionActor{}
	for i := range actors {
		key := secp256k1.GenPrivKey()
		addr := sdk.AccAddress(key.PubKey().Address())
		id, err := jobstypes.DeriveMinerID(addr)
		require.NoError(t, err)
		actors[i] = sanctionActor{key: key, address: addr.String(), id: id}
		byID[id] = actors[i]
		account, err := codectypes.NewAnyWithValue(authtypes.NewBaseAccount(addr, key.PubKey(), 0, 0))
		require.NoError(t, err)
		auth.Accounts = append(auth.Accounts, account)
		coins := sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(10_000_000)))
		bank.Balances = append(bank.Balances, banktypes.Balance{Address: addr.String(), Coins: coins})
		bank.Supply = bank.Supply.Add(coins...)
	}
	genesis[authtypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&auth)
	genesis[banktypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&bank)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, validators, actors, byID
}

// Both replays execute the same signed sanction messages and outcome assertions.
func sanctionScenario(t *testing.T, a, b *guardChain, actors []sanctionActor, byID map[string]sanctionActor,
	block func(*testing.T, *guardChain, *guardChain, ...sanctionMessage)) {
	t.Helper()
	// The redundant set the bench was written on (redundant_params_fixture_test.go::appRedundant): since G160 the
	// default is optimistic and Validate refuses mode 0, so the set is written with Params.Set.
	p := appRedundantParams()
	p.CommitteeRevealDelay = 1
	p.CommitteeSeedSource = 1
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.JobExpiryBlocks = 100
	p.HoldBps = 10000
	p.AuditSampleBps = 10000
	setParams := func() {
		appRequireSettable(t, p)
		for _, c := range []*guardChain{a, b} {
			require.NoError(t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
		}
	}
	setParams()
	client := actors[20]
	var messages []sanctionMessage
	for _, miner := range actors[:20] {
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgCreateMiner{Creator: miner.address, Operator: miner.address, MinerId: miner.id, Stake: 100_000, EncPubkey: testEncPubkey}})
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgDeclareJudge{Creator: miner.address, MinerId: miner.id, Judge: true}})
	}
	block(t, a, b, messages...)
	open := func(ids ...string) {
		messages = nil
		for _, id := range ids {
			messages = append(messages, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: id, Fee: 1000}})
		}
		block(t, a, b, messages...)
	}
	members := func(id string) []string {
		q, err := jobskeeper.NewQueryServerImpl(a.app.JobsKeeper).AssignedCommittee(a.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
		require.NoError(t, err)
		return q.Members
	}
	commit := func(id, mid, result string) sanctionMessage {
		miner := byID[mid]
		return sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: id + "__" + mid, ResultCommit: appResultFor(id+"__"+mid, result), AnswerHash: appAnswerHashFor(id + "__" + mid)}}
	}
	job := func(c *guardChain, id string) jobstypes.Job {
		j, err := c.app.JobsKeeper.Job.Get(c.headCtx(), id)
		require.NoError(t, err)
		return j
	}
	stake := func(c *guardChain, id string) uint64 {
		m, err := c.app.JobsKeeper.Miner.Get(c.headCtx(), id)
		require.NoError(t, err)
		return m.Stake
	}
	balance := func(c *guardChain, actor sanctionActor) sdkmath.Int {
		return c.app.BankKeeper.GetBalance(c.headCtx(), sdk.AccAddress(actor.key.PubKey().Address()), "udndr").Amount
	}
	// An actual redundant settlement creates the slash later restored by the dispute. Since G154 the redundant
	// settlement that slashes is msg_server_finalize_job.go::FinalizeJob, on commits compared as strings: the two
	// members that post one text anchor one string (answer_hash_fixture_test.go::appEmbeddingHashOf), and the
	// outlier is slashed with its record; msg_server_payout.go::Payout then pays the majority, which opens the dispute.
	open("restitution")
	block(t, a, b)
	work := members("restitution")
	require.Len(t, work, 3)
	block(t, a, b, commit("restitution", work[0], "1,0"), commit("restitution", work[1], "1,0"), commit("restitution", work[2], "0,1"))
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgFinalizeJob{Creator: client.address, JobId: "restitution"}})
	for _, c := range []*guardChain{a, b} {
		require.Len(t, job(c, "restitution").SlashRecords, 1)
		require.Equal(t, uint64(20_000), stake(c, work[2]))
	}
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgPayout{Creator: client.address, JobId: "restitution"}})
	clientBeforeDispute := balance(a, client)
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgDisputeVerdict{Creator: client.address, JobId: "restitution"}})
	redo, err := a.app.JobsKeeper.AuditCommittee.Get(a.headCtx(), "restitution__redo")
	require.NoError(t, err)
	require.Len(t, strings.Split(redo, ","), 15)
	// The restitution of a slash of the redundant settlement is the authority's alone since G154:
	// msg_server_adjudicate.go::AdjudicateDispute judges an optimistic primary only, and the jury compared embeddings
	// the chain no longer holds. The treasury holds only the slash, which the restitution takes back whole, so the
	// reward min(bond, treasury left) is 0 and the client, the disputer, gets its bond back and nothing more.
	sanctionResolve(t, a, b, "restitution", true)
	block(t, a, b)
	for _, c := range []*guardChain{a, b} {
		require.Equal(t, uint64(100_000), stake(c, work[2]))
		require.Contains(t, job(c, "restitution").State, "+paid+disputed+resolved")
		require.Equal(t, clientBeforeDispute, balance(c, client), "the bond comes back to the disputer, with no reward")
	}
	p.VerificationMode = 1
	setParams()
	open("conviction", "vindication", "expiry")
	for _, c := range []*guardChain{a, b} {
		beacon, err := c.app.JobsKeeper.Beacon.Get(c.headCtx(), "conviction")
		require.NoError(t, err)
		require.Empty(t, beacon.Seed)
	}
	block(t, a, b)
	messages = nil
	for _, id := range []string{"conviction", "vindication"} {
		primary := members(id)[0]
		messages = append(messages, commit(id, primary, "1,2,3"))
	}
	block(t, a, b, messages...)
	minerBalances := make([]sdkmath.Int, 20)
	for i, miner := range actors[:20] {
		minerBalances[i] = a.app.BankKeeper.GetBalance(a.headCtx(), sdk.AccAddress(miner.key.PubKey().Address()), "udndr").Amount
	}
	clientBeforeAudit := a.app.BankKeeper.GetBalance(a.headCtx(), sdk.AccAddress(client.key.PubKey().Address()), "udndr").Amount
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: "conviction"}}, sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: "vindication"}})
	for _, c := range []*guardChain{a, b} {
		for _, id := range []string{"conviction", "vindication"} {
			held, err := c.app.JobsKeeper.HeldFee.Get(c.headCtx(), id)
			require.NoError(t, err)
			require.Equal(t, uint64(800), held)
		}
	}
	block(t, a, b)
	messages = nil
	for _, id := range []string{"conviction", "vindication"} {
		jury, err := a.app.JobsKeeper.AuditCommittee.Get(a.headCtx(), id)
		require.NoError(t, err)
		jurors := strings.Split(jury, ",")
		require.Len(t, jurors, 15)
		verdict := "0"
		if id == "vindication" {
			verdict = "1"
		}
		for _, mid := range jurors {
			messages = append(messages, commit(id+"__verdict", mid, verdict))
		}
	}
	block(t, a, b, messages...)
	deadline := job(a, "conviction").DisputeHeight + int64(p.AuditResolveTimeout)
	for a.app.LastBlockHeight() < deadline {
		block(t, a, b)
	}
	for _, c := range []*guardChain{a, b} {
		convicted := job(c, "conviction")
		require.Contains(t, convicted.State, "resolved+clawed+quorum")
		require.Len(t, convicted.SlashRecords, 1)
		require.Equal(t, uint64(20_000), stake(c, convicted.MinerId))
		vindicated := job(c, "vindication")
		require.Contains(t, vindicated.State, "resolved+vindicated+quorum")
		require.Empty(t, vindicated.SlashRecords)
		require.Equal(t, uint64(15), vindicated.AuditVoters)
		for i, miner := range actors[:20] {
			want := minerBalances[i]
			if miner.id == vindicated.MinerId {
				want = want.AddRaw(800)
			}
			require.Equal(t, want, c.app.BankKeeper.GetBalance(c.headCtx(), sdk.AccAddress(miner.key.PubKey().Address()), "udndr").Amount, "only the vindicated primary receives its held fee")
		}
		require.Equal(t, clientBeforeAudit.AddRaw(1000), c.app.BankKeeper.GetBalance(c.headCtx(), sdk.AccAddress(client.key.PubKey().Address()), "udndr").Amount, "conviction refunds the full fee to the client")
		_, err := c.app.JobsKeeper.HeldFee.Get(c.headCtx(), "vindication")
		require.Error(t, err)
	}
	// The juries above vote in the open, the epoch 15 rules; the mainnet seals them from its genesis.
	sanctionSealedScenario(t, a, b, actors, byID, block, p)
	before := a.app.BankKeeper.GetBalance(a.headCtx(), sdk.AccAddress(client.key.PubKey().Address()), "udndr").Amount
	for !strings.Contains(job(a, "expiry").State, "expired") {
		require.Less(t, a.app.LastBlockHeight(), int64(120))
		block(t, a, b)
	}
	for _, c := range []*guardChain{a, b} {
		require.Equal(t, before.AddRaw(1000), c.app.BankKeeper.GetBalance(c.headCtx(), sdk.AccAddress(client.key.PubKey().Address()), "udndr").Amount)
	}
	t.Logf("compared every block through height %d", a.app.LastBlockHeight())
}

func TestSanctionReplayAppHashes(t *testing.T) {
	state, validators, actors, byID := sanctionGenesis(t)
	for repeat := 0; repeat < sanctionReplays; repeat++ {
		t.Run(fmt.Sprintf("replay_%02d", repeat), func(t *testing.T) {
			a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
			b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
			defer a.app.Close()
			defer b.app.Close()
			sanctionCompare(t, a, b, 1, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
			sanctionScenario(t, a, b, actors, byID, sanctionBlock)
		})
	}
}
