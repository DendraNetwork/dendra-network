package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted "github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
	"github.com/stretchr/testify/require"

	icahosttypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/host/types"
)

// What a short unbonding time does to this chain, and the rule that keeps it from happening.
//
// The first test replays the stop on a real application with three validators of equal power, so the
// leaving validator's vote cannot be dropped from a commit (two of three is not more than two thirds).
// The others drive the rule through every path a message setting the staking or evidence params can take.

// ubtInterval is the block interval of the replay. The stop depends on unbonding_time against this
// interval, not on its value.
const ubtInterval = 6 * time.Second

func ubtTime(height int64) time.Time { return guardStart.Add(time.Duration(height-1) * ubtInterval) }

// ubtGenesis is vpbGenesis with three equal validators, every VRF key anchored, and the delegation of the
// last validator in set order owned by a key the test holds, so that validator can be emptied by a signed
// MsgUndelegate.
func ubtGenesis(t *testing.T) ([]byte, *cmttypes.ValidatorSet, map[string]vpbValidator, []byte, *secp256k1.PrivKey) {
	t.Helper()
	state, vals, byAddr := vpbGenesis(t, []int64{1, 1, 1}, []bool{true, true, true})
	app := newGuardApp(t, dbm.NewMemDB())
	defer app.Close()
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	owner := secp256k1.GenPrivKey()
	ownerAddr := sdk.AccAddress(owner.PubKey().Address())
	var auth authtypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[authtypes.ModuleName], &auth)
	account, err := codectypes.NewAnyWithValue(authtypes.NewBaseAccount(ownerAddr, owner.PubKey(), 0, 0))
	require.NoError(t, err)
	auth.Accounts = append(auth.Accounts, account)
	genesis[authtypes.ModuleName] = app.AppCodec().MustMarshalJSON(&auth)
	leaver := vals.Validators[2].Address
	staking := stakingtypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	moved := 0
	for i := range staking.Delegations {
		if staking.Delegations[i].ValidatorAddress == sdk.ValAddress(leaver).String() {
			staking.Delegations[i].DelegatorAddress = ownerAddr.String()
			moved++
		}
	}
	require.Equal(t, 1, moved, "the leaving validator has exactly one delegation")
	genesis[stakingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(staking)
	state, err = json.Marshal(genesis)
	require.NoError(t, err)
	return state, vals, byAddr, leaver, owner
}

// ubtSign signs one transaction of msgs by key, with the account's current number and sequence.
func ubtSign(t *testing.T, c *guardChain, key cryptotypes.PrivKey, msgs ...sdk.Msg) []byte {
	t.Helper()
	account := c.app.AuthKeeper.GetAccount(c.headCtx(), sdk.AccAddress(key.PubKey().Address()))
	require.NotNil(t, account)
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), c.app.TxConfig(), msgs, sdk.NewCoins(),
		2_000_000, guardChainID, []uint64{account.GetAccountNumber()}, []uint64{account.GetSequence()}, key)
	require.NoError(t, err)
	bz, err := c.app.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}

