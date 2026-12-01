package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	cmtcrypto "github.com/cometbft/cometbft/proto/tendermint/crypto"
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
	"github.com/stretchr/testify/require"

	emissionkeeper "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

const flagEnableHeight int64 = 7
const flagChainID = "vote-flag-test"

type flagPublicKeys []cmtcrypto.PublicKey

func (keys flagPublicKeys) GetPubKeyByConsAddr(_ context.Context, addr sdk.ConsAddress) (cmtcrypto.PublicKey, error) {
	for _, key := range keys {
		pk, err := cryptoenc.PubKeyFromProto(key)
		if err != nil {
			return cmtcrypto.PublicKey{}, err
		}
		if bytes.Equal(pk.Address(), addr) {
			return key, nil
		}
	}
	return cmtcrypto.PublicKey{}, fmt.Errorf("validator %X missing", addr)
}

type flagFixture struct {
	ec    abci.ExtendedCommitInfo
	lc    abci.CommitInfo
	keys  flagPublicKeys
	index int
}

// flagCommit builds a signed CometBFT commit and uses its ABCI conversions for both handlers.
// The small validators let every flag transition keep more than two thirds of power committed.
func flagCommit(t *testing.T, target cmtproto.BlockIDFlag, height int64) flagFixture {
	t.Helper()
	powers := []int64{100, 10, 4, 3, 2}
	privKeys := make([]ed25519.PrivKey, len(powers))
	vals := make([]*cmttypes.Validator, len(powers))
	for i, power := range powers {
		privKeys[i] = ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprintf("vote-flag-fixture-%d", i)))
		vals[i] = cmttypes.NewValidator(privKeys[i].PubKey(), power)
	}
	valSet := cmttypes.NewValidatorSet(vals)
	blockID := cmttypes.BlockID{
		Hash:          bytes.Repeat([]byte{1}, 32),
		PartSetHeader: cmttypes.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{2}, 32)},
	}
	ec := &cmttypes.ExtendedCommit{Height: height - 1, Round: 2, BlockID: blockID}
	f := flagFixture{index: 2}
	flags := []cmtproto.BlockIDFlag{
		cmtproto.BlockIDFlagCommit, cmtproto.BlockIDFlagCommit, target,
		cmtproto.BlockIDFlagNil, cmtproto.BlockIDFlagAbsent,
	}
	for i, val := range valSet.Validators {
		key := privKeys[i]
		require.Equal(t, val.Address, key.PubKey().Address())
		pk, err := cryptoenc.PubKeyToProto(key.PubKey())
		require.NoError(t, err)
		f.keys = append(f.keys, pk)
		if flags[i] == cmtproto.BlockIDFlagAbsent {
			ec.ExtendedSignatures = append(ec.ExtendedSignatures, cmttypes.ExtendedCommitSig{
				CommitSig: cmttypes.NewCommitSigAbsent(),
			})
			continue
		}
		vote := &cmttypes.Vote{
			Type: cmtproto.PrecommitType, Height: height - 1, Round: ec.Round,
			Timestamp: time.Unix(1, 0).UTC(), ValidatorAddress: val.Address, ValidatorIndex: int32(i),
		}
		if flags[i] == cmtproto.BlockIDFlagCommit {
			vote.BlockID = blockID
			if height > flagEnableHeight {
				vote.Extension = []byte{byte(i + 1)}
			}
		}
		vote.Signature, err = key.Sign(cmttypes.VoteSignBytes(flagChainID, vote.ToProto()))
		require.NoError(t, err)
		if flags[i] == cmtproto.BlockIDFlagCommit && height > flagEnableHeight {
			vote.ExtensionSignature, err = key.Sign(cmttypes.VoteExtensionSignBytes(flagChainID, vote.ToProto()))
			require.NoError(t, err)
		}
		ec.ExtendedSignatures = append(ec.ExtendedSignatures, vote.ExtendedCommitSig())
	}
	require.NoError(t, ec.ValidateBasic())
	require.NoError(t, valSet.VerifyCommit(flagChainID, blockID, height-1, ec.ToCommit()))
	f.ec = cmtstate.BuildExtendedCommitInfo(ec, valSet, 1,
		cmttypes.ABCIParams{VoteExtensionsEnableHeight: flagEnableHeight})
	f.lc = cmtstate.BuildLastCommitInfo(&cmttypes.Block{
		Header: cmttypes.Header{Height: height}, LastCommit: ec.ToCommit(),
	}, valSet, 1)
	return f
}

func (f flagFixture) ctx(height int64) sdk.Context {
	return veContext(flagEnableHeight).
		WithHeaderInfo(header.Info{Height: height, ChainID: flagChainID}).
		WithCometInfo(baseapp.NewBlockInfo(nil, nil, nil, f.lc))
}

