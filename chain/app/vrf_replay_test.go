package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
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

const vrfReplayEnableHeight int64 = 2

type vrfReplayValidator struct {
	consensus cmted.PrivKey
	vrf       ed25519.PrivateKey
}

// Keep the funded actors from task 30, and replace its anonymous validator fixture.
func vrfReplayGenesis(t *testing.T, count int) ([]byte, *cmttypes.ValidatorSet, []vrfReplayValidator, []sanctionActor, map[string]sanctionActor) {
	t.Helper()
	state, _, actors, byID := sanctionGenesis(t)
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
	balances := make([]banktypes.Balance, 0, len(bank.Balances))
	for _, balance := range bank.Balances {
		if balance.Address != authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String() {
			balances = append(balances, balance)
		}
	}
	keys := make([]vrfReplayValidator, count)
	vals := make([]*cmttypes.Validator, count)
	for i := range keys {
		keys[i] = vrfReplayValidator{consensus: cmted.GenPrivKey(), vrf: testKey(t)}
		vals[i] = cmttypes.NewValidator(keys[i].consensus.PubKey(), 1)
	}
	valSet := cmttypes.NewValidatorSet(vals)
	// CometBFT orders equal-power validators by address, independently of creation order.
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(keys[i].consensus.PubKey().Address(), keys[j].consensus.PubKey().Address()) < 0
	})
	genesis, err = simtestutil.GenesisStateWithValSet(app.AppCodec(), genesis, valSet, accounts, balances...)
	require.NoError(t, err)
	// The SDK helper adds one bond to the pool even for several validators.
	bank = *banktypes.GetGenesisStateFromAppState(app.AppCodec(), genesis)
	for i := range bank.Balances {
		if bank.Balances[i].Address == authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String() {
			bank.Balances[i].Coins = sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdk.DefaultPowerReduction.MulRaw(int64(count))))
		}
	}
	genesis[banktypes.ModuleName] = app.AppCodec().MustMarshalJSON(&bank)
	slashing := slashingtypes.DefaultGenesisState()
	var jobs jobstypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
	for i, val := range valSet.Validators {
		require.Equal(t, val.Address, keys[i].consensus.PubKey().Address())
		addr := sdk.ConsAddress(val.Address)
		slashing.SigningInfos = append(slashing.SigningInfos, slashingtypes.SigningInfo{
			Address:              addr.String(),
			ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(addr, 0, 0, time.Unix(0, 0).UTC(), false, 0),
		})
		jobs.ValidatorVrfPubkey = append(jobs.ValidatorVrfPubkey, jobstypes.StringEntry{
			Key: sdk.AccAddress(val.Address).String(), Value: hexPub(keys[i].vrf),
		})
	}
	genesis[slashingtypes.ModuleName] = app.AppCodec().MustMarshalJSON(slashing)
	genesis[jobstypes.ModuleName] = app.AppCodec().MustMarshalJSON(&jobs)
	state, err = json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet, keys, actors, byID
}

func vrfReplayStart(t *testing.T, state []byte, vals *cmttypes.ValidatorSet, sk ed25519.PrivateKey) (*guardChain, *vrfKeyHolder) {
	t.Helper()
	app := New(log.NewNopLogger(), dbm.NewMemDB(), false,
		simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(guardChainID))
	// Replace only the disk key source, before sealing. The handler and alpha are shipped code.
	keys := newVrfKeyHolder(func() (ed25519.PrivateKey, string) { return nil, "test validator has no key" })
	keys.sk = sk
	app.SetExtendVoteHandler(newExtendVoteHandler(keys, app.vrfVoteAlphaWithHash))
	require.NoError(t, app.LoadLatestVersion())
	params := *simtestutil.DefaultConsensusParams
	params.Abci = &cmtproto.ABCIParams{VoteExtensionsEnableHeight: vrfReplayEnableHeight}
	blockParams := *params.Block
	// Task 30 batches forty signed registrations in one block.
	blockParams.MaxGas = 2_000_000_000
	params.Block = &blockParams
	_, err := app.InitChain(&abci.RequestInitChain{
		ChainId: guardChainID, InitialHeight: 1, Time: guardStart, ConsensusParams: &params, AppStateBytes: state,
	})
	require.NoError(t, err)
	chain := &guardChain{app: app, valSet: vals}
	_, err = chain.blockOf(1, guardStart, vrfReplayHash(1))
	require.NoError(t, err)
	chain.commit(t)
	return chain, keys
}