func ubtProcess(t *testing.T, c *guardChain, height int64, txs [][]byte, lc abci.CommitInfo) abci.ResponseProcessProposal_ProposalStatus {
	t.Helper()
	resp, err := c.app.ProcessProposal(&abci.RequestProcessProposal{
		Height: height, Time: ubtTime(height), Hash: vpbHash(height), Txs: txs, ProposedLastCommit: lc,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	return resp.Status
}

func ubtFinalize(c *guardChain, height int64, txs [][]byte, lc abci.CommitInfo) (*abci.ResponseFinalizeBlock, error) {
	return c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height, Time: ubtTime(height), Hash: vpbHash(height), Txs: txs, DecidedLastCommit: lc,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
}

// ubtSubset is vals without the validator at address drop.
func ubtSubset(vals *cmttypes.ValidatorSet, drop []byte) *cmttypes.ValidatorSet {
	var out []*cmttypes.Validator
	for _, v := range vals.Validators {
		if !bytes.Equal(v.Address, drop) {
			out = append(out, v.Copy())
		}
	}
	return cmttypes.NewValidatorSet(out)
}

// A validator that leaves with no shares stops the chain when unbonding_time is at most one block.
//
// Height 3 carries the MsgUndelegate that empties the third validator: the staking EndBlock of 3 takes it
// out of the active set and starts its unbonding, and CometBFT removes it from the set from height 5, so
// it still signs 4. When unbonding_time is at most the interval, the unbonding matures in the EndBlock of
// 4 and the validator is deleted; height 5 then carries a commit of 4 that names it. On every node and at
// every round, the proposer's PrepareProposal cannot validate the extensions and proposes no envelope,
// ProcessProposal rejects that block and any envelope, and FinalizeBlock of the block would fail anyway in
// the slashing BeginBlocker. Above the interval the validator is still in the state at 5, and the chain
// goes on with two validators.
//
// The parameter is set as an executed proposal sets it, through the staking message server with the gov
// authority, which the stock module accepts for any positive duration. That path has no ante: the rule
// is enforced where the proposal enters (TestUnbondingRuleRefusesEveryPathOfAProposal).
func TestUnbondingAtMostOneBlockStopsTheChain(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	const enable = vrfReplayEnableHeight
	for _, ubt := range []time.Duration{time.Second, ubtInterval - time.Second, ubtInterval, ubtInterval + time.Second, unbondingTimeFloor} {
		halts := ubt <= ubtInterval
		t.Run(fmt.Sprintf("unbonding_%s_interval_%s", ubt, ubtInterval), func(t *testing.T) {
			state, vals, byAddr, leaver, owner := ubtGenesis(t)
			cons := map[string]cmted.PrivKey{}
			vrfOf := map[string]ed25519.PrivateKey{}
			for _, val := range vals.Validators {
				v := byAddr[string(val.Address)]
				cons[string(val.Address)], vrfOf[string(val.Address)] = v.consensus, v.vrf
			}
			chain, holder := vrfReplayStart(t, state, vals, byAddr[string(vals.Validators[0].Address)].vrf)
			defer chain.app.Close()

			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, ubtProcess(t, chain, enable, nil, abci.CommitInfo{}))
			_, err := ubtFinalize(chain, enable, nil, abci.CommitInfo{})
			require.NoError(t, err)
			chain.commit(t)

			// The proposal's execution: the stock staking message server, the gov authority.
			p, err := chain.app.StakingKeeper.GetParams(chain.headCtx())
			require.NoError(t, err)
			p.UnbondingTime = ubt
			_, err = stakingkeeper.NewMsgServerImpl(chain.app.StakingKeeper).UpdateParams(chain.headCtx(),
				&stakingtypes.MsgUpdateParams{Authority: chain.app.StakingKeeper.GetAuthority(), Params: p})
			require.NoError(t, err, "the stock staking module accepts any positive unbonding time")

			all := func(int) bool { return true }
			step := func(height int64, set *cmttypes.ValidatorSet, extra ...[]byte) abci.CommitInfo {
				signers := map[string]ed25519.PrivateKey{}
				for _, v := range set.Validators {
					signers[string(v.Address)] = vrfOf[string(v.Address)]
				}
				ext := vpbExtensions(t, chain, holder, height-1, signers)
				ec, lc, _ := vpbCommitInfo(t, set, cons, ext, height-1, all)
				txs := append([][]byte{flagEnvelope(t, ec)}, extra...)
				require.Equal(t, abci.ResponseProcessProposal_ACCEPT, ubtProcess(t, chain, height, txs, lc), "height %d", height)
				res, err := ubtFinalize(chain, height, txs, lc)
				require.NoError(t, err, "height %d", height)
				for i, r := range res.TxResults[1:] {
					require.Zero(t, r.Code, "height %d tx %d: %s", height, i+1, r.Log)
				}
				chain.commit(t)
				seed, ok := chain.app.JobsKeeper.GetDecentralizedSeedContributors(chain.headCtx(), height)
				require.True(t, ok, "height %d stores a seed", height)
				require.Equal(t, uint64(set.Size()), seed)
				return lc
			}

			bond, err := chain.app.StakingKeeper.BondDenom(chain.headCtx())
			require.NoError(t, err)
			undelegate := ubtSign(t, chain, owner, &stakingtypes.MsgUndelegate{
				DelegatorAddress: sdk.AccAddress(owner.PubKey().Address()).String(),
				ValidatorAddress: sdk.ValAddress(leaver).String(),
				Amount:           sdk.NewCoin(bond, sdk.DefaultPowerReduction),
			})
			step(enable+1, vals, undelegate)
			v, err := chain.app.StakingKeeper.GetValidatorByConsAddr(chain.headCtx(), sdk.ConsAddress(leaver))
			require.NoError(t, err)
			require.Equal(t, stakingtypes.Unbonding, v.Status, "the emptied validator leaves the active set at 3")
			require.True(t, v.DelegatorShares.IsZero())

			step(enable+2, vals) // CometBFT's set at 4 still holds it
			_, err = chain.app.StakingKeeper.GetValidatorByConsAddr(chain.headCtx(), sdk.ConsAddress(leaver))
			require.Equal(t, halts, errors.Is(err, stakingtypes.ErrNoValidatorFound),
				"deleted in the EndBlock of 4 exactly when unbonding_time <= interval: %v", err)

			// Height 5: the commit of 4 is signed by the three validators, and no two of them make a commit.
			height := enable + 3
			signers := map[string]ed25519.PrivateKey{}
			for _, val := range vals.Validators {
				signers[string(val.Address)] = vrfOf[string(val.Address)]
			}
			ext := vpbExtensions(t, chain, holder, height-1, signers)
			ec, lc, commit := vpbCommitInfo(t, vals, cons, ext, height-1, all)
			require.NoError(t, vals.VerifyCommit(guardChainID, commit.BlockID, height-1, commit))
			for drop := range vals.Validators {
				_, _, partial := vpbCommitInfo(t, vals, cons, ext, height-1, func(i int) bool { return i != drop })
				require.Error(t, vals.VerifyCommit(guardChainID, partial.BlockID, height-1, partial),
					"no commit of 4 leaves validator %d out", drop)
			}
			prepared, err := chain.app.PrepareProposal(&abci.RequestPrepareProposal{
				Height: height, Time: ubtTime(height), MaxTxBytes: 1 << 20, LocalLastCommit: ec,
				NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
			})
			require.NoError(t, err)
			injected := len(prepared.Txs) > 0 && bytes.HasPrefix(prepared.Txs[0], vrfInjectPrefix)
			require.Equal(t, !halts, injected, "the proposer injects the envelope unless the commit names a deleted validator")
			if halts {
				require.Equal(t, abci.ResponseProcessProposal_REJECT, ubtProcess(t, chain, height, prepared.Txs, lc),
					"the proposer's own block, without the envelope")
				require.Equal(t, abci.ResponseProcessProposal_REJECT, ubtProcess(t, chain, height, [][]byte{flagEnvelope(t, ec)}, lc),
					"an envelope cannot validate either: the deleted validator has no key")
				_, err := ubtFinalize(chain, height, nil, lc)
				require.Error(t, err, "a block without the envelope fails in FinalizeBlock too")
				require.True(t, errors.Is(err, stakingtypes.ErrNoValidatorFound), "the slashing BeginBlocker: %v", err)
				return
			}
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, ubtProcess(t, chain, height, prepared.Txs, lc))
			_, err = ubtFinalize(chain, height, prepared.Txs, lc)
			require.NoError(t, err)
			chain.commit(t)
			// From 5 the set has two validators, and the chain goes on.
			step(height+1, ubtSubset(vals, leaver))
			step(height+2, ubtSubset(vals, leaver))
		})
	}
}

