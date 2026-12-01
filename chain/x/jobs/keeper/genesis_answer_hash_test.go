package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// F15 at import: InitChain calls InitGenesis and never GenesisState.Validate (keeper/genesis.go), so the import holds
// each commit to the rule of answer_hash itself, through the function Validate calls
// (types.ValidateGenesisCommitAnswerHash): a primary commit without the hash or with a malformed one, and a commit of
// any other genre with one, are refused, naming the key, and the refused commit is not imported. The same commits,
// with the field as the rule wants it, are imported, so that the refusals are the field's. Each commit carries the
// result_commit its genre requires since G154 (types/commit_result.go::ValidateCommitResult); the re-commit
// `<job>__redo__<m>` is retired and refused at import whatever it carries
// (g154_sealed_embedding_test.go::TestG154InitGenesisAppliesTheResultRule).
func TestInitGenesisRequiresTheAnswerHashOnAPrimaryCommit(t *testing.T) {
	const primary = "jobIG__minerA"
	others := map[string]types.CommitKeyKind{
		"jobIG__verdict__minerB":       types.CommitKeyVerdict,
		"jobIG__redo__verdict__minerD": types.CommitKeyRedoVerdict,
		"e9__reveals__minerE":          types.CommitKeyEpochMarker,
	}
	p, ok := types.ParseCommitKey(primary)
	require.True(t, ok, primary)
	require.Equal(t, types.CommitKeyPrimary, p.Kind, primary)
	for key, kind := range others {
		p, ok := types.ParseCommitKey(key)
		require.True(t, ok, key)
		require.Equal(t, kind, p.Kind, key)
	}
	// results is the result_commit of each genre whose rule wants one; the others take any, the empty one included.
	results := map[string]string{primary: testEmbeddingHash, "jobIG__redo__verdict__minerD": types.RedoVerdictValid}
	_, ok = types.ParseCommitKey("0")
	require.False(t, ok, "premise: 0 is a key of no genre")

	refused := map[string]types.Commit{
		"primary, absent":     {JobId: primary, ResultCommit: results[primary]},
		"primary, upper case": {JobId: primary, ResultCommit: results[primary], AnswerHash: strings.ToUpper(testAnswerHash)},
		"primary, 63 digits":  {JobId: primary, ResultCommit: results[primary], AnswerHash: testAnswerHash[:63]},
		"primary, not hex":    {JobId: primary, ResultCommit: results[primary], AnswerHash: testAnswerHash[:63] + "g"},
		"no genre, with one":  {JobId: "0", AnswerHash: testAnswerHash},
	}
	for key := range others {
		refused[key+", with one"] = types.Commit{JobId: key, ResultCommit: results[key], AnswerHash: testAnswerHash}
	}
	for label, c := range refused {
		t.Run(label, func(t *testing.T) {
			f := initFixture(t)
			err := f.keeper.InitGenesis(f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), CommitMap: []types.Commit{c}})
			require.ErrorContains(t, err, "answer_hash")
			require.ErrorContains(t, err, c.JobId, "the refusal names the commit key")
			has, herr := f.keeper.Commit.Has(f.ctx, c.JobId)
			require.NoError(t, herr)
			require.False(t, has, "the refused commit is not imported")
		})
	}

	f := initFixture(t)
	commits := []types.Commit{{JobId: primary, ResultCommit: results[primary], AnswerHash: testAnswerHash}, {JobId: "0"}}
	for key := range others {
		commits = append(commits, types.Commit{JobId: key, ResultCommit: results[key]})
	}
	require.NoError(t, keeper.InitGenesisButForTheMode(t, f.keeper, f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), CommitMap: commits}))
	for _, c := range commits {
		got, err := f.keeper.Commit.Get(f.ctx, c.JobId)
		require.NoError(t, err, c.JobId)
		require.Equal(t, c.AnswerHash, got.AnswerHash, c.JobId)
	}
}