func (f flagFixture) validate(ctx sdk.Context, ec abci.ExtendedCommitInfo, height int64) error {
	return baseapp.ValidateVoteExtensions(ctx, f.keys, height, flagChainID, ec)
}

func flagEnvelope(t *testing.T, ec abci.ExtendedCommitInfo) []byte {
	t.Helper()
	bz, err := ec.Marshal()
	require.NoError(t, err)
	return append(append([]byte{}, vrfInjectPrefix...), bz...)
}

func TestProcessProposalRejectsForgedVoteFlags(t *testing.T) {
	flags := []cmtproto.BlockIDFlag{cmtproto.BlockIDFlagCommit, cmtproto.BlockIDFlagAbsent, cmtproto.BlockIDFlagNil}
	for _, from := range flags {
		for _, to := range flags {
			if from == to {
				continue
			}
			t.Run(fmt.Sprintf("%s_to_%s", from, to), func(t *testing.T) {
				const height = flagEnableHeight + 1
				f := flagCommit(t, cmtproto.BlockIDFlagCommit, height)
				// Retain a valid signed payload even for non-commit flags. The SDK skips it,
				// so changing only the flag isolates this guard from signature validation.
				f.ec.Votes[f.index].BlockIdFlag = from
				f.lc.Votes[f.index].BlockIdFlag = from
				require.NoError(t, f.validate(f.ctx(height), f.ec, height))
				original := flagEnvelope(t, f.ec)
				var forged abci.ExtendedCommitInfo
				require.NoError(t, forged.Unmarshal(original[len(vrfInjectPrefix):]))
				forged.Votes[f.index].BlockIdFlag = to
				require.NoError(t, f.validate(f.ctx(height), forged, height), "the pinned SDK alone accepts the forgery")
				spy := &nextSpy{}
				process := newProcessProposalHandler(spy.handler, f.validate)
				req := &abci.RequestProcessProposal{
					Height: height, ProposedLastCommit: f.lc,
					Txs: [][]byte{flagEnvelope(t, forged), []byte("tx")},
				}
				resp, err := process(f.ctx(height), req)
				require.NoError(t, err)
				require.Equal(t, abci.ResponseProcessProposal_REJECT, resp.Status)
				require.False(t, spy.called)
			})
		}
	}
}

func TestPreparedVoteFlagsRemainLive(t *testing.T) {
	for _, flag := range []cmtproto.BlockIDFlag{cmtproto.BlockIDFlagCommit, cmtproto.BlockIDFlagAbsent, cmtproto.BlockIDFlagNil} {
		t.Run(flag.String(), func(t *testing.T) {
			const height = flagEnableHeight + 1
			f := flagCommit(t, flag, height)
			prepare := newPrepareProposalHandler(baseapp.NoOpPrepareProposal(), f.validate)
			prepared, err := prepare(f.ctx(height), &abci.RequestPrepareProposal{
				Height: height, LocalLastCommit: f.ec, MaxTxBytes: 10000, Txs: [][]byte{[]byte("tx")},
			})
			require.NoError(t, err)
			require.Len(t, prepared.Txs, 2, "preparation must inject, rather than fall back")
			require.True(t, bytes.HasPrefix(prepared.Txs[0], vrfInjectPrefix))
			var injected abci.ExtendedCommitInfo
			require.NoError(t, injected.Unmarshal(prepared.Txs[0][len(vrfInjectPrefix):]))
			require.Equal(t, f.ec, injected)
			spy := &nextSpy{}
			process := newProcessProposalHandler(spy.handler, f.validate)
			req := &abci.RequestProcessProposal{Height: height, ProposedLastCommit: f.lc, Txs: prepared.Txs}
			resp, err := process(f.ctx(height), req)
			require.NoError(t, err)
			require.Equal(t, abci.ResponseProcessProposal_ACCEPT, resp.Status)
			require.True(t, spy.called)
			require.Equal(t, [][]byte{[]byte("tx")}, spy.txsSeen)
			require.Len(t, req.Txs, 2)
		})
	}
}

