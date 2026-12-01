package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The owner/operator split as the chain currently applies it; this is a test only, with no consensus
// change.
//
// A miner record carries two addresses. The creator signs `create-miner`: the identifier is derived from
// it, the bond is taken from it, it alone may update or delete the miner, and the bond goes back to it
// on exit and on eviction. The operator is named by the creator: it signs the commits, the availability
// proofs, the subsidy claims and the key rotations, and the chain pays it.
//
// The miner kit's owner mode (`deploy/join.sh --owner`, `DENDRA_MINER_OWNER`) is built on this split: a
// cold key that never touches the mining machine registers the miner and holds the bond, and the
// machine's own key operates it. This file pins the property that mode relies on, in both directions:
// what the hot key can do, and what it cannot.
//
// Income goes to `payee.go::PayeeOf`: the payout address the creator declared, else the operator. This
// file registers no payout address, so the operator is paid here, and a stolen hot key collects the
// revenue of a miner whose creator declared none. With a payout address declared, every crediting site
// pays it instead (payee_sites_test.go), and only the creator may change it.

func ownerSplitAddrs(t *testing.T, f *fixture) (cold, hot string) {
	t.Helper()
	cold, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("owner_split_cold_key")))
	require.NoError(t, err)
	hot, err = f.addressCodec.BytesToString(sdk.AccAddress([]byte("owner_split_hot_key_")))
	require.NoError(t, err)
	return cold, hot
}

func ownerSplitBalance(t *testing.T, f *fixture, addr string) sdk.Coins {
	t.Helper()
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	return f.bank.SpendableCoins(f.ctx, sdk.AccAddress(bz))
}

// ownerSplitRegister funds the cold key, leaves the hot key empty (so a bond taken from it would fail
// loudly instead of passing on the mock bank's "rich by default" accounts), and registers the miner the
// way the kit's owner mode does: signed by the cold key, operator = the hot key.
func ownerSplitRegister(t *testing.T, f *fixture, srv types.MsgServer, cold, hot string, stake uint64) string {
	t.Helper()
	coldBz, err := f.addressCodec.StringToBytes(cold)
	require.NoError(t, err)
	hotBz, err := f.addressCodec.StringToBytes(hot)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(coldBz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000))))
	f.bank.setBalance(sdk.AccAddress(hotBz), sdk.NewCoins())

	id := deriveIDFor(t, f, cold)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: cold, MinerId: id, Operator: hot, Stake: stake})
	require.NoError(t, err, "a cold key registers a miner operated by another address")
	return id
}