func vrfReplayHash(height int64) []byte { return guardHash(fmt.Sprintf("vrf replay block %d", height)) }

// An independent encoding of the documented seed format avoids sharing a broken aggregator.
func vrfReplayExpected(betas [][]byte) []byte {
	if len(betas) == 0 {
		return nil
	}
	sort.Slice(betas, func(i, j int) bool { return bytes.Compare(betas[i], betas[j]) < 0 })
	buf := []byte("dendra/vrf/aggregate/v1")
	for _, beta := range betas {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(beta)))
		buf = append(buf, beta...)
	}
	hash := sha256.Sum256(buf)
	return hash[:]
}

type vrfReplay struct {
	nodes      [2]*guardChain
	holders    [2]*vrfKeyHolder
	validators []vrfReplayValidator
	mode       string
	flags      map[string]int // the votes cast with another flag than Commit, by kind (vrfReplayFlag)
}

const (
	vrfFlagCommit       = "commit"
	vrfFlagAbsent       = "absent"
	vrfFlagNil          = "nil"
	vrfFlagNilExtension = "nil with extension"
)

// vrfReplayFlag is the vote of validator i on the block at height in the plain blocks of a replay with four
// validators or more. Every other run of four heights, one validator in turn leaves the Commit flag: absent, nil,
// or nil with a valid VRF proof that a hostile proposer puts in its envelope. baseapp.ValidateVoteExtensions skips
// every vote that is not a Commit, so for that last vote only the flag check of
// app/vote_extensions.go::tallyVotes keeps the proof out of the seed, and the power of every vote stays in the
// denominator of aggregateSeed. A quarter of the power then never contributes, and three quarters still clear the
// two-thirds power bar of x/jobs/keeper/decentralized_seed.go::committeeBaseSeed.
func vrfReplayFlag(count int, height int64, i int) string {
	if count < 4 || (height/4)%2 != 0 || int(height%int64(count)) != i {
		return vrfFlagCommit
	}
	switch (height / 8) % 3 {
	case 0:
		return vrfFlagAbsent
	case 1:
		return vrfFlagNil
	}
	return vrfFlagNilExtension
}

