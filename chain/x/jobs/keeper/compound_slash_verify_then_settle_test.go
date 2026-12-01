package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The same miner was slashed twice for one piece of work, while the code said that was impossible.
//
// `jobK3Adjudicated` (job_state.go) states the rule: once a k=3 committee is judged (settled, verified or
// finalized), no other path may slash it again, since every entry point is permissionless. `SettleSemantic`
// once checked the single word "finalized" instead, so verify then settle slashed the same outlier twice:
// 1000 -> 200 -> 40, about 96 % of an honest bond for one piece of work.
//
// Since G154 both cosine judges are retired (TestG154RedundantSemanticSettlementIsRetired): the chain holds
// no embedding to compare. FinalizeJob is the only k=3 judge left, and its refusal of a committee already
// judged, "+verified" included, is double_settlement_guard_test.go's. The two cases that crossed the retired
// handlers (verify then settle, settle then verify) went with them.
//
// What stays is the exit: the anti-double-slash rule must not strand the escrow. Mode 0, the Go default
// (`DefaultParams` never sets `VerificationMode`), the path an operator gets from the defaults.

func csFund(t *testing.T, f *fixture, jobID string, fee uint64) {
	t.Helper()
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(fee)))
	job, err := f.keeper.Job.Get(f.ctx, jobID)
	require.NoError(t, err)
	job.Client = ssAddr20(t, f, "cs-client-"+jobID)
	require.NoError(t, gvSetJob(f, f.ctx, jobID, job))
}

// (c) The exit must stay open, or the rule trades a double slash for a stranded escrow, the failure met
// in `SettlePay`. A judged but unpaid job is still payable once, through Payout, which guards on
// `jobIsPaid` alone. Two judged marks: "+finalized", which FinalizeJob writes, and "+verified", which the
// retired VerifySemantic wrote before G154 and which a job judged then still carries; the name is the
// one docker/CONSENSUS_EPOCH cites. Asserted on the module escrow, not on an error code.
func TestAVerifiedJobIsStillPayableThroughPayout(t *testing.T) {
	for _, judged := range []string{"finalized", "verified"} {
		t.Run(judged, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			vsJob(t, f, "jCSc", map[string]string{"pa": "1,2,3", "pb": "1,2,3", "pc": "-1,-2,-3"})
			csFund(t, f, "jCSc", 10000)
			// The committee is anchored as OpenJob anchors it (msg_server_open_job.go::OpenJob): the draw takes no miner
			// below its required stake (committee.go::drawEligibleAt, R273), so an anchorless job would draw again after
			// the slash and lose the outlier.
			f.keeper.AnchorWorkCommitteeForTest(f.ctx, "jCSc")

			if judged == "finalized" {
				_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "anyone-csc"), JobId: "jCSc"})
				require.NoError(t, err)
			} else { // the mark the retired handler appended, as the store or a genesis still carries it
				job, err := f.keeper.Job.Get(f.ctx, "jCSc")
				require.NoError(t, err)
				job.State += "+verified"
				require.NoError(t, gvSetJob(f, f.ctx, "jCSc", job))
			}
			job, err := f.keeper.Job.Get(f.ctx, "jCSc")
			require.NoError(t, err)
			require.Contains(t, job.State, "+"+judged, "premise: the committee is judged")
			require.False(t, jobIsPaidProbe(job.State), "premise: and the job is not paid")

			_, err = srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "anyone-csc2"), JobId: "jCSc"})
			require.NoError(t, err, "a judged committee must not leave the escrow with no way out")

			require.True(t, f.bank.mod[types.ModuleName].IsZero(),
				"the escrow really left the module: the surplus is refunded, nothing is stranded")
			job, err = f.keeper.Job.Get(f.ctx, "jCSc")
			require.NoError(t, err)
			require.True(t, jobIsPaidProbe(job.State), "and the job is marked paid, so it cannot be paid twice")
		})
	}
}