func TestVoteFlagValidationAtActivationBoundary(t *testing.T) {
	for _, height := range []int64{flagEnableHeight - 1, flagEnableHeight, flagEnableHeight + 1} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			f := flagCommit(t, cmtproto.BlockIDFlagCommit, height)
			validated := false
			validate := func(ctx sdk.Context, ec abci.ExtendedCommitInfo, h int64) error {
				validated = true
				return f.validate(ctx, ec, h)
			}
			prepare := newPrepareProposalHandler(baseapp.NoOpPrepareProposal(), validate)
			prepared, err := prepare(f.ctx(height), &abci.RequestPrepareProposal{
				Height: height, LocalLastCommit: f.ec, MaxTxBytes: 10000, Txs: [][]byte{[]byte("tx")},
			})
			require.NoError(t, err)
			active := height > flagEnableHeight
			require.Equal(t, active, validated)
			if active {
				require.Len(t, prepared.Txs, 2)
			} else {
				require.Equal(t, [][]byte{[]byte("tx")}, prepared.Txs)
			}
			f.ec.Votes[f.index].BlockIdFlag = cmtproto.BlockIDFlagAbsent
			spy := &nextSpy{}
			process := newProcessProposalHandler(spy.handler, validate)
			req := &abci.RequestProcessProposal{Height: height, ProposedLastCommit: f.lc, Txs: [][]byte{flagEnvelope(t, f.ec)}}
			resp, err := process(f.ctx(height), req)
			require.NoError(t, err)
			if active {
				require.Equal(t, abci.ResponseProcessProposal_REJECT, resp.Status)
				require.False(t, spy.called)
			} else {
				require.Equal(t, abci.ResponseProcessProposal_ACCEPT, resp.Status)
				require.True(t, spy.called)
				require.Equal(t, req.Txs, spy.txsSeen)
			}
		})
	}
}

func TestProcessProposalRejectsUnknownVoteFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		ext  cmtproto.BlockIDFlag
		last cmtproto.BlockIDFlag
	}{
		{"omitted extension flag", cmtproto.BlockIDFlagUnknown, cmtproto.BlockIDFlagCommit},
		{"omitted last commit flag", cmtproto.BlockIDFlagCommit, cmtproto.BlockIDFlagUnknown},
		{"both omitted", cmtproto.BlockIDFlagUnknown, cmtproto.BlockIDFlagUnknown},
		{"undefined positive", cmtproto.BlockIDFlag(4), cmtproto.BlockIDFlag(4)},
		{"undefined negative", cmtproto.BlockIDFlag(-1), cmtproto.BlockIDFlag(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const height = flagEnableHeight + 1
			f := flagCommit(t, cmtproto.BlockIDFlagCommit, height)
			f.ec.Votes[f.index].BlockIdFlag = tc.ext
			f.lc.Votes[f.index].BlockIdFlag = tc.last
			spy := &nextSpy{}
			process := newProcessProposalHandler(spy.handler, f.validate)
			resp, err := process(f.ctx(height), &abci.RequestProcessProposal{
				Height: height, ProposedLastCommit: f.lc, Txs: [][]byte{flagEnvelope(t, f.ec)},
			})
			require.NoError(t, err)
			require.Equal(t, abci.ResponseProcessProposal_REJECT, resp.Status)
			require.False(t, spy.called)
		})
	}
}

func TestProcessProposalVoteFlagsRequireMatchingValidators(t *testing.T) {
	for _, mutation := range []string{"missing vote", "extra vote", "wrong address", "reordered votes"} {
		t.Run(mutation, func(t *testing.T) {
			const height = flagEnableHeight + 1
			f := flagCommit(t, cmtproto.BlockIDFlagCommit, height)
			switch mutation {
			case "missing vote":
				f.lc.Votes = f.lc.Votes[:len(f.lc.Votes)-1]
			case "extra vote":
				f.lc.Votes = append(f.lc.Votes, f.lc.Votes[0])
			case "wrong address":
				f.lc.Votes[f.index].Validator.Address = []byte("other validator")
			case "reordered votes":
				f.lc.Votes[0], f.lc.Votes[1] = f.lc.Votes[1], f.lc.Votes[0]
			}
			spy := &nextSpy{}
			process := newProcessProposalHandler(spy.handler, f.validate)
			resp, err := process(f.ctx(height), &abci.RequestProcessProposal{
				Height: height, ProposedLastCommit: f.lc, Txs: [][]byte{flagEnvelope(t, f.ec)},
			})
			require.NoError(t, err)
			require.Equal(t, abci.ResponseProcessProposal_REJECT, resp.Status)
			require.False(t, spy.called)
		})
	}
}