// ubtProposal is a proposal of msgs by proposer, with the fields x/gov requires and no deposit (the
// rule bench sets min_initial_deposit_ratio and min_deposit_ratio to zero).
func ubtProposal(t *testing.T, proposer string, msgs ...sdk.Msg) *govv1.MsgSubmitProposal {
	t.Helper()
	m, err := govv1.NewMsgSubmitProposal(msgs, sdk.NewCoins(), proposer, "", "unbonding rule", "a staking or evidence parameter change", false)
	require.NoError(t, err)
	return m
}

// The evidence params of the mainnet genesis table (consensus.params.evidence), and the window an oracle computes
// for them by hand: 100 000 blocks at the table's 5 s, longer than 48 h.
var (
	ubtTableEvidence = cmtproto.EvidenceParams{MaxAgeNumBlocks: 100000, MaxAgeDuration: 48 * time.Hour, MaxBytes: 1048576}
	ubtTableWindow   = 500000 * time.Second
)

// ubtEvidence is the table's evidence params with another block bound.
func ubtEvidence(blocks int64) cmtproto.EvidenceParams {
	ev := ubtTableEvidence
	ev.MaxAgeNumBlocks = blocks
	return ev
}

// The rule holds on every path a message setting the staking or evidence params can take into the chain, against
// the values in force and those of the proposals still pending.
//
// Each case is one signed transaction in its own block of a real application whose live params are the launch's
// (unbonding 14 days, the table's evidence params), so the ante handler runs as it does on a node. The cases run in
// order, and an accepted proposal stays pending for the cases after it: cases 6 to 9 are the race of two proposals
// that each keep the rule against the state. A refusal must name its reason: the authz case without a grant is
// refused anyway, and only the rule's message tells that this guard refused it.
func TestUnbondingRuleRefusesEveryPathOfAProposal(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	state, vals, validators, actors, _ := vrfReplayGenesis(t, 1)
	chain, _ := vrfReplayStart(t, state, vals, validators[0].vrf)
	defer chain.app.Close()
	ctx := chain.headCtx()
	// No initial deposit, so an accepted case is accepted for what it sets and not refused for its funds.
	gp, err := chain.app.GovKeeper.Params.Get(ctx)
	require.NoError(t, err)
	gp.MinInitialDepositRatio = sdkmath.LegacyZeroDec().String()
	gp.MinDepositRatio = sdkmath.LegacyZeroDec().String()
	require.NoError(t, chain.app.GovKeeper.Params.Set(ctx, gp))
	// The launch's live params.
	base, err := chain.app.StakingKeeper.GetParams(ctx)
	require.NoError(t, err)
	base.UnbondingTime = launchUnbondingTime
	require.NoError(t, chain.app.StakingKeeper.SetParams(ctx, base))
	cp := chain.app.GetConsensusParams(ctx)
	cp.Evidence = &ubtTableEvidence
	require.NoError(t, chain.app.ConsensusParamsKeeper.ParamsStore.Set(ctx, cp))

	gov := chain.app.StakingKeeper.GetAuthority()
	govAddr, err := sdk.AccAddressFromBech32(gov)
	require.NoError(t, err)
	set := func(d time.Duration) *stakingtypes.MsgUpdateParams {
		p := base
		p.UnbondingTime = d
		return &stakingtypes.MsgUpdateParams{Authority: gov, Params: p}
	}
	evidence := func(blocks int64) *consensustypes.MsgUpdateParams {
		ev := ubtEvidence(blocks)
		return &consensustypes.MsgUpdateParams{Authority: chain.app.ConsensusParamsKeeper.GetAuthority(),
			Block: cp.Block, Evidence: &ev, Validator: cp.Validator, Abci: cp.Abci}
	}
	ica := func(enabled bool, allow ...string) *icahosttypes.MsgUpdateParams {
		return &icahosttypes.MsgUpdateParams{Signer: gov, Params: icahosttypes.NewParams(enabled, allow)}
	}
	exec := func(grantee sdk.AccAddress, msgs ...sdk.Msg) *authz.MsgExec {
		m := authz.NewMsgExec(grantee, msgs)
		return &m
	}
	propose := func(msgs ...sdk.Msg) sdk.Msg { return ubtProposal(t, actors[0].address, msgs...) }
	proposer, grantee := actors[0], actors[1]
	granteeAddr := sdk.AccAddress(grantee.key.PubKey().Address())
	const (
		none   = ""
		floor  = "below the floor"
		window = "below the evidence window"
		host   = "interchain accounts host"
	)
	day := 24 * time.Hour

	height := int64(2)
	for _, tc := range []struct {
		name    string
		signer  sanctionActor
		msg     sdk.Msg
		reason  string // the refusal message of the rule, none when the rule lets it through
		success bool   // accepted by the chain
	}{
		{"1 proposal at one second", proposer, propose(set(time.Second)), floor, false},
		{"2 proposal one second under the floor", proposer, propose(set(unbondingTimeFloor - time.Second)), floor, false},
		{"3 proposal at the floor, under the window", proposer, propose(set(unbondingTimeFloor)), window, false},
		{"4 proposal one second under the window", proposer, propose(set(ubtTableWindow - time.Second)), window, false},
		{"5 evidence window raised above the unbonding time in force", proposer, propose(evidence(300000)), window, false},
		{"6 witness: evidence window raised under it (stays pending)", proposer, propose(evidence(200000)), none, true},
		{"7 proposal at the window in force, under the pending window", proposer, propose(set(ubtTableWindow)), window, false},
		{"8 witness: proposal above the pending window (stays pending)", proposer, propose(set(12 * day)), none, true},
		{"9 evidence window under the unbonding in force, over the pending one", proposer, propose(evidence(230000)), window, false},
		{"10 witness: proposal at the launch value", proposer, propose(set(launchUnbondingTime)), none, true},
		{"11 proposal of an authz exec by gov", proposer, propose(exec(govAddr, set(time.Second))), floor, false},
		{"12 witness: proposal of an authz exec by gov at the launch value", proposer, propose(exec(govAddr, set(launchUnbondingTime))), none, true},
		{"13 proposal of a proposal", proposer, propose(ubtProposal(t, gov, set(time.Second))), floor, false},
		{"14 proposal among other messages", proposer, propose(set(launchUnbondingTime), set(unbondingTimeFloor-time.Second)), floor, false},
		{"15 both raised in one proposal, judged against the unbonding in force", proposer, propose(set(20*day), evidence(280000)), window, false},
		{"16 authz exec in a transaction", grantee, exec(granteeAddr, set(time.Second)), floor, false},
		{"17 witness: authz exec at the launch value, refused for its missing grant", grantee, exec(granteeAddr, set(launchUnbondingTime)), none, false},
		{"18 interchain accounts host opened to proposals", proposer, propose(ica(true, sdk.MsgTypeURL(&govv1.MsgSubmitProposal{}))), host, false},
		{"19 interchain accounts host opened to every message", proposer, propose(ica(true, icahosttypes.AllowAllHostMsgs)), host, false},
		{"20 interchain accounts host opened to authz exec", proposer, propose(ica(true, sdk.MsgTypeURL(&authz.MsgExec{}))), host, false},
		{"21 interchain accounts host opened to the evidence params", proposer, propose(ica(true, sdk.MsgTypeURL(&consensustypes.MsgUpdateParams{}))), host, false},
		{"22 witness: interchain accounts host opened to a bank send", proposer, propose(ica(true, sdk.MsgTypeURL(&banktypes.MsgSend{}))), none, true},
		{"23 witness: interchain accounts host closed, every message listed", proposer, propose(ica(false, icahosttypes.AllowAllHostMsgs)), none, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := ubtSign(t, chain, tc.signer.key, tc.msg)
			check, err := chain.app.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
			require.NoError(t, err)
			res, err := chain.app.FinalizeBlock(&abci.RequestFinalizeBlock{
				Height: height, Time: guardStart.Add(time.Duration(height) * time.Second), Txs: [][]byte{tx},
				NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
			})
			require.NoError(t, err)
			chain.commit(t)
			height++
			got := res.TxResults[0]
			for _, r := range []string{floor, window, host} {
				require.Equal(t, tc.reason == r, strings.Contains(got.Log, r), "%q in FinalizeBlock: code %d, %s", r, got.Code, got.Log)
				require.Equal(t, tc.reason == r, strings.Contains(check.Log, r), "%q in CheckTx: %s", r, check.Log)
			}
			require.Equal(t, tc.success, got.Code == 0, "accepted: code %d, %s", got.Code, got.Log)
		})
	}
}

