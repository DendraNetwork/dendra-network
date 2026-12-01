package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// What a seat makes held pay wait for (stake_queue.go::matureUnbonding, R279 b). A vote seizes nothing: no caller
// of held_pay.go::forfeitHeldPay names a juror, so a seat on an unresolved audit, clause (b) of
// obligationFreezeFloor, no longer keeps a held entry; an open work obligation, which can end in a cheating
// conviction, still does. A withdrawal that is not held still waits for clause (b), as before (adversarial review
// of money, A2).

const hsEmission = "emission"

func hsFund(f *fixture, amt uint64) {
	f.bank.mod[hsEmission] = f.bank.mod[hsEmission].Add(sdk.NewCoin("udndr", math.NewIntFromUint64(amt)))
}

func hsBal(f *fixture, a sdk.AccAddress) uint64 { return f.bank.balOf(a).AmountOf("udndr").Uint64() }

// hsSeated pays the judge 1000 udndr of seat pay at day 1, 500 of it held, and seats it on the audit of "jx", a
// job neither paid nor resolved, beside another identity.
func hsSeated(t *testing.T, f *fixture, seed byte) (types.Miner, sdk.AccAddress) {
	t.Helper()
	jcAt(f, 1)
	judge, addr := stakeMiner(t, f, seed, 0)
	other, _ := stakeMiner(t, f, seed+60, 0)
	hsFund(f, 1000)
	require.NoError(t, f.keeper.PayJudgeSeat(f.ctx, hsEmission, judge.MinerId, addr, 1000))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jx", types.Job{JobId: "jx", MinerId: other.MinerId, State: "settled"}))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jx", judge.MinerId+","+other.MinerId))
	h, _ := hpQueue(t, f, judge.MinerId)
	require.Equal(t, uint64(500), h)
	return judge, addr
}

// (1) A judge seated without end is paid its held seat pay at held_pay_seconds (14 days), not before.
func TestHeldSeatPayMaturesWhileSeated(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	judge, addr := hsSeated(t, f, 1)
	base := hsBal(f, addr)
	at(f, 20, jcGenesis+15*jcDay-1)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	h, _ := hpQueue(t, f, judge.MinerId)
	require.Equal(t, uint64(500), h, "not before held_pay_seconds")
	at(f, 21, jcGenesis+15*jcDay)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	h, _ = hpQueue(t, f, judge.MinerId)
	require.Zero(t, h)
	require.Equal(t, uint64(500), hsBal(f, addr)-base, "paid while the seat is still open")
}

// (2) An identity with an open work obligation (clause a: a held fee on a job it is the primary of) keeps its held
// pay until the obligation ends, though it also sits on an audit.
func TestHeldPayWaitsForAWorkObligationOfASeatedMiner(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	m, addr := hsSeated(t, f, 1)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jw", types.Job{JobId: "jw", MinerId: m.MinerId, State: "open+paid+optimistic", Fee: 2}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jw", 1))
	base := hsBal(f, addr)
	at(f, 21, jcGenesis+16*jcDay)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	h, es := hpQueue(t, f, m.MinerId)
	require.Equal(t, uint64(500), h, "the work obligation keeps it")
	require.Len(t, es, 1)
	require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "jw"))
	at(f, 22, es[0].CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, uint64(500), hsBal(f, addr)-base, "paid once the obligation ends, the seat still open")
}

// (3) A miner convicted of cheating while it sits on an audit loses its held pay.
func TestHeldPayOfASeatedMinerIsLostByAConviction(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	m, addr := hsSeated(t, f, 1)
	base := hsBal(f, addr)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, p.SlashLeakBps))
	h, _ := hpQueue(t, f, m.MinerId)
	require.Zero(t, h, "forfeit")
	at(f, 21, jcGenesis+16*jcDay)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, base, hsBal(f, addr), "nothing paid")
}

// (4) A withdrawal that is not held still waits for a seat on an audit of a job frozen at or below its height.
func TestWithdrawalStillWaitsForASeat(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	jcAt(f, 1)
	m, addr := stakeMiner(t, f, 1, 30*dndr)
	other, _ := stakeMiner(t, f, 61, 30*dndr)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jx", types.Job{JobId: "jx", MinerId: other.MinerId, State: "settled"}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "jx", 1))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jx", m.MinerId+","+other.MinerId))
	res, err := keeper.NewMsgServerImpl(f.keeper).UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: dndr})
	require.NoError(t, err)
	base := hsBal(f, addr)
	at(f, 30, res.CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	es, err := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.NoError(t, err)
	require.Len(t, es, 1, "the seat keeps the withdrawal")
	require.False(t, es[0].Held)
	require.Equal(t, base, hsBal(f, addr))
	require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, "jx"))
	at(f, 31, es[0].CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, dndr, hsBal(f, addr)-base, "paid once the seat is gone")
}