// The constructor must install the flag check on the application's ABCI entry point.
func TestAppProcessProposalChecksInjectedVoteFlags(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	const height = flagEnableHeight + 1
	f := flagCommit(t, cmtproto.BlockIDFlagCommit, height)
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true,
		simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(flagChainID))
	vals := make([]*cmttypes.Validator, len(f.ec.Votes))
	for i, vote := range f.ec.Votes {
		pk, err := cryptoenc.PubKeyFromProto(f.keys[i])
		require.NoError(t, err)
		vals[i] = cmttypes.NewValidator(pk, vote.Validator.Power)
	}
	valSet := cmttypes.NewValidatorSet(vals)
	account := authtypes.NewBaseAccountWithAddress(sdk.AccAddress(bytes.Repeat([]byte{9}, 20)))
	reserve := banktypes.Balance{
		Address: authtypes.NewModuleAddress(emissiontypes.ModuleName).String(),
		Coins:   sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(emissionkeeper.GenesisReserveU))),
	}
	genesis, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet,
		[]authtypes.GenesisAccount{account}, reserve)
	require.NoError(t, err)
	// The SDK fixture assigns one unit of power per validator. Match this commit's powers
	// in staking and the bonded pool so the application's validator set is the same.
	stakingGenesis := stakingtypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	for i, vote := range f.ec.Votes {
		tokens := sdk.DefaultPowerReduction.MulRaw(vote.Validator.Power)
		stakingGenesis.Validators[i].Tokens = tokens
		stakingGenesis.Validators[i].DelegatorShares = sdkmath.LegacyNewDecFromInt(tokens)
		stakingGenesis.Delegations[i].Shares = sdkmath.LegacyNewDecFromInt(tokens)
	}
	genesis[stakingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(stakingGenesis)
	bankGenesis := banktypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	bankGenesis.Supply = sdk.NewCoins()
	for i := range bankGenesis.Balances {
		balance := &bankGenesis.Balances[i]
		if balance.Address == authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String() {
			balance.Coins = sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom,
				sdk.DefaultPowerReduction.MulRaw(valSet.TotalVotingPower())))
		}
		bankGenesis.Supply = bankGenesis.Supply.Add(balance.Coins...)
	}
	genesis[banktypes.ModuleName] = app.AppCodec().MustMarshalJSON(bankGenesis)
	slashingGenesis := slashingtypes.DefaultGenesisState()
	for _, val := range valSet.Validators {
		addr := sdk.ConsAddress(val.Address)
		slashingGenesis.SigningInfos = append(slashingGenesis.SigningInfos, slashingtypes.SigningInfo{
			Address:              addr.String(),
			ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(addr, 0, 0, time.Unix(0, 0).UTC(), false, 0),
		})
	}
	genesis[slashingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(slashingGenesis)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	params := *simtestutil.DefaultConsensusParams
	params.Abci = &cmtproto.ABCIParams{VoteExtensionsEnableHeight: flagEnableHeight}
	_, err = app.InitChain(&abci.RequestInitChain{
		ChainId: flagChainID, InitialHeight: 1, Time: guardStart,
		ConsensusParams: &params, AppStateBytes: state,
	})
	require.NoError(t, err)
	chain := &guardChain{app: app, valSet: valSet}
	for h := int64(1); h < height; h++ {
		_, err = chain.block(h, guardStart.Add(time.Duration(h)*time.Second))
		require.NoError(t, err)
		chain.commit(t)
	}

	var forged abci.ExtendedCommitInfo
	require.NoError(t, forged.Unmarshal(flagEnvelope(t, f.ec)[len(vrfInjectPrefix):]))
	forged.Votes[f.index].BlockIdFlag = cmtproto.BlockIDFlagAbsent
	req := &abci.RequestProcessProposal{
		Height: height, Time: guardStart.Add(time.Duration(height) * time.Second),
		Hash: guardHash("vote flags"), NextValidatorsHash: valSet.Hash(),
		ProposerAddress: valSet.Proposer.Address, ProposedLastCommit: f.lc,
		Txs: [][]byte{flagEnvelope(t, forged)},
	}
	resp, err := app.ProcessProposal(req)
	require.NoError(t, err)
	finish := func() {
		_, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: height, Time: req.Time, Hash: req.Hash, NextValidatorsHash: req.NextValidatorsHash,
			ProposerAddress: req.ProposerAddress, DecidedLastCommit: f.lc, Txs: req.Txs,
		})
		require.NoError(t, err)
	}
	if resp.Status == abci.ResponseProcessProposal_ACCEPT {
		// Drain optimistic execution before reporting a bypassed guard in the mutation run.
		finish()
	}
	require.Equal(t, abci.ResponseProcessProposal_REJECT, resp.Status, "startup must install the flag check")

	req.Txs[0] = flagEnvelope(t, f.ec)
	resp, err = app.ProcessProposal(req)
	require.NoError(t, err)
	require.Equal(t, abci.ResponseProcessProposal_ACCEPT, resp.Status, "matching flags must pass the installed SDK validator")
	// Finalization waits for the optimistic execution started by the accepted proposal.
	finish()
	chain.commit(t)
}