// ubtGovProposal is a proposal of the gov genesis, at id 1, in status.
func ubtGovProposal(t *testing.T, proposer string, status govv1.ProposalStatus, msgs ...sdk.Msg) *govv1.Proposal {
	t.Helper()
	end := guardStart.Add(time.Hour)
	p, err := govv1.NewProposal(msgs, 1, guardStart, end, "", "genesis proposal", "a parameter change in its vote", sdk.MustAccAddressFromBech32(proposer), false)
	require.NoError(t, err)
	p.Status = status
	if status == govv1.StatusVotingPeriod {
		p.VotingStartTime, p.VotingEndTime = &guardStart, &end
	}
	return &p
}

// A genesis outside the rule does not start, through the application's InitChain: its own staking and evidence
// params, and the proposals its gov state still has in deposit or in vote, which x/gov executes without an ante.
func TestUnbondingRuleRefusesAGenesis(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	state, _, _, actors, _ := vrfReplayGenesis(t, 1)
	codecApp := newGuardApp(t, dbm.NewMemDB())
	defer codecApp.Close()
	cdc := codecApp.AppCodec()
	gov := codecApp.StakingKeeper.GetAuthority()
	setUbt := func(d time.Duration) sdk.Msg {
		p := stakingtypes.DefaultParams()
		p.UnbondingTime = d
		return &stakingtypes.MsgUpdateParams{Authority: gov, Params: p}
	}
	sim := *simtestutil.DefaultConsensusParams.Evidence
	for _, tc := range []struct {
		name     string
		ubt      time.Duration
		evidence cmtproto.EvidenceParams
		proposal *govv1.Proposal
		reason   string // "" when the genesis starts
	}{
		{"one second", time.Second, ubtTableEvidence, nil, "below the floor"},
		{"one nanosecond under the floor", unbondingTimeFloor - time.Nanosecond, ubtTableEvidence, nil, "below the floor"},
		{"the floor, under the table's window", unbondingTimeFloor, ubtTableEvidence, nil, "below the evidence window"},
		{"the table's window", ubtTableWindow, ubtTableEvidence, nil, ""},
		{"the launch value with the table's evidence", launchUnbondingTime, ubtTableEvidence, nil, ""},
		{"the launch value with the SDK's 21-day evidence", launchUnbondingTime, sim, nil, "below the evidence window"},
		{"the SDK's 21 days with its 21-day evidence", stakingtypes.DefaultParams().UnbondingTime, sim, nil, ""},
		{"a proposal in its vote at one second", launchUnbondingTime, ubtTableEvidence,
			ubtGovProposal(t, actors[0].address, govv1.StatusVotingPeriod, setUbt(time.Second)), "below the floor"},
		{"a proposal in its deposit raising the window", launchUnbondingTime, ubtTableEvidence,
			ubtGovProposal(t, actors[0].address, govv1.StatusDepositPeriod, &consensustypes.MsgUpdateParams{
				Authority: gov, Evidence: func() *cmtproto.EvidenceParams { ev := ubtEvidence(300000); return &ev }()}), "below the evidence window"},
		{"a proposal in its vote opening the interchain accounts host", launchUnbondingTime, ubtTableEvidence,
			ubtGovProposal(t, actors[0].address, govv1.StatusVotingPeriod, &icahosttypes.MsgUpdateParams{
				Signer: gov, Params: icahosttypes.NewParams(true, []string{icahosttypes.AllowAllHostMsgs})}), "interchain accounts host"},
		{"witness: a passed proposal at one second", launchUnbondingTime, ubtTableEvidence,
			ubtGovProposal(t, actors[0].address, govv1.StatusPassed, setUbt(time.Second)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var genesis map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(state, &genesis))
			staking := stakingtypes.GetGenesisStateFromAppState(cdc, genesis)
			staking.Params.UnbondingTime = tc.ubt
			genesis[stakingtypes.ModuleName] = cdc.MustMarshalJSON(staking)
			if tc.proposal != nil {
				var g govv1.GenesisState
				cdc.MustUnmarshalJSON(genesis[govtypes.ModuleName], &g)
				g.Proposals = append(g.Proposals, tc.proposal)
				g.StartingProposalId = 2
				genesis[govtypes.ModuleName] = cdc.MustMarshalJSON(&g)
			}
			bz, err := json.Marshal(genesis)
			require.NoError(t, err)
			app := New(log.NewNopLogger(), dbm.NewMemDB(), false,
				simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(guardChainID))
			defer app.Close()
			require.NoError(t, app.LoadLatestVersion())
			params := *simtestutil.DefaultConsensusParams
			ev := tc.evidence
			params.Evidence = &ev
			params.Abci = &cmtproto.ABCIParams{VoteExtensionsEnableHeight: vrfReplayEnableHeight}
			_, err = app.InitChain(&abci.RequestInitChain{
				ChainId: guardChainID, InitialHeight: 1, Time: guardStart, ConsensusParams: &params, AppStateBytes: bz,
			})
			if tc.reason == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.reason)
		})
	}
}

