package app

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted "github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtstate "github.com/cometbft/cometbft/state"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
	"github.com/stretchr/testify/require"

	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/vrf"
)

// What a proposer can still choose about the seed of the height it proposes.
//
// The proposer of h holds the extensions of h-1 before it proposes, so it can compute every seed it
// could make the chain store, and the draws due at h (the work-committee freeze, which decides who is
// paid, and the audit draws) follow from that seed. Two levers were open:
//   - omit the envelope: no seed at h, the draws due there are deferred by 20 blocks and drawn again,
//     which is a veto, repeatable when the rotation hands h+20 back to the same proposer;
//   - mark honest Commit votes Absent, in the block's LastCommit and in the envelope alike: both
//     checks still pass while more than two thirds of the power remains, and each subset of
//     contributors is a different seed.
//
// The first is closed by ProcessProposal (`newProcessProposalHandler`). The second is bounded, not
// closed: closing it needs a threshold beacon whose output does not depend on who contributed. The
// second test keeps the bound written down, per validator set.

const (
	// vpbProbe is a job id written into the state so the x/jobs EndBlock has a reveal to freeze or defer.
	vpbProbe = "vote-proposer-bias-probe"
	// vpbDeferStride is `x/jobs/keeper/audit_sampling.go::auditDeferStride`, the deferral of a reveal
	// that found no decentralized seed.
	vpbDeferStride int64 = 20
	// The two seed bars as `x/jobs/keeper/decentralized_seed.go::committeeBaseSeedSourced` applies them
	// with the parameters this bench posts: no head-count floor (`committee_min_vrf_contributors = 0`,
	// the default) and the compiled power bar (`committee_min_vrf_power_bps = 0` selects
	// `MinVrfContributorPowerBps`, two thirds of the commit power).
	vpbMinContributors        = 0
	vpbPowerBarBps     uint64 = 6667
)

func vpbHash(height int64) []byte {
	return guardHash(fmt.Sprintf("vote proposer bias block %d", height))
}

// vpbTime is the block time `vrfReplayStart` gives height 1, one second per height after it.
func vpbTime(height int64) time.Time { return guardStart.Add(time.Duration(height-1) * time.Second) }

func vpbPropose(t *testing.T, c *guardChain, height int64, txs [][]byte, lc abci.CommitInfo) abci.ResponseProcessProposal_ProposalStatus {
	t.Helper()
	resp, err := c.app.ProcessProposal(&abci.RequestProcessProposal{
		Height: height, Time: vpbTime(height), Hash: vpbHash(height), Txs: txs, ProposedLastCommit: lc,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	return resp.Status
}

// vpbDrain waits for the optimistic execution an accepted proposal started. Every ProcessProposal
// above the first height aborts the running one and waits for it, and this proposal, an envelope that
// does not decode, starts none.
func vpbDrain(t *testing.T, c *guardChain, height int64, lc abci.CommitInfo) {
	t.Helper()
	broken := append(append([]byte{}, vrfInjectPrefix...), 0xff, 0xff, 0xff)
	require.Equal(t, abci.ResponseProcessProposal_REJECT, vpbPropose(t, c, height, [][]byte{broken}, lc))
}

func vpbFinalize(t *testing.T, c *guardChain, height int64, txs [][]byte, lc abci.CommitInfo) *abci.ResponseFinalizeBlock {
	t.Helper()
	resp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height, Time: vpbTime(height), Hash: vpbHash(height), Txs: txs, DecidedLastCommit: lc,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	return resp
}

// vpbSend signs a bank transfer between two funded actors, a transaction any mempool could hand a
// proposer.
func vpbSend(t *testing.T, c *guardChain, from, to sanctionActor) []byte {
	t.Helper()
	account := c.app.AuthKeeper.GetAccount(c.headCtx(), sdk.AccAddress(from.key.PubKey().Address()))
	require.NotNil(t, account)
	msg := &banktypes.MsgSend{FromAddress: from.address, ToAddress: to.address,
		Amount: sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1)))}
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), c.app.TxConfig(), []sdk.Msg{msg},
		sdk.NewCoins(), 1_000_000, guardChainID, []uint64{account.GetAccountNumber()}, []uint64{account.GetSequence()}, from.key)
	require.NoError(t, err)
	bz, err := c.app.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}

