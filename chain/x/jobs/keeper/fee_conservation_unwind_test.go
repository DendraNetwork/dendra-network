package keeper_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Conservation of a job's fee on the two unwinds a deferred audit reaches (R114, G9): the two terminal
// paths app/fee_conservation_test.go::TestFeeConservationOnEveryTerminalPath cannot drive, since its
// harness injects a decentralized seed at every block and registers twenty judges.
//
// Here the job is opened, committed and settled by the shipped handlers, its primary is the only miner
// (armed unwind and full hold let OpenJob accept it,
// epoch14_test.go::TestEpoch14_OneMinerOpensAJobWhenUnwindAndFullHoldAreArmed), and the EndBlocker
// defers the audit, under `committee_seed_source = 1`:
//   - a decentralized seed at every block: the lottery selects the job and the jury is under the floor
//     (audit_jury_floor.go::deferAuditForSmallJury);
//   - the seed present up to the settlement, which the reveal needs, then lost: no draw happens
//     (audit_sampling.go::runOptimisticAudit, the seed branch).
//
// Both end in audit_unwind.go::unwindStrandedRetention once the retention is `audit_unwind_blocks` old,
// which must hand the whole fee back to the client, judges' share, cut and burn included. The bench
// ahead of this one (epoch14_test.go, adr059_gate_d8_unwind_test.go) seeds the retention by hand; this
// one lets settleOptimistic write it, so a share the settlement retains and the unwind forgets is seen.
//
// The mock bank (keeper_test.go::mockBankKeeper) holds every balance measured: each account the paths
// can reach is set explicitly, because an account it has never seen reads as rich and would hide a
// transfer, and an account that appears during the run fails the bench.

const fkUnwindBlocks = 200

// fkEncPubkey is a well-formed 32-byte key in hex, the form msg_server_miner.go::CreateMiner accepts.
var fkEncPubkey = strings.Repeat("ab", 32)

type fkLedger struct {
	bal       map[string]int64 // accounts the mock bank holds
	mod       map[string]int64 // module accounts, by name
	burned    int64
	pools     types.Pools
	stake     int64 // bonded stake plus the unbonding queue
	judgeFees int64
	dues      int64
	surplus   int64 // jobs module balance minus every liability it carries
}

func fkSnapshot(t *testing.T, f *fixture) fkLedger {
	t.Helper()
	l := fkLedger{bal: map[string]int64{}, mod: map[string]int64{}}
	for a, c := range f.bank.bal {
		l.bal[a] = c.AmountOf("udndr").Int64()
	}
	for m, c := range f.bank.mod {
		l.mod[m] = c.AmountOf("udndr").Int64()
	}
	l.burned = f.bank.burned.AmountOf("udndr").Int64()
	pools, err := f.keeper.Pools.Get(f.ctx)
	if !errors.Is(err, collections.ErrNotFound) {
		require.NoError(t, err)
	}
	l.pools = pools
	require.NoError(t, f.keeper.Miner.Walk(f.ctx, nil, func(_ string, m types.Miner) (bool, error) {
		l.stake += int64(m.Stake)
		return false, nil
	}))
	require.NoError(t, f.keeper.UnbondingQueue.Walk(f.ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		l.stake += int64(e.Amount)
		return false, nil
	}))
	require.NoError(t, f.keeper.UnwoundHonestDue.Walk(f.ctx, nil, func(_ string, n uint64) (bool, error) {
		l.dues += int64(n)
		return false, nil
	}))
	l.judgeFees = int64(f.emission.judgeFees)
	// accounting_invariant_test.go::jobsSurplus, which counts every retained share, the judges' one
	// included (jobs_surplus_judge_share_test.go::TestJobsSurplusCountsTheJudgesShare).
	surplus, err := jobsSurplus(f.ctx, f.keeper, f.bank.mod[types.ModuleName].AmountOf("udndr"))
	require.NoError(t, err)
	l.surplus = surplus.Int64()
	return l
}

// fkAccount returns a fresh account whose balance the mock bank holds explicitly.
func fkAccount(t *testing.T, f *fixture, name string, udndr uint64) string {
	t.Helper()
	addr := ssAddr20(t, f, name)
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(udndr))))
	return addr
}