// The rule itself, at its edges, against an oracle written here.
func TestUnbondingRuleEdge(t *testing.T) {
	require.Error(t, checkUnbondingTimeFloor(0))
	require.Error(t, checkUnbondingTimeFloor(unbondingTimeFloor-time.Nanosecond))
	require.NoError(t, checkUnbondingTimeFloor(unbondingTimeFloor))
	require.NoError(t, checkUnbondingTimeFloor(launchUnbondingTime))
	require.Less(t, unbondingTimeFloor, launchUnbondingTime, "the launch value stays above the floor")
	require.Greater(t, unbondingTimeFloor, 1000*ubtInterval, "the floor is far above a block")

	for _, tc := range []struct {
		name string
		ev   cmtproto.EvidenceParams
		want time.Duration
	}{
		{"the table: the block bound is the longer", ubtTableEvidence, ubtTableWindow},
		{"the SDK's simulation: the duration is the longer", *simtestutil.DefaultConsensusParams.Evidence, 504 * time.Hour},
		{"no block bound", cmtproto.EvidenceParams{MaxAgeDuration: time.Hour}, time.Hour},
		{"a negative block bound counts nothing", cmtproto.EvidenceParams{MaxAgeNumBlocks: -5, MaxAgeDuration: time.Hour}, time.Hour},
		{"a block bound too large for a duration", cmtproto.EvidenceParams{MaxAgeNumBlocks: math.MaxInt64 / 2}, time.Duration(math.MaxInt64)},
	} {
		require.Equal(t, tc.want, evidenceWindow(tc.ev), tc.name)
	}
	require.NoError(t, checkUnbondingAgainstWindow(ubtTableWindow, ubtTableWindow), "equal is enough")
	require.Error(t, checkUnbondingAgainstWindow(ubtTableWindow-time.Nanosecond, ubtTableWindow))
	// Two values the rule judges in both directions: an own window against an unbonding time in force.
	require.Error(t, checkParamChanges(paramChanges{windows: []time.Duration{2 * time.Hour}}, []time.Duration{time.Hour}, nil))
	require.NoError(t, checkParamChanges(paramChanges{windows: []time.Duration{time.Hour}}, []time.Duration{time.Hour}, nil))
}