// vpbExtensions asks the application's shipped ExtendVote for the extension each validator's node
// produces at height, loading that validator's VRF key into the node's key holder first, and checks
// that the shipped VerifyVoteExtension accepts it.
func vpbExtensions(t *testing.T, c *guardChain, holder *vrfKeyHolder, height int64, vrfOf map[string]ed25519.PrivateKey) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for addr, sk := range vrfOf {
		holder.mu.Lock()
		holder.sk = sk
		holder.mu.Unlock()
		resp, err := c.app.ExtendVote(context.Background(), &abci.RequestExtendVote{Height: height, Hash: vpbHash(height)})
		require.NoError(t, err)
		require.Len(t, resp.VoteExtension, vrf.ProofSize)
		verified, err := c.app.VerifyVoteExtension(&abci.RequestVerifyVoteExtension{
			Height: height, Hash: vpbHash(height), ValidatorAddress: []byte(addr), VoteExtension: resp.VoteExtension,
		})
		require.NoError(t, err)
		require.Equal(t, abci.ResponseVerifyVoteExtension_ACCEPT, verified.Status)
		out[addr] = append([]byte(nil), resp.VoteExtension...)
	}
	return out
}

// vpbCommitInfo signs the commit of `height` that a proposer could put in its block: the validators for
// which `present` holds precommit the block with their extension, every other one is marked Absent. The
// block's LastCommit and the envelope come from that one commit, as a proposer that wants both checks
// to pass builds them. The CometBFT commit is returned too, for VerifyCommit.
func vpbCommitInfo(t *testing.T, vals *cmttypes.ValidatorSet, cons map[string]cmted.PrivKey, ext map[string][]byte,
	height int64, present func(int) bool) (abci.ExtendedCommitInfo, abci.CommitInfo, *cmttypes.Commit) {
	t.Helper()
	blockID := cmttypes.BlockID{Hash: vpbHash(height),
		PartSetHeader: cmttypes.PartSetHeader{Total: 1, Hash: guardHash("vote proposer bias parts")}}
	ec := &cmttypes.ExtendedCommit{Height: height, Round: 0, BlockID: blockID}
	for i, v := range vals.Validators {
		if !present(i) {
			ec.ExtendedSignatures = append(ec.ExtendedSignatures, cmttypes.ExtendedCommitSig{CommitSig: cmttypes.NewCommitSigAbsent()})
			continue
		}
		vote := &cmttypes.Vote{
			Type: cmtproto.PrecommitType, Height: height, Round: 0, BlockID: blockID,
			Timestamp: vpbTime(height).Add(time.Second), ValidatorAddress: v.Address, ValidatorIndex: int32(i),
			Extension: ext[string(v.Address)],
		}
		key := cons[string(v.Address)]
		var err error
		vote.Signature, err = key.Sign(cmttypes.VoteSignBytes(guardChainID, vote.ToProto()))
		require.NoError(t, err)
		vote.ExtensionSignature, err = key.Sign(cmttypes.VoteExtensionSignBytes(guardChainID, vote.ToProto()))
		require.NoError(t, err)
		ec.ExtendedSignatures = append(ec.ExtendedSignatures, vote.ExtendedCommitSig())
	}
	params := cmttypes.ABCIParams{VoteExtensionsEnableHeight: vrfReplayEnableHeight}
	commit := ec.ToCommit()
	return cmtstate.BuildExtendedCommitInfo(ec, vals, 1, params),
		cmtstate.BuildLastCommitInfo(&cmttypes.Block{Header: cmttypes.Header{Height: height + 1}, LastCommit: commit}, vals, 1),
		commit
}

