package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Optimistic verification by sampling (params, k=1 settlement, and the Nash guard). Everything
// is dormant by default (verification_mode=0), so the mode-0 tests stay green unmodified, which is the
// non-regression check for the redundant k=3 path.

// The new parameters default to 0 (dormant) and are bounded by Validate.
func TestADR025ParamsDefaultDormant(t *testing.T) {
	p := keeper.RedundantTestParams()
	require.Equal(t, uint64(0), p.VerificationMode, "default = redundant (dormant)")
	require.Equal(t, uint64(0), p.AuditSampleBps, "default = no audit")
	keeper.RequireValidButForTheMode(t, p)

	bad := keeper.RedundantTestParams()
	bad.VerificationMode = 2
	require.Error(t, keeper.ValidateButForTheMode(bad), "verification_mode outside {0,1} rejected")

	bad2 := keeper.RedundantTestParams()
	bad2.AuditSampleBps = 10001
	require.Error(t, keeper.ValidateButForTheMode(bad2), "audit_sample_bps > 10000 rejected")
}

// In optimistic mode, a fee that breaks the Nash inequality is refused at open time; a small fee passes.
// In mode 0 the guard is inert, which the existing OpenJob tests cover.
func TestADR025NashGuardOpenJob(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	// Since epoch 16 the guard reads the own stake of the miners that could be drawn, not min_stake
	// (stake.go::nashCovered): the pool's fillers stake nothing, so one miner at min_stake
	// carries the guard, and the arithmetic below is the one it always was.
	staked := registeredMiner(t, 0x11, 1000)
	require.NoError(t, f.keeper.Miner.Set(f.ctx, staked.MinerId, staked))
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, staked.MinerId, 0))
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)

	p := keeper.RedundantTestParams() // min_stake=1000, slash_leak_bps=8000
	p.VerificationMode = 1
	p.AuditSampleBps = 1000 // 10 %
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))

	// Nash-safe iff  audit*slash*stake > (10000-audit)*10000*fee  =>  8e9 > 9e7*fee  =>  fee < ~89.
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: creator, JobId: "nashHigh", Fee: 100000})
	require.Error(t, err, "fee too high -> refused by the Nash guard")

	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: creator, JobId: "nashOk", Fee: 10})
	require.NoError(t, err, "small fee -> accepted")
}

// In optimistic mode a job settles by paying a single primary miner (k=1) against its lone commit; the
// job is marked paid+optimistic, and a second settlement is rejected by the jobIsPaid replay guard.
func TestADR025OptimisticSettleK1(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)

	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))

	// A single registered miner is therefore the k=1 primary (and the k=3 committee degenerates to it).
	idM1 := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: idM1, Operator: creator, Stake: 1000})
	require.NoError(t, err)

	// Small fee (passes the Nash guard). delay=0 freezes the seed at open time, so an immediate commit is valid.
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: creator, JobId: "jobO", Fee: 30})
	require.NoError(t, err)

	// The primary anchors a commit (a valid integer vector).
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: "jobO__" + idM1, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
	require.NoError(t, err)

	// Optimistic k=1 settlement: pay the primary, mark the job.
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: creator, JobId: "jobO"})
	require.NoError(t, err, "optimistic k=1 settlement accepted")

	job, err := f.keeper.Job.Get(f.ctx, "jobO")
	require.NoError(t, err)
	require.Contains(t, job.State, "optimistic", "job marked optimistic")
	require.Contains(t, job.State, "paid", "job marked paid (replay guard)")
	require.Equal(t, idM1, job.MinerId, "primary recorded on the job")

	// Soft burn applied from escrow (fee=30, fee_burn_bps=500 -> 1 udndr burned).
	require.False(t, f.bank.burned.IsZero(), "soft burn applied at optimistic settlement")

	// Replay guard: a second settlement is refused.
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: creator, JobId: "jobO"})
	require.Error(t, err, "double settlement rejected")
}

// Optimistic settlement takes the protocol cut (split between validators, team and treasury) and credits
// `Demand = treasury+team` when the client differs from the operator. Without that credit the emission
// subsidy never rewarded inference work and the 85/15 tokenomics was inconsistent. The anti-self-dealing
// rule is preserved. Slashing an audited primary reverses this Demand, which the anti-evasion tests cover.
func TestADR025OptimisticCutAndDemand(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	client, err := f.addressCodec.BytesToString([]byte("clientAAAA__________________"))
	require.NoError(t, err)

	p := keeper.RedundantTestParams() // protocol_fee_bps=1500, validator=5000, team=2000, fee_burn_bps=500
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))

	idM1 := deriveIDFor(t, f, op)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, Operator: op, MinerId: idM1, Stake: 1000})
	require.NoError(t, err)

	// Client distinct from the operator (anti-self-dealing); fee=80 passes the Nash guard (fee < ~89).
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "jCD", Fee: 80})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: "jCD__" + idM1, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: "jCD"})
	require.NoError(t, err)

	// fee=80: burn=4, cut=12 (validators=6, team=2, treasury=4), minerNet=64; Demand=treasury+team=6.
	// At settlement nothing is credited and nothing is paid out. The right and the
	// three shares are retained for this job until finality (paid by releaseHeld, see epoch14_test.go).
	m, err := f.keeper.Miner.Get(f.ctx, idM1)
	require.NoError(t, err)
	require.Equal(t, uint64(0), m.Demand, "Demand is not credited at settlement any more: the right is born at finality")
	dem, err := f.keeper.HeldDemand.Get(f.ctx, "jCD")
	require.NoError(t, err)
	require.Equal(t, uint64(6), dem, "the pending right is treasury+team (client != operator)")

	for _, s := range []struct {
		name string
		got  func() (uint64, error)
		want uint64
	}{
		{"validators", func() (uint64, error) { return f.keeper.HeldValidatorShare.Get(f.ctx, "jCD") }, 6},
		{"team", func() (uint64, error) { return f.keeper.HeldTeamShare.Get(f.ctx, "jCD") }, 2},
		{"treasury", func() (uint64, error) { return f.keeper.HeldTreasuryShare.Get(f.ctx, "jCD") }, 4},
	} {
		v, gErr := s.got()
		require.NoError(t, gErr, "cut -> %s retained for the job", s.name)
		require.Equal(t, s.want, v, "cut -> %s", s.name)
	}
	var pools types.Pools
	if pl, pErr := f.keeper.Pools.Get(f.ctx); pErr == nil {
		pools = pl
	}
	require.Equal(t, uint64(0), pools.Validators+pools.Team+pools.Treasury, "no counter is credited before finality")
}
