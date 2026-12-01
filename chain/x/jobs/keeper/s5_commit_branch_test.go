package keeper_test

import (
	"fmt"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16: the S5 branch in msg_server_commit.go. Fixtures in s5_sealed_verdicts_test.go.

// Rule: on juries that vote sealed (a clock opened at their anchor), CreateCommit refuses the two
// jury vote keys (an audit verdict, a redo verdict) in the open and nothing else. Twin: unarmed, the
// same keys are accepted. The switch alone, with no clock on the jury, refuses nothing
// (TestReviewS5_R5_ArmingSealedVerdictsSilencesOpenJuries). The re-commit, the third key this rule once
// covered, is retired since G154 and refused on its key, sealed or not (TestG154RedoReCommitIsRefused).
func TestS5_CreateCommitRefusesJuryVotesInClearWhenSealed(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sealed=%v", sealed), func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			op := a59Miner(t, f, "mC", 1000)
			p := keeper.RedundantTestParams()
			p.SealedVerdicts = sealed
			p.VerdictCommitBlocks = 10
			p.VerdictRevealBlocks = 5
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			require.NoError(t, f.keeper.Job.Set(f.ctx, "jK", types.Job{JobId: "jK", State: "open"}))
			if sealed { // both juries anchored sealed: their clocks are open
				p.AuditMaxRounds = 1
				for _, jury := range []string{"jK", keeper.RedoAnchorKeyForTest("jK")} {
					_, err := f.keeper.OpenSealedRoundForTest(f.ctx, jury, 1, p)
					require.NoError(t, err)
				}
			}
			for key, vote := range map[string]string{"jK__verdict__mC": "1,0", "jK__redo__verdict__mC": types.RedoVerdictValid} {
				_, err := srv.CreateCommit(s5At(f, 5), &types.MsgCreateCommit{Creator: op, JobId: key, ResultCommit: vote})
				if sealed {
					require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, key)
					require.Contains(t, err.Error(), "this jury votes sealed")
				} else {
					require.NoError(t, err, key)
				}
			}
			_, err := srv.CreateCommit(s5At(f, 5), &types.MsgCreateCommit{Creator: op, JobId: "jK__mC", ResultCommit: embeddingHashOf("1,0"), AnswerHash: testAnswerHash})
			require.NoError(t, err, "a primary commit is not a jury vote")
		})
	}
}