// The proposer of a height where vote extensions are consumable must put the envelope at the head of
// its block.
//
// Without it there is no decentralized seed at that height, and the freeze and the audit draws due
// there are deferred by 20 blocks, then drawn on another seed: a veto the proposer could use whenever
// it disliked the draw it had computed from the extensions it held. This drives the shipped
// ProcessProposal of a real application, on a commit signed with the extensions its shipped ExtendVote
// produced.
func TestProcessProposalRejectsOmittedEnvelope(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	const enable = vrfReplayEnableHeight
	for _, count := range []int{2, 4} {
		t.Run(fmt.Sprintf("validators_%d", count), func(t *testing.T) {
			state, vals, validators, actors, _ := vrfReplayGenesis(t, count)
			chain, holder := vrfReplayStart(t, state, vals, validators[0].vrf)
			defer chain.app.Close()
			client, payee := actors[20], actors[19]

			// The enable height: CometBFT delivers no extension yet, nothing can be injected, and a block
			// without the envelope stays acceptable. The last proposal is the one decided.
			for _, tc := range []struct {
				name string
				txs  [][]byte
			}{
				{"enable height, mempool transaction only", [][]byte{vpbSend(t, chain, client, payee)}},
				{"enable height, no transaction", nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					require.Equal(t, abci.ResponseProcessProposal_ACCEPT, vpbPropose(t, chain, enable, tc.txs, abci.CommitInfo{}),
						"at the enable height no extension exists, so a block cannot be asked to carry one")
				})
			}
			vpbFinalize(t, chain, enable, nil, abci.CommitInfo{})
			chain.commit(t)

			cons := map[string]cmted.PrivKey{}
			vrfOf := map[string]ed25519.PrivateKey{}
			for _, v := range validators {
				cons[string(v.consensus.PubKey().Address())] = v.consensus
				vrfOf[string(v.consensus.PubKey().Address())] = v.vrf
			}
			ext := vpbExtensions(t, chain, holder, enable, vrfOf)
			ec, lc, commit := vpbCommitInfo(t, vals, cons, ext, enable, func(int) bool { return true })
			require.NoError(t, vals.VerifyCommit(guardChainID, commit.BlockID, enable, commit))
			env := flagEnvelope(t, ec)
			tx := vpbSend(t, chain, client, payee)

			height := enable + 1
			for _, tc := range []struct {
				name string
				txs  [][]byte
				want abci.ResponseProcessProposal_ProposalStatus
			}{
				{"no transaction", nil, abci.ResponseProcessProposal_REJECT},
				{"mempool transaction only", [][]byte{tx}, abci.ResponseProcessProposal_REJECT},
				{"envelope moved behind a mempool transaction", [][]byte{tx, env}, abci.ResponseProcessProposal_REJECT},
				{"witness: envelope alone", [][]byte{env}, abci.ResponseProcessProposal_ACCEPT},
				{"witness: envelope then mempool transaction", [][]byte{env, tx}, abci.ResponseProcessProposal_ACCEPT},
			} {
				t.Run(tc.name, func(t *testing.T) {
					require.Equal(t, tc.want, vpbPropose(t, chain, height, tc.txs, lc),
						"height %d > enable height %d: a proposal must carry the envelope at its head", height, enable)
				})
			}

			// The witness is decided: the envelope is consumed and the mempool transaction executes.
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, vpbPropose(t, chain, height, [][]byte{env, tx}, lc))
			res := vpbFinalize(t, chain, height, [][]byte{env, tx}, lc)
			require.Len(t, res.TxResults, 2)
			require.NotZero(t, res.TxResults[0].Code, "BaseApp tries the envelope as a transaction after PreBlock consumes it")
			require.Zero(t, res.TxResults[1].Code, res.TxResults[1].Log)
			chain.commit(t)
			n, ok := chain.app.JobsKeeper.GetDecentralizedSeedContributors(chain.headCtx(), height)
			require.True(t, ok, "the decided witness stores a seed")
			require.Equal(t, uint64(count), n)
		})
	}
}

// vpbValidator is one validator of the bound bench.
type vpbValidator struct {
	consensus cmted.PrivKey
	vrf       ed25519.PrivateKey
	anchored  bool
}