func TestFeeConservationOnDeferredAuditUnwinds(t *testing.T) {
	for _, row := range []struct {
		name string
		// seedLost stops the seed injection after the settlement block: the audit then finds no
		// decentralized seed. Otherwise every block carries one, as the app PreBlocker writes it.
		seedLost bool
		// selected is whether the audit attempts drew the job: it tells which deferral the row took.
		selected bool
	}{
		{name: "optimistic/jury_floor_deferAuditForSmallJury_unwindStrandedRetention", seedLost: false, selected: true},
		{name: "optimistic/seed_missing_runOptimisticAudit_unwindStrandedRetention", seedLost: true, selected: false},
	} {
		t.Run(row.name, func(t *testing.T) {
			const fee, stake = uint64(10007), uint64(1000)
			const jobID = "fkJob"
			const openHeight = int64(2)
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)

			p := keeper.RedundantTestParams()
			p.VerificationMode = 1
			p.HoldBps = 10000
			p.AuditSampleBps = 10000
			p.JudgeShareBps = 800
			p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
			p.CommitteeRevealDelay, p.DisputeWindow, p.DisputeBond = 1, 2, stake
			p.AuditResolveTimeout, p.AuditUnwindBlocks, p.JobExpiryBlocks = 5, fkUnwindBlocks, 100
			p.CommitteeSeedSource = 1
			keeper.RequireValidButForTheMode(t, p, "premise: the configuration validates")
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))

			client := fkAccount(t, f, "fk-client", fee)
			operator := fkAccount(t, f, "fk-operator", stake)
			payee := fkAccount(t, f, "fk-payee", 0)
			for _, m := range []string{types.ModuleName, authtypes.FeeCollectorName, "emission"} {
				f.bank.mod[m] = sdk.NewCoins()
			}
			minerID := deriveIDFor(t, f, operator)
			_, err := srv.CreateMiner(s5At(f, 1), &types.MsgCreateMiner{EncPubkey: fkEncPubkey, Creator: operator, MinerId: minerID, Operator: operator, Stake: stake})
			require.NoError(t, err)
			// Paid at a payee of its own, so that a payment to the miner cannot hide in another balance.
			s5SetPayee(t, f, minerID, payee)

			// Mode 1 requires a deferred reveal (params.go::Validate): the committee is revealed by the
			// EndBlocker `committee_reveal_delay` blocks after the open, and the primary commits in the next.
			settleHeight := openHeight + int64(p.CommitteeRevealDelay) + 1
			// endBlock closes block h the way the app does: the PreBlocker records a decentralized seed
			// (decentralized_seed.go::SetDecentralizedSeed and its two twins), then the EndBlocker runs.
			endBlock := func(h int64) {
				ctx := s5At(f, h)
				if !row.seedLost || h <= settleHeight {
					seed := sha256.Sum256([]byte(fmt.Sprintf("fk seed %d", h)))
					require.NoError(t, f.keeper.SetDecentralizedSeed(ctx, h, seed[:]))
					require.NoError(t, f.keeper.SetDecentralizedSeedContributors(ctx, h, 1))
					require.NoError(t, f.keeper.SetDecentralizedSeedContributorPower(ctx, h, 10000))
				}
				require.NoError(t, f.keeper.EndBlock(ctx))
			}

			before := fkSnapshot(t, f)
			_, err = srv.OpenJob(s5At(f, openHeight), &types.MsgOpenJob{Creator: client, JobId: jobID, Fee: fee})
			require.NoError(t, err)
			for h := openHeight; h < settleHeight; h++ {
				endBlock(h)
			}
			ctx := s5At(f, settleHeight)
			_, err = srv.CreateCommit(ctx, &types.MsgCreateCommit{Creator: operator, JobId: jobID + "__" + minerID, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: testAnswerHash})
			require.NoError(t, err)
			_, err = srv.SettleSemantic(ctx, &types.MsgSettleSemantic{Creator: client, JobId: jobID})
			require.NoError(t, err)
			require.Equal(t, fee, f.keeper.RetainedTotalForTest(f.ctx, jobID),
				"premise: the whole fee is retained (miner, burn, cut and judges), so the unwind owes all of it")
			judgeShare, err := f.keeper.HeldJudgeShare.Get(f.ctx, jobID)
			require.NoError(t, err)
			require.Equal(t, fee*800/10000, judgeShare, "premise: the judges' share is among the retained parts")

			state := func() string {
				job, jErr := f.keeper.Job.Get(f.ctx, jobID)
				require.NoError(t, jErr)
				return job.State
			}
			deferrals := 0
			for h := settleHeight; !strings.Contains(state(), "+resolved+unwound"); h++ {
				require.Less(t, h, settleHeight+4*fkUnwindBlocks, "the retention was never unwound (state %q)", state())
				due := e14PendingAuditOf(t, f, jobID)
				endBlock(h)
				if len(due) != 1 || due[0] > h || strings.Contains(state(), "+resolved+unwound") {
					continue
				}
				// The audit was due at this block and the job is still open: it must have been deferred by the
				// stride, through the branch this row names, and not opened.
				deferrals++
				require.Equal(t, []int64{h + keeper.AuditDeferStrideForTest}, e14PendingAuditOf(t, f, jobID),
					"premise: the audit due at %d is deferred by the stride", h)
				selected, sErr := f.keeper.AuditSelected.Has(f.ctx, jobID)
				require.NoError(t, sErr)
				require.Equal(t, row.selected, selected, "premise: the deferral this row names")
				require.NotContains(t, state(), "disputed", "premise: the audit was deferred, not opened")
			}
			require.Positive(t, deferrals, "premise: the audit was deferred before the unwind")
			t.Logf("path %s: %d deferrals before the unwind", row.name, deferrals)
			after := fkSnapshot(t, f)

			d := func(a string) int64 { return after.bal[a] - before.bal[a] }
			refunded := d(client) + int64(fee)
			miner := d(payee)
			validators := after.mod[authtypes.FeeCollectorName] - before.mod[authtypes.FeeCollectorName]
			judges := after.mod["emission"] - before.mod["emission"]
			burned := after.burned - before.burned
			team := int64(after.pools.Team) - int64(before.pools.Team)
			treasury := int64(after.pools.Treasury) - int64(before.pools.Treasury)
			sum := miner + validators + team + treasury + judges + burned + refunded
			t.Logf("path %s fee %d: miner=%d validators=%d team=%d treasury=%d judges=%d burned=%d refunded=%d sum=%d",
				row.name, fee, miner, validators, team, treasury, judges, burned, refunded, sum)

			require.Equal(t, int64(fee), sum, "conservation: the destinations of the fee add up to the fee, to the udndr")
			require.Equal(t, int64(fee), refunded, "an unwind hands the whole fee back to the client")
			for _, c := range []struct {
				name string
				v    int64
			}{
				{"miner", miner}, {"validators", validators}, {"team", team}, {"treasury", treasury},
				{"judges", judges}, {"burned", burned}, {"operator", d(operator)},
				{"judge fees counted", after.judgeFees - before.judgeFees}, {"G90 due", after.dues - before.dues},
				{"stake", after.stake - before.stake},
				{"validators pool", int64(after.pools.Validators) - int64(before.pools.Validators)},
				{"miner lock", int64(after.pools.MinerLocked) - int64(before.pools.MinerLocked)},
				{"jobs module surplus", after.surplus - before.surplus},
			} {
				require.Zero(t, c.v, "%s: an unwind pays nobody but the client, and leaves no coin without an owner", c.name)
			}
			for a := range after.bal {
				_, known := before.bal[a]
				require.True(t, known, "account %s appeared during the run, outside every destination of the fee", a)
			}
			for m := range after.mod {
				_, known := before.mod[m]
				require.True(t, known, "module %s appeared during the run", m)
			}
			job, err := f.keeper.Job.Get(f.ctx, jobID)
			require.NoError(t, err)
			require.Equal(t, fee, job.Fee, "the job's fee is the fee it was opened with")
			require.Zero(t, f.keeper.RetainedTotalForTest(f.ctx, jobID), "nothing stays retained for a terminal job")
			require.Empty(t, e14PendingAuditOf(t, f, jobID), "settled, not postponed: no audit entry survives")
		})
	}
}