// The block interval the rule converts the evidence block bound with is the mainnet table's, and the table's own
// staking and evidence params keep the rule. The table is read where mainnetTablePath finds it; the public tree has
// none, and there alone the test skips.
func TestEvidenceBlockIntervalIsTheTables(t *testing.T) {
	path := mainnetTablePath(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tab struct {
		BlockInterval struct {
			Seconds int64 `json:"seconds"`
		} `json:"block_interval"`
		Entries map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	require.Equal(t, evidenceBlockInterval, time.Duration(tab.BlockInterval.Seconds)*time.Second, "block_interval.seconds of %s", path)
	text := func(key string) string {
		var v string
		require.NoError(t, json.Unmarshal(tab.Entries[key].Value, &v), key)
		return v
	}
	ubt, err := time.ParseDuration(text("staking.params.unbonding_time"))
	require.NoError(t, err)
	ageNs, err := strconv.ParseInt(text("consensus.params.evidence.max_age_duration"), 10, 64)
	require.NoError(t, err)
	blocks, err := strconv.ParseInt(text("consensus.params.evidence.max_age_num_blocks"), 10, 64)
	require.NoError(t, err)
	ev := cmtproto.EvidenceParams{MaxAgeNumBlocks: blocks, MaxAgeDuration: time.Duration(ageNs)}
	require.Equal(t, ubtTableEvidence.MaxAgeNumBlocks, ev.MaxAgeNumBlocks, "the bench's copy of the table")
	require.Equal(t, ubtTableEvidence.MaxAgeDuration, ev.MaxAgeDuration, "the bench's copy of the table")
	require.NoError(t, checkUnbondingTimeFloor(ubt))
	require.NoError(t, checkUnbondingAgainstWindow(ubt, evidenceWindow(ev)))
}

// The interchain-accounts host cannot be opened to the rule's messages by the mainnet genesis: the builder refuses
// any opening (genesis_mainnet_ibc.go::checkMainnetIBCClosed), and every type the host would then execute without an
// ante is one icaHostOpensBypass names, so a later opening by a proposal is refused in the ante
// (TestUnbondingRuleRefusesEveryPathOfAProposal, cases 18 to 21).
func TestIcaHostCannotBypassTheUnbondingRule(t *testing.T) {
	for _, typ := range []string{
		icahosttypes.AllowAllHostMsgs,
		sdk.MsgTypeURL(&govv1.MsgSubmitProposal{}),
		sdk.MsgTypeURL(&authz.MsgExec{}),
		sdk.MsgTypeURL(&stakingtypes.MsgUpdateParams{}),
		sdk.MsgTypeURL(&consensustypes.MsgUpdateParams{}),
	} {
		got, open := icaHostOpensBypass(icahosttypes.NewParams(true, []string{sdk.MsgTypeURL(&banktypes.MsgSend{}), typ}))
		require.True(t, open, typ)
		require.Equal(t, typ, got)
		_, open = icaHostOpensBypass(icahosttypes.NewParams(false, []string{typ}))
		require.False(t, open, "a closed host executes nothing: %s", typ)
		table, err := json.Marshal(map[string]any{"host_enabled": true, "allow_messages": []string{typ}})
		require.NoError(t, err)
		require.ErrorContains(t, checkMainnetIBCClosed(map[string]json.RawMessage{
			"interchainaccounts.host_genesis_state.params": table,
		}), "interchainaccounts.host_genesis_state.params.host_enabled is true", "the mainnet builder refuses a host open to %s", typ)
	}
	_, open := icaHostOpensBypass(icahosttypes.NewParams(true, []string{sdk.MsgTypeURL(&banktypes.MsgSend{})}))
	require.False(t, open, "a bank send sets no param of the rule")
}

// raiseSimUnbondingToTheRule raises a simulated staking unbonding time to the rule: at least the floor and the
// evidence window of the SDK's simulated consensus params (504 h). The SDK's random staking genesis draws a few
// hours to a few days, and InitChain refuses what is below the rule, so the simulation geneses
// (jobs_sim_test.go, sim_miner_bond_test.go, chain_checks_simulation_test.go) pass through here.
func raiseSimUnbondingToTheRule(cdc codec.JSONCodec, raw map[string]json.RawMessage) {
	st, ok := raw[stakingtypes.ModuleName]
	if !ok {
		return
	}
	var staking stakingtypes.GenesisState
	cdc.MustUnmarshalJSON(st, &staking)
	least := max(unbondingTimeFloor, evidenceWindow(*simtestutil.DefaultConsensusParams.Evidence))
	if staking.Params.UnbondingTime < least {
		staking.Params.UnbondingTime = least
		raw[stakingtypes.ModuleName] = cdc.MustMarshalJSON(&staking)
	}
}