// vpbGenesis is `vrfReplayGenesis` with chosen powers and a chosen set of anchored VRF keys. It keeps that
// fixture's funded actors and slashing records, and gives each validator the staking tokens of its power,
// so the application's validator set is the CometBFT set the commits are checked against.
func vpbGenesis(t *testing.T, powers []int64, anchored []bool) ([]byte, *cmttypes.ValidatorSet, map[string]vpbValidator) {
	t.Helper()
	require.Len(t, anchored, len(powers))
	state, _, _, _ := sanctionGenesis(t)
	app := newGuardApp(t, dbm.NewMemDB())
	defer app.Close()
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	var auth authtypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[authtypes.ModuleName], &auth)
	accounts, err := authtypes.UnpackAccounts(auth.Accounts)
	require.NoError(t, err)
	var bank banktypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bank)
	pool := authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String()
	balances := make([]banktypes.Balance, 0, len(bank.Balances))
	for _, balance := range bank.Balances {
		if balance.Address != pool {
			balances = append(balances, balance)
		}
	}
	byAddr := map[string]vpbValidator{}
	vals := make([]*cmttypes.Validator, len(powers))
	for i, power := range powers {
		v := vpbValidator{consensus: cmted.GenPrivKey(), vrf: testKey(t), anchored: anchored[i]}
		vals[i] = cmttypes.NewValidator(v.consensus.PubKey(), power)
		byAddr[string(v.consensus.PubKey().Address())] = v
	}
	valSet := cmttypes.NewValidatorSet(vals)
	genesis, err = simtestutil.GenesisStateWithValSet(app.AppCodec(), genesis, valSet, accounts, balances...)
	require.NoError(t, err)
	// The SDK helper lists the validators in set order and bonds one power unit to each.
	staking := stakingtypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	for i, val := range valSet.Validators {
		require.Equal(t, sdk.ValAddress(val.Address).String(), staking.Validators[i].OperatorAddress)
		tokens := sdk.DefaultPowerReduction.MulRaw(val.VotingPower)
		staking.Validators[i].Tokens = tokens
		staking.Validators[i].DelegatorShares = sdkmath.LegacyNewDecFromInt(tokens)
		staking.Delegations[i].Shares = sdkmath.LegacyNewDecFromInt(tokens)
	}
	genesis[stakingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(staking)
	bank = *banktypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	bank.Supply = sdk.NewCoins()
	for i := range bank.Balances {
		if bank.Balances[i].Address == pool {
			bank.Balances[i].Coins = sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom,
				sdk.DefaultPowerReduction.MulRaw(valSet.TotalVotingPower())))
		}
		bank.Supply = bank.Supply.Add(bank.Balances[i].Coins...)
	}
	genesis[banktypes.ModuleName] = app.AppCodec().MustMarshalJSON(&bank)
	slashing := slashingtypes.DefaultGenesisState()
	var jobs jobstypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
	for _, val := range valSet.Validators {
		addr := sdk.ConsAddress(val.Address)
		slashing.SigningInfos = append(slashing.SigningInfos, slashingtypes.SigningInfo{
			Address:              addr.String(),
			ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(addr, 0, 0, time.Unix(0, 0).UTC(), false, 0),
		})
		if v := byAddr[string(val.Address)]; v.anchored {
			jobs.ValidatorVrfPubkey = append(jobs.ValidatorVrfPubkey, jobstypes.StringEntry{
				Key: sdk.AccAddress(val.Address).String(), Value: hexPub(v.vrf),
			})
		}
	}
	genesis[slashingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(slashing)
	genesis[jobstypes.ModuleName] = app.AppCodec().MustMarshalJSON(&jobs)
	state, err = json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet, byAddr
}

// vpbVerdict is the oracle's classification of one marking of the commit.
type vpbVerdict struct {
	verify, sdk, bars bool
	contributors      []int
	bps               uint64
}

