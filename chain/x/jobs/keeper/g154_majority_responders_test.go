package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// g154FourSeats sets the work committee to four seats, so that an exact half of equal commits can exist.
func g154FourSeats(t *testing.T, f *fixture) {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.WorkCommitteeSize = 4
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
}

// The raw settlement (mode 0) wants a strict majority of equal commits, and an exact half is not one
// (msg_server_payout.go::msgServer.Payout, msg_server_settle_pay.go::msgServer.SettlePay: `best*2 <= len`).
// Four seats, two equal commits against two other equal ones: both handlers refuse and nothing moves. The twin,
// three equal commits out of four, pays the three and not the fourth, which proves the four seats are assigned.
func TestG154RawSettlementRefusesAnExactHalf(t *testing.T) {
	half := map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "7,8,9", "md": "7,8,9"}
	three := map[string]string{"ma": "1,2,3", "mb": "1,2,3", "mc": "1,2,3", "md": "7,8,9"}

	t.Run("Payout refuses two against two", func(t *testing.T) {
		f := initFixture(t)
		g154FourSeats(t, f)
		srv := keeper.NewMsgServerImpl(f.keeper)
		client, ops := ssSetup(t, f, "jHalf", half, 10000)
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "anyone"), JobId: "jHalf"})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "no strict majority")
		for id, op := range ops {
			require.Zero(t, ssBal(t, f, op), "member %s is paid nothing", id)
		}
		require.Zero(t, ssBal(t, f, client))
		require.Equal(t, "10000udndr", f.bank.mod[types.ModuleName].String(), "the escrow stays whole")
		job, gErr := f.keeper.Job.Get(f.ctx, "jHalf")
		require.NoError(t, gErr)
		require.NotContains(t, job.State, "paid")
	})

	t.Run("Payout pays three out of four", func(t *testing.T) {
		f := initFixture(t)
		g154FourSeats(t, f)
		srv := keeper.NewMsgServerImpl(f.keeper)
		_, ops := ssSetup(t, f, "jThree", three, 10000)
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "anyone"), JobId: "jThree"})
		require.NoError(t, err)
		paid := ssBal(t, f, ops["ma"])
		require.Positive(t, paid)
		require.Equal(t, paid, ssBal(t, f, ops["mb"]))
		require.Equal(t, paid, ssBal(t, f, ops["mc"]))
		require.Zero(t, ssBal(t, f, ops["md"]))
	})

	settle := func(t *testing.T, jobID string, commits map[string]string) (*fixture, string, map[string]string, error) {
		f := initFixture(t)
		g154FourSeats(t, f)
		srv := keeper.NewMsgServerImpl(f.keeper)
		client, ops := ssSetup(t, f, jobID, commits, 0)
		cbz, err := f.addressCodec.StringToBytes(client)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(cbz), sdk.NewCoins(sdk.NewInt64Coin("udndr", 900)))
		_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: jobID, Amount: 900})
		return f, client, ops, err
	}

	t.Run("SettlePay refuses two against two", func(t *testing.T) {
		f, client, ops, err := settle(t, "jHalfSP", half)
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "no strict majority")
		for id, op := range ops {
			require.Zero(t, ssBal(t, f, op), "member %s is paid nothing", id)
		}
		require.Equal(t, uint64(900), ssBal(t, f, client), "the client keeps its money")
		job, gErr := f.keeper.Job.Get(f.ctx, "jHalfSP")
		require.NoError(t, gErr)
		require.NotContains(t, job.State, "settled")
	})

	t.Run("SettlePay pays three out of four", func(t *testing.T) {
		f, client, ops, err := settle(t, "jThreeSP", three)
		require.NoError(t, err)
		paid := ssBal(t, f, ops["ma"])
		require.Positive(t, paid)
		require.Equal(t, paid, ssBal(t, f, ops["mb"]))
		require.Equal(t, paid, ssBal(t, f, ops["mc"]))
		require.Zero(t, ssBal(t, f, ops["md"]))
		require.Less(t, ssBal(t, f, client), uint64(900), "the client paid")
	})
}

// The `responders` of a redo jury (the `redo_participation` event, audit_sampling.go::Keeper.resolveDisputedAudit)
// are its anchored members that answered: on a sealed jury, the reveals under the anchor key whose seat the anchor
// holds (redo_committee.go::Keeper.countRedoResponders). The messages cannot write a reveal for a miner the anchor
// does not hold: msg_server_verdict.go::msgServer.SealVerdict refuses it ("this miner holds no seat on this jury",
// through judge.go::Keeper.anchoredOn) and msg_server_verdict.go::msgServer.RevealVerdict wants the seat's seal. A
// genesis does not check the anchor (types/genesis_verdicts.go::GenesisState.validateSealedJuries,
// keeper/genesis.go::Keeper.InitGenesis): the outsider's seal and reveal below pass Validate and are imported, and
// they are not counted. The member's reveal is.
func TestG154SealedRedoRespondersAreAnchoredMembers(t *testing.T) {
	jury := "jR__redo"
	seal := strings.Repeat("ab", 32)
	gs := types.GenesisState{
		Params:         types.DefaultParams(),
		AuditCommittee: []types.StringEntry{{Key: jury, Value: "mA,mB"}},
		VerdictRounds:  []types.VerdictRoundEntry{{JuryKey: jury, Round: 1, CommitBlocksRemaining: 5, RevealBlocksRemaining: 10}},
		VerdictSeals: []types.VerdictSeal{
			{JuryKey: jury, MinerId: "mA", Round: 1, Seal: seal, ChainId: "c"},
			{JuryKey: jury, MinerId: "mX", Round: 1, Seal: seal, ChainId: "c"},
		},
		VerdictReveals: []types.VerdictReveal{
			{JuryKey: jury, MinerId: "mA", Round: 1, Vote: vVal},
			{JuryKey: jury, MinerId: "mX", Round: 1, Vote: vVal},
		},
	}
	require.NoError(t, gs.Validate(), "premise: the outsider's seal and reveal pass the genesis rules")
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, gs))
	has, err := f.keeper.VerdictReveals.Has(f.ctx, collections.Join(jury, "mX"))
	require.NoError(t, err)
	require.True(t, has, "premise: the outsider's reveal is in the store, under the anchor key")

	responders, seats, ok := f.keeper.RedoRespondersForTest(f.ctx, "jR")
	require.True(t, ok, "premise: the job has a redo anchor")
	require.Equal(t, 2, seats)
	require.Equal(t, 1, responders, "mA answered; mX holds no seat and is not counted")
}