func TestOwnerHoldsBondOperatorSigns(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := keeper.RedundantTestParams()
	p.AvailEpochBlocks = 10 // availability armed, so the handler reaches its operator check
	p.WorkGateBps = 5000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	cold, hot := ownerSplitAddrs(t, f)
	const stake = uint64(1_000_000)
	id := ownerSplitRegister(t, f, srv, cold, hot, stake)

	// The identity and the bond belong to the cold key.
	rec, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, cold, rec.Creator)
	require.Equal(t, hot, rec.Operator)
	require.NotEqual(t, deriveIDFor(t, f, hot), id, "the identifier is derived from the owner, never from the operator")
	require.Equal(t, sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000-int64(stake)))).String(),
		ownerSplitBalance(t, f, cold).String(), "the bond is taken from the cold key")
	require.True(t, ownerSplitBalance(t, f, hot).IsZero(), "nothing is taken from the hot key")

	// What the hot key can do: everything the miner does while it runs.
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: hot, JobId: "e7__reveals__" + id, ResultCommit: "r", Kind: "revealmark"})
	require.NoError(t, err, "the operator anchors the miner's commits")
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: cold, JobId: "e8__reveals__" + id, ResultCommit: "r", Kind: "revealmark"})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the cold key does not operate the miner")

	_, err = srv.ProveAvailability(f.ctx, &types.MsgProveAvailability{Creator: hot, MinerId: id, Challenge: "c"})
	require.Error(t, err)
	require.NotErrorIs(t, err, sdkerrors.ErrUnauthorized, "the operator passes the availability proof's authorisation (it fails later, on the absent challenge)")
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	_, err = srv.ProveAvailability(f.ctx, &types.MsgProveAvailability{Creator: cold, MinerId: id, Challenge: "c"})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	_, err = srv.RotateMinerKeys(f.ctx, &types.MsgRotateMinerKeys{Creator: hot, MinerId: id, NewVrfPubkey: strings.Repeat("ef", 32)})
	require.NoError(t, err, "the operator rotates the miner's keys -- a stolen hot key can too")
	_, err = srv.RotateMinerKeys(f.ctx, &types.MsgRotateMinerKeys{Creator: cold, MinerId: id})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	// No payout address declared: the subsidy is paid to the operator. See the header.
	rec, err = f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	rec.Demand = 1000
	require.NoError(t, f.keeper.Miner.Set(f.ctx, id, rec))
	_, err = srv.ClaimSubsidy(f.ctx, &types.MsgClaimSubsidy{Creator: cold, MinerId: id})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the cold key cannot claim")
	_, err = srv.ClaimSubsidy(f.ctx, &types.MsgClaimSubsidy{Creator: hot, MinerId: id})
	require.NoError(t, err)
	require.Equal(t, uint64(1000*5000/10000), f.emission.paid[hot], "the subsidy is credited to the operator")
	require.Zero(t, f.emission.paid[cold], "nothing reaches the owner: the split protects the capital, not the income")

	// What the hot key cannot do: touch the bond or the record.
	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: hot, MinerId: id, Operator: hot, Region: "us"})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the operator cannot update the miner")
	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: hot, MinerId: id})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the operator cannot delete the miner, so it cannot withdraw the bond")
	rec, err = f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, stake, rec.Stake)
	require.True(t, ownerSplitBalance(t, f, hot).IsZero())

	// The cold key takes it back: delete-miner refunds the bond to the creator, through the queue.
	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: cold, MinerId: id})
	require.NoError(t, err)
	matureQueue(t, f)
	_, err = f.keeper.Miner.Get(f.ctx, id)
	require.Error(t, err, "the miner is gone")
	require.Equal(t, sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000))).String(),
		ownerSplitBalance(t, f, cold).String(), "the whole bond is back on the cold key")
	require.True(t, ownerSplitBalance(t, f, hot).IsZero(), "and none of it on the hot key")
}

// Eviction returns the bond to the owner too. An owner whose mining machine dies (and with it the hot
// key) does not lose the bond: the inactive miner is evicted and the bond goes to the creator
// (`miner_vitality.go::pruneInactiveMiners`).
func TestOwnerGetsTheBondBackOnEviction(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	require.NoError(t, f.keeper.Params.Set(f.ctx, keeper.RedundantTestParams()))
	cold, hot := ownerSplitAddrs(t, f)
	id := ownerSplitRegister(t, f, srv, cold, hot, 1_000_000)

	require.NoError(t, f.keeper.EndBlock(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(vitH)))

	_, err := f.keeper.Miner.Get(f.ctx, id)
	require.Error(t, err, "a miner inert beyond the prune window is evicted")
	matureQueue(t, f) // the bond waits in the unbonding queue first
	require.Equal(t, sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10_000_000))).String(),
		ownerSplitBalance(t, f, cold).String(), "the bond goes back to the owner")
	require.True(t, ownerSplitBalance(t, f, hot).IsZero(), "never to the operator")
}

// A region-only update keeps the operator able to commit. Supplying the same
// operator explicitly also preserves its authority.
func TestOwnerUpdateWithoutOperatorKeepsMinerActive(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	require.NoError(t, f.keeper.Params.Set(f.ctx, keeper.RedundantTestParams()))
	cold, hot := ownerSplitAddrs(t, f)
	id := ownerSplitRegister(t, f, srv, cold, hot, 1_000_000)

	_, err := srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: cold, MinerId: id, Region: "us"})
	require.NoError(t, err)
	rec, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, hot, rec.Operator, "an omitted operator keeps the current key")
	require.Equal(t, "us", rec.Region)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: hot, JobId: "e7__reveals__" + id, ResultCommit: "r", Kind: "revealmark"})
	require.NoError(t, err, "the retained operator can still commit")

	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: cold, MinerId: id, Operator: hot, Region: "us"})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: hot, JobId: "e8__reveals__" + id, ResultCommit: "r", Kind: "revealmark"})
	require.NoError(t, err, "the explicitly supplied operator can still commit")
}