// vpbOracle applies the three rules, written out here rather than called:
//   - CometBFT `types/validation.go::VerifyCommit`: the committed power must exceed
//     TotalVotingPower*2/3, in integer arithmetic;
//   - SDK v0.54.4 `baseapp/abci_utils.go::ValidateVoteExtensions`: the power of the commit votes, which
//     carry a signed extension, must reach totalVP*2/3 + 1;
//   - the seed bars of `committeeBaseSeedSourced`: at least vpbMinContributors contributors, and a
//     contributor power of at least vpbPowerBarBps of the commit's total power, absent votes counted in
//     the total. A contributor is a committed validator whose VRF key is anchored.
//
// `present` has bit i set when validator i (in validator-set order) precommitted in the commit.
func vpbOracle(powers []int64, anchored []bool, present uint) vpbVerdict {
	var total, committed, contributed int64
	var v vpbVerdict
	for i, power := range powers {
		total += power
		if present&(1<<i) == 0 {
			continue
		}
		committed += power
		if anchored[i] {
			contributed += power
			v.contributors = append(v.contributors, i)
		}
	}
	v.verify = committed > total*2/3
	v.sdk = committed >= total*2/3+1
	v.bps = uint64(contributed * 10000 / total)
	v.bars = len(v.contributors) > 0 && len(v.contributors) >= vpbMinContributors && v.bps >= vpbPowerBarBps
	return v
}

// vpbOutcome is what the application did with one accepted marking.
type vpbOutcome struct {
	aggSeed          []byte
	aggN             int
	aggBps           uint64
	aggOK            bool
	seed             []byte
	hasSeed          bool
	n, bps           uint64
	bar, minContribs uint64
	frozen           string
	deferred         bool
}

// vpbSeedDecision runs, on a discarded branch of the application's committed state, what FinalizeBlock
// runs for a block that carries this envelope: the shipped PreBlocker (aggregation and the seed's three
// writes), then the x/jobs EndBlock, whose handling of the probe reveal is the keeper's own decision on
// the seed bars. `app.aggregateSeed` is also called directly, on the same state, before anything is
// written.
func vpbSeedDecision(t *testing.T, c *guardChain, height int64, env []byte, ec abci.ExtendedCommitInfo) vpbOutcome {
	t.Helper()
	at := vpbTime(height)
	// The committed store itself, as the deprecated BaseApp.NewUncachedContext built it; NewNextBlockContext
	// would reset the chain's finalize state between its blocks. Every write below goes to a discarded branch.
	ctx := sdk.NewContext(c.app.CommitMultiStore(), cmtproto.Header{ChainID: guardChainID, Height: height, Time: at},
		false, c.app.Logger()).
		WithHeaderInfo(header.Info{ChainID: guardChainID, Height: height, Time: at, Hash: vpbHash(height)})
	ctx = ctx.WithConsensusParams(c.app.GetConsensusParams(ctx))
	branch, _ := ctx.CacheContext()
	var out vpbOutcome
	out.aggSeed, out.aggN, out.aggBps, out.aggOK = c.app.aggregateSeed(branch, ec, height-1)
	_, err := c.app.BaseApp.PreBlocker()(branch, &abci.RequestFinalizeBlock{
		Height: height, Time: at, Hash: vpbHash(height), Txs: [][]byte{env},
	})
	require.NoError(t, err)
	out.seed, out.hasSeed = c.app.JobsKeeper.GetDecentralizedSeed(branch, height)
	out.n, _ = c.app.JobsKeeper.GetDecentralizedSeedContributors(branch, height)
	out.bps, _ = c.app.JobsKeeper.GetDecentralizedSeedContributorPower(branch, height)
	health, err := jobskeeper.NewQueryServerImpl(c.app.JobsKeeper).CommitteeSeedHealth(branch, &jobstypes.QueryCommitteeSeedHealthRequest{})
	require.NoError(t, err)
	out.bar, out.minContribs = health.CommitteeMinVrfPowerBps, health.CommitteeMinVrfContributors
	require.NoError(t, c.app.JobsKeeper.EndBlock(branch))
	beacon, err := c.app.JobsKeeper.Beacon.Get(branch, vpbProbe)
	require.NoError(t, err)
	out.frozen = beacon.Seed
	out.deferred, err = c.app.JobsKeeper.PendingReveal.Has(branch, collections.Join(height+vpbDeferStride, vpbProbe))
	require.NoError(t, err)
	return out
}