// The normal rejection case retries empty in a later round. A separate hostile envelope
// checks that aggregation also discards a signed proof rejected by verification.
func (r *vrfReplay) commitInfo(t *testing.T, height int64) (abci.ExtendedCommitInfo, abci.CommitInfo, []byte, int) {
	t.Helper()
	blockID := cmttypes.BlockID{Hash: vrfReplayHash(height), PartSetHeader: cmttypes.PartSetHeader{Total: 1, Hash: guardHash("vrf replay parts")}}
	ec := &cmttypes.ExtendedCommit{Height: height, Round: 1, BlockID: blockID}
	if r.mode == "invalid" {
		ec.Round = 2
	}
	var betas [][]byte
	type envelopeProof struct{ extension, signature []byte }
	hostile := map[int]envelopeProof{} // nil votes the proposer's envelope gives a valid proof
	for i, validator := range r.validators {
		node := i % len(r.nodes)
		empty := r.mode == "all absent" || ((r.mode == "absent" || r.mode == "invalid") && i == len(r.validators)-1)
		bad := r.mode == "injected invalid" && i == len(r.validators)-1
		extend := func(absent bool) []byte {
			t.Helper()
			nodes := []int{node}
			if len(r.validators) == 1 {
				nodes = []int{0, 1}
			}
			var extension []byte
			for j, signer := range nodes {
				key := r.holders[signer]
				key.mu.Lock()
				key.sk = validator.vrf
				if absent {
					key.sk = nil
				}
				key.mu.Unlock()
				resp, err := r.nodes[signer].app.ExtendVote(context.Background(), &abci.RequestExtendVote{Height: height, Hash: blockID.Hash})
				require.NoError(t, err)
				key.mu.Lock()
				key.sk = validator.vrf
				key.mu.Unlock()
				canonical := append([]byte(nil), resp.VoteExtension...)
				if j > 0 {
					require.Equal(t, extension, canonical, "replicas of one signer produce the same extension")
				}
				extension = canonical
			}
			return extension
		}
		verify := func(extension []byte, want abci.ResponseVerifyVoteExtension_VerifyStatus) {
			t.Helper()
			for _, chain := range r.nodes {
				resp, err := chain.app.VerifyVoteExtension(&abci.RequestVerifyVoteExtension{
					Height: height, Hash: blockID.Hash, ValidatorAddress: validator.consensus.PubKey().Address(), VoteExtension: extension,
				})
				require.NoError(t, err)
				require.Equal(t, want, resp.Status, "height %d validator %d mode %s", height, i, r.mode)
			}
		}
		flag := vrfFlagCommit
		if r.mode == "" {
			flag = vrfReplayFlag(len(r.validators), height, i)
		}
		switch flag {
		case vrfFlagAbsent:
			ec.ExtendedSignatures = append(ec.ExtendedSignatures, cmttypes.NewExtendedCommitSigAbsent())
			r.flags[flag]++
			continue
		case vrfFlagNil, vrfFlagNilExtension:
			// A nil precommit carries no extension in the commit (cmttypes.ExtendedCommitSig.EnsureExtension).
			vote := &cmttypes.Vote{
				Type: cmtproto.PrecommitType, Height: height, Round: ec.Round, BlockID: cmttypes.BlockID{},
				Timestamp: guardStart.Add(time.Duration(height) * time.Second), ValidatorAddress: validator.consensus.PubKey().Address(),
				ValidatorIndex: int32(i),
			}
			var err error
			vote.Signature, err = validator.consensus.Sign(cmttypes.VoteSignBytes(guardChainID, vote.ToProto()))
			require.NoError(t, err)
			ec.ExtendedSignatures = append(ec.ExtendedSignatures, vote.ExtendedCommitSig())
			if flag == vrfFlagNilExtension {
				// The proof is a valid one, signed: only its flag keeps it out of the seed.
				extension := extend(false)
				require.Len(t, extension, vrf.ProofSize)
				verify(extension, abci.ResponseVerifyVoteExtension_ACCEPT)
				signed := &cmttypes.Vote{
					Type: cmtproto.PrecommitType, Height: height, Round: ec.Round, BlockID: blockID,
					Timestamp: vote.Timestamp, ValidatorAddress: vote.ValidatorAddress, ValidatorIndex: vote.ValidatorIndex, Extension: extension,
				}
				signature, err := validator.consensus.Sign(cmttypes.VoteExtensionSignBytes(guardChainID, signed.ToProto()))
				require.NoError(t, err)
				hostile[i] = envelopeProof{extension, signature}
			}
			r.flags[flag]++
			continue
		}
		if r.mode == "invalid" && empty {
			forged := append([]byte(nil), extend(false)...)
			require.Len(t, forged, vrf.ProofSize)
			forged[len(forged)-1] ^= 1
			verify(forged, abci.ResponseVerifyVoteExtension_REJECT)
		}
		extension := extend(empty)
		if bad {
			extension[len(extension)-1] ^= 1
			verify(extension, abci.ResponseVerifyVoteExtension_REJECT)
		} else {
			verify(extension, abci.ResponseVerifyVoteExtension_ACCEPT)
		}
		if !empty && !bad {
			require.Len(t, extension, vrf.ProofSize)
			// Bind the oracle to the actual height and block hash, independently of the app's alpha helper.
			alpha := binary.BigEndian.AppendUint64([]byte("dendra/vrf/ve/v1"), uint64(height))
			alpha = append(alpha, blockID.Hash...)
			ok, beta := vrf.Verify(validator.vrf.Public().(ed25519.PublicKey), alpha, extension)
			require.True(t, ok)
			betas = append(betas, beta)
		} else if empty {
			require.Empty(t, extension)
		}
		vote := &cmttypes.Vote{
			Type: cmtproto.PrecommitType, Height: height, Round: ec.Round, BlockID: blockID,
			Timestamp: guardStart.Add(time.Duration(height) * time.Second), ValidatorAddress: validator.consensus.PubKey().Address(),
			ValidatorIndex: int32(i), Extension: extension,
		}
		var err error
		vote.Signature, err = validator.consensus.Sign(cmttypes.VoteSignBytes(guardChainID, vote.ToProto()))
		require.NoError(t, err)
		vote.ExtensionSignature, err = validator.consensus.Sign(cmttypes.VoteExtensionSignBytes(guardChainID, vote.ToProto()))
		require.NoError(t, err)
		ec.ExtendedSignatures = append(ec.ExtendedSignatures, vote.ExtendedCommitSig())
	}
	vals := r.nodes[0].valSet
	require.NoError(t, ec.ValidateBasic())
	require.NoError(t, vals.VerifyCommit(guardChainID, blockID, height, ec.ToCommit()))
	info := cmtstate.BuildExtendedCommitInfo(ec, vals, 1, cmttypes.ABCIParams{VoteExtensionsEnableHeight: vrfReplayEnableHeight})
	for i, proof := range hostile {
		require.Equal(t, cmtproto.BlockIDFlagNil, info.Votes[i].BlockIdFlag)
		info.Votes[i].VoteExtension, info.Votes[i].ExtensionSignature = proof.extension, proof.signature
	}
	return info, cmtstate.BuildLastCommitInfo(&cmttypes.Block{Header: cmttypes.Header{Height: height + 1}, LastCommit: ec.ToCommit()}, vals, 1),
		vrfReplayExpected(betas), len(betas)
}

