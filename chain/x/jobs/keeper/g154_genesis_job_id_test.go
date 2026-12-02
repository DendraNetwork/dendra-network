package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G154 (consensus review): the result rule is keyed on the genre of a commit key (types.ParseCommitKey), and a job
// whose id carries "__" leaves its commits of no genre, so a genesis could import a vector primary and a redo
// verdict "2" past the rule. A genesis job id follows the rule of msg_server_open_job.go::OpenJob instead: non-empty,
// no "__". Both import paths refuse it, Validate and InitGenesis, before anything is stored; the twin with a plain id
// and well-formed commits is imported.
func TestG154GenesisJobIdFollowsTheOpenJobRule(t *testing.T) {
	for _, id := range []string{"A__B", ""} {
		gs := types.GenesisState{
			Params: keeper.RedundantTestParams(),
			JobMap: []types.Job{{JobId: id, State: "open"}},
			CommitMap: []types.Commit{
				{JobId: id + "__dm1prim", ResultCommit: "12,-3,7"},
				{JobId: id + "__redo__verdict__dm1jur", ResultCommit: "2"},
			},
		}
		require.ErrorContains(t, keeper.ValidateButForTheMode(gs), "invalid jobId", "Validate, job %q", id)
		f := initFixture(t)
		require.ErrorContains(t, f.keeper.InitGenesis(f.ctx, gs), "invalid jobId", "InitGenesis, job %q", id)
		has, err := f.keeper.Commit.Has(f.ctx, id+"__dm1prim")
		require.NoError(t, err)
		require.False(t, has, "no commit of job %q stored", id)
	}

	gs := types.GenesisState{
		Params:    keeper.RedundantTestParams(),
		JobMap:    []types.Job{{JobId: "jplain", State: "open"}},
		CommitMap: []types.Commit{{JobId: "jplain__dm1prim", ResultCommit: testEmbeddingHash, AnswerHash: strings.Repeat("5e", 32)}},
	}
	keeper.RequireValidButForTheMode(t, gs, "the twin with a plain id")
	f := initFixture(t)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, f.keeper, f.ctx, gs), "the twin with a plain id")
}