// How many seeds the proposer of h can choose among by marking honest votes Absent, per validator set.
//
// For every marking of the commit of h-1 (each validator present or Absent, in the LastCommit and in the
// envelope alike), the application answers: CometBFT's VerifyCommit, the application's ProcessProposal
// (the SDK validator with the application's staking keeper, and the shipped flag check), then the
// shipped PreBlocker and the x/jobs EndBlock on a branch of the real state, which freeze the probe reveal
// on the stored seed or defer it. K is the number of distinct seeds the proposer can have frozen, V the
// number of accepted markings that leave h without a usable seed (a residual veto: the reveal is drawn
// again 20 blocks later). An oracle computes both from the rules written out in `vpbOracle`; the two
// must agree marking by marking, and both must equal the bound written in the table.
func TestProposerContributorChoiceMatchesBound(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	const enable = vrfReplayEnableHeight
	every := func(n int) []bool {
		out := make([]bool, n)
		for i := range out {
			out[i] = true
		}
		return out
	}
	for _, cfg := range []struct {
		name     string
		powers   []int64
		anchored []bool
		// The bound: distinct seeds the proposer can choose, accepted markings without a usable seed.
		wantK, wantV int
		// The launch sizes, where the proposer must have no choice at all.
		launch bool
	}{
		{"2 equal", []int64{1, 1}, every(2), 1, 0, true},
		{"3 equal", []int64{1, 1, 1}, every(3), 1, 0, true},
		{"4 equal", []int64{1, 1, 1, 1}, every(4), 5, 0, false},
		{"5 equal", []int64{1, 1, 1, 1, 1}, every(5), 6, 0, false},
		{"3 at 34-33-33", []int64{34, 33, 33}, every(3), 3, 0, false},
		// Every key anchored, and still a veto: dropping one 10000 leaves 20001 of 30001, more than
		// CometBFT's two thirds and the SDK's threshold, but 6666 bps, one under the seed bar.
		{"3 at 10001-10000-10000", []int64{10001, 10000, 10000}, every(3), 1, 2, false},
		{"3 at 3334-3333-3333", []int64{3334, 3333, 3333}, every(3), 3, 0, false},
		{"4 equal, one key not anchored", []int64{1, 1, 1, 1}, []bool{true, true, true, false}, 1, 3, false},
		// Two thirds of the power in integer bps is 6666, one under the bar: no marking yields a seed.
		{"3 equal, one key not anchored", []int64{1, 1, 1}, []bool{true, true, false}, 0, 1, false},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			state, vals, byAddr := vpbGenesis(t, cfg.powers, cfg.anchored)
			cons := map[string]cmted.PrivKey{}
			vrfOf := map[string]ed25519.PrivateKey{}
			powers := make([]int64, vals.Size())
			anchored := make([]bool, vals.Size())
			for i, val := range vals.Validators {
				v := byAddr[string(val.Address)]
				cons[string(val.Address)], vrfOf[string(val.Address)] = v.consensus, v.vrf
				powers[i], anchored[i] = val.VotingPower, v.anchored
			}
			chain, holder := vrfReplayStart(t, state, vals, byAddr[string(vals.Validators[0].Address)].vrf)
			defer chain.app.Close()
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, vpbPropose(t, chain, enable, nil, abci.CommitInfo{}))
			vpbFinalize(t, chain, enable, nil, abci.CommitInfo{})
			chain.commit(t)

			height := enable + 1
			p, err := chain.app.JobsKeeper.Params.Get(chain.headCtx())
			require.NoError(t, err)
			p.CommitteeSeedSource, p.CommitteeRevealDelay = 1, 1
			p.CommitteeMinVrfContributors, p.CommitteeMinVrfPowerBps = vpbMinContributors, 0
			require.NoError(t, p.Validate())
			require.NoError(t, chain.app.JobsKeeper.Params.Set(chain.headCtx(), p))
			// A stored job: the reveal pass consumes the appointment of a job that no longer exists (G18).
			require.NoError(t, chain.app.JobsKeeper.Job.Set(chain.headCtx(), vpbProbe, jobstypes.Job{JobId: vpbProbe, State: "open", Fee: 500}))
			require.NoError(t, chain.app.JobsKeeper.Beacon.Set(chain.headCtx(), vpbProbe, jobstypes.Beacon{JobId: vpbProbe}))
			require.NoError(t, chain.app.JobsKeeper.PendingReveal.Set(chain.headCtx(), collections.Join(height, vpbProbe)))

			ext := vpbExtensions(t, chain, holder, enable, vrfOf)
			// The oracle's betas, from an alpha built here: domain, height, hash of the block voted on.
			alpha := append(binary.BigEndian.AppendUint64([]byte("dendra/vrf/ve/v1"), uint64(enable)), vpbHash(enable)...)
			betas := make([][]byte, vals.Size())
			for i, val := range vals.Validators {
				ok, beta := vrf.Verify(vrfOf[string(val.Address)].Public().(ed25519.PublicKey), alpha, ext[string(val.Address)])
				require.True(t, ok)
				betas[i] = beta
			}

			appSeeds, oracleSets := map[string]bool{}, map[string]bool{}
			appV, oracleV, accepted := 0, 0, 0
			var honest vpbOutcome
			full := uint(1)<<vals.Size() - 1
			for mask := uint(0); mask <= full; mask++ {
				want := vpbOracle(powers, anchored, mask)
				ec, lc, commit := vpbCommitInfo(t, vals, cons, ext, enable, func(i int) bool { return mask&(1<<i) != 0 })
				verifyErr := vals.VerifyCommit(guardChainID, commit.BlockID, enable, commit)
				require.Equal(t, want.verify, verifyErr == nil, "marking %0*b: CometBFT VerifyCommit: %v", vals.Size(), mask, verifyErr)
				env := flagEnvelope(t, ec)
				ok := vpbPropose(t, chain, height, [][]byte{env}, lc) == abci.ResponseProcessProposal_ACCEPT
				if ok {
					vpbDrain(t, chain, height, lc)
				}
				require.Equal(t, want.sdk, ok, "marking %0*b: ProcessProposal", vals.Size(), mask)
				if want.verify && want.sdk {
					if want.bars {
						oracleSets[fmt.Sprint(want.contributors)] = true
					} else {
						oracleV++
					}
				}
				if verifyErr != nil || !ok {
					continue // CometBFT refuses the block, or the application does.
				}
				accepted++
				got := vpbSeedDecision(t, chain, height, env, ec)
				picked := make([][]byte, 0, len(want.contributors))
				for _, i := range want.contributors {
					picked = append(picked, betas[i])
				}
				expected := vrfReplayExpected(picked)
				require.Equal(t, len(want.contributors) > 0, got.aggOK, "marking %0*b", vals.Size(), mask)
				if got.aggOK {
					require.Equal(t, expected, got.aggSeed, "marking %0*b: aggregateSeed", vals.Size(), mask)
					require.Equal(t, len(want.contributors), got.aggN)
					require.Equal(t, want.bps, got.aggBps)
				}
				require.Equal(t, got.aggOK, got.hasSeed, "the PreBlocker stores what aggregateSeed computes")
				require.Equal(t, got.aggSeed, got.seed)
				require.Equal(t, uint64(got.aggN), got.n)
				require.Equal(t, got.aggBps, got.bps)
				require.Equal(t, vpbPowerBarBps, got.bar, "the power bar the application applies")
				require.Equal(t, uint64(vpbMinContributors), got.minContribs)
				require.Equal(t, want.bars, got.frozen != "", "marking %0*b: contributors=%d bps=%d", vals.Size(), mask, got.n, got.bps)
				require.Equal(t, !want.bars, got.deferred, "marking %0*b: a reveal not frozen is deferred", vals.Size(), mask)
				if got.frozen != "" {
					require.Equal(t, hex.EncodeToString(expected), got.frozen)
					appSeeds[got.frozen] = true
				} else {
					appV++
				}
				if mask == full {
					honest = got
				}
			}
			k, v := len(appSeeds), appV
			require.Equal(t, len(oracleSets), k, "K: the application and the oracle")
			require.Equal(t, oracleV, v, "V: the application and the oracle")
			require.Equal(t, cfg.wantK, k, "K: the written bound")
			require.Equal(t, cfg.wantV, v, "V: the written bound")
			if cfg.launch {
				// Only through the markings of its last commit: a validator that withholds its own extension
				// is outside this bench (vote-proposeur.md, suites).
				require.Equal(t, 1, k, "at launch size the proposer's markings give a single seed")
				require.Zero(t, v, "at launch size the proposer's markings give no veto")
			}
			choices := k
			if v > 0 {
				choices++
			}
			const seat, audit = 0.10, 0.05
			t.Logf("%-30s accepted=%2d K=%d V=%d choices=%d | work seat p=10%%: 1-(1-p)^K=%.4f | audit q=5%%: escape 1-q^K=%.7f",
				cfg.name, accepted, k, v, choices, 1-math.Pow(1-seat, float64(k)), 1-math.Pow(audit, float64(k)))

			// The branch is what FinalizeBlock does: decide the honest commit for real and compare.
			ec, lc, _ := vpbCommitInfo(t, vals, cons, ext, enable, func(int) bool { return true })
			env := flagEnvelope(t, ec)
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, vpbPropose(t, chain, height, [][]byte{env}, lc))
			vpbFinalize(t, chain, height, [][]byte{env}, lc)
			chain.commit(t)
			seed, _ := chain.app.JobsKeeper.GetDecentralizedSeed(chain.headCtx(), height)
			require.Equal(t, honest.seed, seed)
			beacon, err := chain.app.JobsKeeper.Beacon.Get(chain.headCtx(), vpbProbe)
			require.NoError(t, err)
			require.Equal(t, honest.frozen, beacon.Seed)
			deferred, err := chain.app.JobsKeeper.PendingReveal.Has(chain.headCtx(), collections.Join(height+vpbDeferStride, vpbProbe))
			require.NoError(t, err)
			require.Equal(t, honest.deferred, deferred)
		})
	}
}