func (r *vrfReplay) block(t *testing.T, a, b *guardChain, messages ...sanctionMessage) {
	t.Helper()
	height := a.app.LastBlockHeight() + 1
	seqs := map[string]uint64{}
	txs := make([][]byte, 0, len(messages))
	for i, message := range messages {
		account := a.app.AuthKeeper.GetAccount(a.headCtx(), sdk.AccAddress(message.actor.key.PubKey().Address()))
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
	var ec abci.ExtendedCommitInfo
	var lc abci.CommitInfo
	var wantSeed []byte
	var contributors int
	if height > vrfReplayEnableHeight {
		ec, lc, wantSeed, contributors = r.commitInfo(t, height-1)
	}
	at, hash := guardStart.Add(time.Duration(height-1)*time.Second), vrfReplayHash(height)
	var proposals [2]*abci.ResponsePrepareProposal
	for i, chain := range r.nodes {
		resp, err := chain.app.PrepareProposal(&abci.RequestPrepareProposal{
			Height: height, Time: at, LocalLastCommit: ec, Txs: txs, MaxTxBytes: 4_000_000,
			NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		proposals[i] = resp
	}
	require.Equal(t, proposals[0].Txs, proposals[1].Txs, "both proposers must inject identical bytes")
	proposed := proposals[0].Txs
	offset := 0
	if height > vrfReplayEnableHeight {
		offset = 1
		require.Len(t, proposed, len(txs)+1)
		require.True(t, bytes.HasPrefix(proposed[0], vrfInjectPrefix), "production PrepareProposal must inject")
		var injected abci.ExtendedCommitInfo
		require.NoError(t, injected.Unmarshal(proposed[0][len(vrfInjectPrefix):]))
		require.Equal(t, ec, injected, "the signed extensions and vote flags survive injection")
	}
	require.Equal(t, txs, proposed[offset:])
	var results [2]*abci.ResponseFinalizeBlock
	for i, chain := range r.nodes {
		resp, err := chain.app.ProcessProposal(&abci.RequestProcessProposal{
			Height: height, Time: at, Hash: hash, Txs: proposed, ProposedLastCommit: lc,
			NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		require.Equal(t, abci.ResponseProcessProposal_ACCEPT, resp.Status)
		results[i], err = chain.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: height, Time: at, Hash: hash, Txs: proposed, DecidedLastCommit: lc,
			NextValidatorsHash: chain.valSet.Hash(), ProposerAddress: chain.valSet.Proposer.Address,
		})
		require.NoError(t, err)
	}
	sanctionCompareResponses(t, a, b, height, results[0], results[1])
	for _, result := range results {
		require.Len(t, result.TxResults, len(messages)+offset)
		// BaseApp tries the envelope as a transaction after PreBlock consumes it.
		if offset == 1 {
			require.NotZero(t, result.TxResults[0].Code)
		}
		for i, tx := range result.TxResults[offset:] {
			require.Zero(t, tx.Code, "height %d tx %d %T: %s", height, i, messages[i].msg, tx.Log)
		}
	}
	a.commit(t)
	b.commit(t)
	sanctionCompare(t, a, b, height, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
	for _, chain := range r.nodes {
		seed, ok := chain.app.JobsKeeper.GetDecentralizedSeed(chain.headCtx(), height)
		n, countOK := chain.app.JobsKeeper.GetDecentralizedSeedContributors(chain.headCtx(), height)
		power, powerOK := chain.app.JobsKeeper.GetDecentralizedSeedContributorPower(chain.headCtx(), height)
		require.Equal(t, contributors > 0, ok)
		require.Equal(t, ok, countOK)
		require.Equal(t, ok, powerOK)
		require.Equal(t, wantSeed, seed, "height %d mode %s", height, r.mode)
		require.Equal(t, uint64(contributors), n)
		require.Equal(t, uint64(contributors)*10000/uint64(len(r.validators)), power)
		if height >= vrfReplayEnableHeight {
			storedHash, exists := chain.app.JobsKeeper.GetBlockHash(chain.headCtx(), height)
			require.True(t, exists)
			require.Equal(t, hash, storedHash)
		}
	}
	if r.mode != "" {
		t.Logf("height %d mode %s: contributors=%d power_bps=%d seed=%X", height, r.mode,
			contributors, uint64(contributors)*10000/uint64(len(r.validators)), wantSeed)
	}
}

func TestVRFReplayAppHashes(t *testing.T) {
	t.Setenv("DENDRA_VRF_KEY_FILE", "")
	// Four validators replay absent and nil votes in the plain blocks (vrfReplayFlag); one or two keep every
	// vote a Commit and play the four modes below, which leave too little power to freeze a beacon.
	for _, count := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("validators_%d", count), func(t *testing.T) {
			state, vals, validators, actors, byID := vrfReplayGenesis(t, count)
			for repeat := 0; repeat < 8; repeat++ {
				t.Run(fmt.Sprintf("replay_%02d", repeat), func(t *testing.T) {
					a, ka := vrfReplayStart(t, state, vals, validators[0].vrf)
					b, kb := vrfReplayStart(t, state, vals, validators[count-1].vrf)
					defer a.app.Close()
					defer b.app.Close()
					sanctionCompare(t, a, b, 1, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
					r := &vrfReplay{nodes: [2]*guardChain{a, b}, holders: [2]*vrfKeyHolder{ka, kb}, validators: validators, flags: map[string]int{}}
					sanctionScenario(t, a, b, actors, byID, r.block)
					client := actors[20]
					r.block(t, a, b, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: "vrf-deferred", Fee: 1000}})
					for _, mode := range []string{"absent", "invalid", "injected invalid", "all absent"} {
						if count >= 4 {
							break
						}
						r.mode = mode
						r.block(t, a, b)
						for _, chain := range r.nodes {
							beacon, err := chain.app.JobsKeeper.Beacon.Get(chain.headCtx(), "vrf-deferred")
							require.NoError(t, err)
							require.Empty(t, beacon.Seed, "mode %s cannot freeze with missing or half-power seed", mode)
						}
					}
					r.mode = ""
					for height := a.app.LastBlockHeight(); a.app.LastBlockHeight() < height+30; {
						r.block(t, a, b)
						beacon, err := a.app.JobsKeeper.Beacon.Get(a.headCtx(), "vrf-deferred")
						require.NoError(t, err)
						if beacon.Seed != "" {
							break
						}
					}
					for _, chain := range r.nodes {
						beacon, err := chain.app.JobsKeeper.Beacon.Get(chain.headCtx(), "vrf-deferred")
						require.NoError(t, err)
						require.NotEmpty(t, beacon.Seed)
						seed, ok := chain.app.JobsKeeper.GetDecentralizedSeed(chain.headCtx(), chain.app.LastBlockHeight())
						require.True(t, ok)
						require.Equal(t, hex.EncodeToString(seed), beacon.Seed)
						committee, err := jobskeeper.NewQueryServerImpl(chain.app.JobsKeeper).AssignedCommittee(chain.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: "vrf-deferred"})
						require.NoError(t, err)
						require.NotEmpty(t, committee.Members)
					}
					// The reach of the flags: every kind was cast, and block checked the seed, the contributor count
					// and the power share (contributors over all four votes) of each of those blocks.
					if count >= 4 {
						for _, kind := range []string{vrfFlagAbsent, vrfFlagNil, vrfFlagNilExtension} {
							require.NotZero(t, r.flags[kind], "votes cast %s", kind)
						}
					} else {
						require.Empty(t, r.flags)
					}
					t.Logf("compared every block through height %d with %d VRF validator(s), non-commit votes %v", a.app.LastBlockHeight(), count, r.flags)
				})
			}
		})
	}
}
