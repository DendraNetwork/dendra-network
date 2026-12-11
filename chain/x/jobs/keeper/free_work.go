package keeper

import (
	"context"
	"errors"
	"sort"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// FreeWork decides whether a transaction carrying no fee is a miner's work, exempt from fees within a
// quota (R153). The project's ante handler calls it from its fee checker (`app/ante.go`), before the
// signatures are verified: an exemption it grants is written in the ante's store branch, which the base
// app drops when a later ante step (a forged signature) fails, so a forged transaction consumes nothing.
//
// A transaction is exempt when every condition holds:
//  1. it has exactly one signer, and its gas limit is at most `free_tx_max_gas`;
//  2. every message is a work message of a miner that signer operates (`freeWorkMiner`): registering a
//     miner, declaring its models or its judge, a commit (answers, verdicts, markers), a presence proof,
//     and the seal and reveal of a sealed jury's verdict (the only way a seat votes once its jury is
//     sealed, as every jury of the mainnet genesis is). Any other type, and any wrapped message, pays.
//     A registration pays when its signer is not its creator, its miner id is not the one derived from
//     that signer, the miner exists, its stake is below the stake CreateMiner asks (stake.go::registrationStake)
//     or not spendable, its encryption key is missing or malformed, or the registration cap has no room for
//     it (registration_cap.go::registrationHasRoom). It pays too unless it is the only message of its
//     transaction and that transaction is the signer's first (signerFresh: account sequence 0, an ordered
//     transaction): during the welcome its stake is 0, and a registration that fails in its handler (a second
//     copy in the same transaction, a window filled by an earlier transaction of the block) would otherwise
//     consume the quota for nothing at every block. The exemption does not repeat the handler's other checks
//     (operator, payout address, VRF key), and it does not check that a commit, seal or reveal names a
//     live job or a seat: such a message is exempt, fails in its handler and keeps the quota it consumed,
//     within the per-miner and per-block caps. A judge declaration pays too when the miner carries missed draws:
//     the declaration resets them (judge.go::declareJudge), and free it would let a judge that never votes wipe its
//     count for nothing, but for one per emission epoch under the judge rules (judge_rules.go::freeRedeclaration);
//  3. the per-miner and per-block quotas of this height are not exceeded.
//
// The caller checks that the fee is zero: a transaction that pays never consumes the quota. Beyond the
// quota the transaction is not refused here; it takes the normal fee path. Any of the three parameters at
// 0 turns the exemption off. A store that cannot answer returns an error: it grants nothing. signerFresh
// says that the signer's account exists with sequence 0 and that the transaction is ordered, read by the
// ante before it increments the sequence (app/ante.go::freeWorkFeeChecker); false makes a registration pay.
func (k Keeper) FreeWork(ctx context.Context, msgs []sdk.Msg, signers [][]byte, signerFresh bool, gas uint64) (bool, error) {
	if len(msgs) == 0 || len(signers) != 1 {
		return false, nil
	}
	for _, msg := range msgs {
		if _, ok := msg.(*types.MsgCreateMiner); ok && (len(msgs) != 1 || !signerFresh) {
			return false, nil
		}
	}
	// Params not stored yet read as the zero value, the exemption off: at InitChain the validators'
	// gentxs pass through the ante before x/jobs loads its genesis.
	p, err := k.Params.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if p.FreeMsgsPerMinerPerBlock == 0 || p.FreeMsgsPerBlock == 0 || p.FreeTxMaxGas == 0 || gas > p.FreeTxMaxGas {
		return false, nil
	}
	signer, err := k.addressCodec.BytesToString(signers[0])
	if err != nil {
		return false, nil
	}
	perMiner := map[string]uint64{}
	for _, msg := range msgs {
		minerId, ok, err := k.freeWorkMiner(ctx, p, msg, signer, signers[0])
		if err != nil || !ok {
			return false, err
		}
		perMiner[minerId]++
	}
	h := quotaHeight(sdk.UnwrapSDKContext(ctx))
	n := uint64(len(msgs))
	block, err := k.freeUseBlockAt(ctx, h)
	if err != nil {
		return false, err
	}
	if block+n > p.FreeMsgsPerBlock {
		return false, nil
	}
	// The miners are read in sorted order, never in map order. The loop returns at the first miner over
	// its quota, so the order decides how many store reads happen, and the gas of the transaction with
	// them: in a block that gas is hashed into the results (cometbft abci/types::DeterministicExecTxResult),
	// and map order would let two validators disagree on it (free_work_determinism_test.go).
	ids := make([]string, 0, len(perMiner))
	for id := range perMiner {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	used := make(map[string]uint64, len(ids))
	for _, id := range ids {
		u, err := k.freeUseAt(ctx, id, h)
		if err != nil {
			return false, err
		}
		if u+perMiner[id] > p.FreeMsgsPerMinerPerBlock {
			return false, nil
		}
		used[id] = u + perMiner[id]
	}
	for _, id := range ids {
		if err := k.FreeUse.Set(ctx, id, types.FreeUse{Height: h, Count: used[id]}); err != nil {
			return false, err
		}
	}
	if err := k.FreeUseBlock.Set(ctx, types.FreeUse{Height: h, Count: block + n}); err != nil {
		return false, err
	}
	return true, nil
}

// quotaHeight is the block whose quota a transaction consumes. In a block (finalize, and the proposal
// checks) it is the block's own height. In CheckTx and ReCheckTx the base app runs on the header of the
// block last committed (baseapp/abci.go, Commit), while the transaction lands in the next block at the
// earliest: counting it at the committed height would charge the next block's message of a miner whose
// work was just executed, so it counts at the next one. The flag read is IsCheckTx, true in CheckTx and
// ReCheckTx only: ExecMode is not, since Context.WithIsCheckTx(false) sets it to ExecModeCheck and the
// InitChain context keeps that value.
func quotaHeight(ctx sdk.Context) uint64 {
	h := uint64(ctx.BlockHeight())
	if ctx.IsCheckTx() {
		return h + 1
	}
	return h
}

// freeWorkMiner returns the miner a work message acts for, when the signer may act for it.
func (k Keeper) freeWorkMiner(ctx context.Context, p types.Params, msg sdk.Msg, signer string, signerBz []byte) (string, bool, error) {
	operated := func(creator, minerId string) (string, bool, error) {
		if creator != signer {
			return "", false, nil
		}
		m, err := k.Miner.Get(ctx, minerId)
		if err != nil {
			if errors.Is(err, collections.ErrNotFound) {
				return "", false, nil
			}
			return "", false, err
		}
		return minerId, m.Operator == signer, nil
	}
	switch m := msg.(type) {
	case *types.MsgCreateCommit:
		parsed, ok := types.ParseCommitKey(m.JobId)
		if !ok {
			return "", false, nil
		}
		return operated(m.Creator, parsed.MinerId)
	case *types.MsgProveAvailability:
		return operated(m.Creator, m.MinerId)
	case *types.MsgSetServedModels:
		return operated(m.Creator, m.MinerId)
	case *types.MsgDeclareJudge:
		// A declaration that finds missed draws pays, but for the bounded way back of the judge rules
		// (declarationPays).
		if pays, err := k.declarationPays(ctx, p, m); err != nil || pays {
			return "", false, err
		}
		return operated(m.Creator, m.MinerId)
	case *types.MsgSealVerdict:
		return operated(m.Creator, m.MinerId)
	case *types.MsgRevealVerdict:
		return operated(m.Creator, m.MinerId)
	case *types.MsgCreateMiner:
		// The miner does not exist yet: the registration is exempt only when it can succeed, so a
		// second attempt without funds fails here and costs nobody anything. CreateMiner refuses a
		// registration without a well-formed encryption key (types.ValidEncPubkey), so such a registration pays.
		if m.Creator != signer || !types.ValidEncPubkey(m.EncPubkey) {
			return "", false, nil
		}
		want, err := types.DeriveMinerID(signerBz)
		// Free at the stake CreateMiner asks at this block time (stake.go::registrationStake, R273 e): 0 during
		// the welcome of the launch schedule, which a newcomer with 0 DNDR and a fresh key can register at.
		now := blockUnix(ctx)
		if err != nil || m.MinerId != want || m.Stake < registrationStake(p, now) {
			return "", false, nil
		}
		if has, err := k.Miner.Has(ctx, m.MinerId); err != nil || has {
			return "", false, err
		}
		if room, err := k.registrationHasRoom(ctx, p, m.Creator, m.Stake, now); err != nil || !room {
			return "", false, err
		}
		if k.bankKeeper.SpendableCoins(ctx, sdk.AccAddress(signerBz)).AmountOf("udndr").LT(math.NewIntFromUint64(m.Stake)) {
			return "", false, nil
		}
		return m.MinerId, true, nil
	}
	return "", false, nil
}

// declarationPays says whether the judge declaration `m` pays the ordinary fee: when its miner carries missed
// draws, which the declaration resets (judge.go::declareJudge), unless the judge rules make it the free way back
// of a judge the draws skip (judge_rules.go::freeRedeclaration). The count is read first and alone, as on epoch 16,
// so that with the rules off the declaration reads what it read then. A count that cannot be read is an error.
func (k Keeper) declarationPays(ctx context.Context, p types.Params, m *types.MsgDeclareJudge) (bool, error) {
	missed, err := k.MinerMissedDraws.Get(ctx, m.MinerId)
	if errors.Is(err, collections.ErrNotFound) {
		return false, nil
	}
	if err != nil || missed == 0 {
		return false, err
	}
	free, err := k.freeRedeclaration(ctx, p, m)
	return !free, err
}

func (k Keeper) freeUseAt(ctx context.Context, minerId string, h uint64) (uint64, error) {
	u, err := k.FreeUse.Get(ctx, minerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if u.Height != h {
		return 0, nil
	}
	return u.Count, nil
}

func (k Keeper) freeUseBlockAt(ctx context.Context, h uint64) (uint64, error) {
	u, err := k.FreeUseBlock.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if u.Height != h {
		return 0, nil
	}
	return u.Count, nil
}