// A genesis whose initial height is above the enable height decides its first block.
//
// At the initial height CometBFT hands PrepareProposal an empty last commit, the application already
// counts extensions as active (h > E), `ValidateVoteExtensions` refuses zero power, and the proposal
// goes out without the envelope. Requiring the envelope there rejected the first block at every round
// on every validator: a chain that never starts. The production PrepareProposal and ProcessProposal
// run here end to end; E == initial height (nothing active yet) and E == 0 (dormant) are the controls.
func TestInitialHeightAboveEnableHeightDecidesItsFirstBlock(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	const initial int64 = 50
	for _, enable := range []int64{0, 10, initial - 1, initial} {
		t.Run(fmt.Sprintf("enable_%d_initial_%d", enable, initial), func(t *testing.T) {
			state, vals, _, _, _ := vrfReplayGenesis(t, 2)
			app := New(log.NewNopLogger(), dbm.NewMemDB(), false,
				simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(guardChainID))
			defer app.Close()
			require.NoError(t, app.LoadLatestVersion())
			params := *simtestutil.DefaultConsensusParams
			params.Abci = &cmtproto.ABCIParams{VoteExtensionsEnableHeight: enable}
			_, err := app.InitChain(&abci.RequestInitChain{
				ChainId: guardChainID, InitialHeight: initial, Time: guardStart, ConsensusParams: &params, AppStateBytes: state,
			})
			require.NoError(t, err)
			prepared, err := app.PrepareProposal(&abci.RequestPrepareProposal{
				Height: initial, Time: guardStart, MaxTxBytes: 1 << 20,
				NextValidatorsHash: vals.Hash(), ProposerAddress: vals.Proposer.Address,
			})
			require.NoError(t, err)
			processed, err := app.ProcessProposal(&abci.RequestProcessProposal{
				Height: initial, Time: guardStart, Hash: guardHash("initial height block"), Txs: prepared.Txs,
				NextValidatorsHash: vals.Hash(), ProposerAddress: vals.Proposer.Address,
			})
			require.NoError(t, err)
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, processed.Status,
				"the first block of a genesis at initial height %d with enable height %d", initial, enable)
		})
	}
}
