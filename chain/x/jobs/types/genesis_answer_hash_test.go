package types_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// genesisAnswerHash is a well-formed answer hash for the primary commit of these genesis fixtures. Validate checks
// its form, never its opening (only a juror holds the salt and the revealed answer).
var genesisAnswerHash = types.AnswerHash("jobAH", "minerA", "", "genesis-salt", []byte("Seven times eight is 56."))

// genesisEmbeddingHash is the result_commit a primary commit carries since G154 (types/commit_result.go::
// ValidateCommitResult): the embedding hash of its answer, never the embedding.
var genesisEmbeddingHash = types.EmbeddingHash("jobAH", "minerA", "", "genesis-salt", "12,-3,7")

// genesisPrimaryKey is a primary commit key; genesisOtherKeys are the keys of every other genre a genesis may
// carry (types.ParseCommitKey), each with a result_commit of the form its genre requires, so that a refusal below
// is the answer hash's. The re-commit `<job>__redo__<m>` is retired since G154 and refused whatever it carries
// (TestGenesisValidateRefusesARetiredReCommitAndAVectorPrimary). Validate reads no job and no miner for a commit,
// so neither needs to exist here.
const genesisPrimaryKey = "jobAH__minerA"

type genesisCommitKey struct {
	key    string
	kind   types.CommitKeyKind
	result string
}

var genesisOtherKeys = []genesisCommitKey{
	{"jobAH__verdict__minerB", types.CommitKeyVerdict, ""},
	{"jobAH__redo__verdict__minerD", types.CommitKeyRedoVerdict, types.RedoVerdictValid},
	{"e7__reveals__minerE", types.CommitKeyEpochMarker, ""},
}

// genesisWithCommits is the default genesis carrying commits, valid on everything but them.
func genesisWithCommits(commits ...types.Commit) *types.GenesisState {
	gs := types.DefaultGenesis()
	gs.CommitMap = commits
	return gs
}

// requireGenre pins the genre of a fixture key, so that a case cannot pass on a key of another genre than it says.
func requireGenre(t *testing.T, key string, kind types.CommitKeyKind) {
	t.Helper()
	p, ok := types.ParseCommitKey(key)
	require.True(t, ok, key)
	require.Equal(t, kind, p.Kind, key)
}

// F15 at genesis: a genesis writes the commits without the message path, so a primary commit it imports carries the
// hash of its answer by the rule CreateCommit applies, exactly 64 lowercase hex digits, or the genesis is refused,
// naming the key.
func TestGenesisValidateRequiresTheAnswerHashOnAPrimaryCommit(t *testing.T) {
	requireGenre(t, genesisPrimaryKey, types.CommitKeyPrimary)
	require.True(t, types.IsAnswerHash(genesisAnswerHash))

	for label, h := range map[string]string{
		"absent":         "",
		"63 digits":      genesisAnswerHash[:63],
		"65 digits":      genesisAnswerHash + "0",
		"upper case":     strings.ToUpper(genesisAnswerHash),
		"one upper":      genesisAnswerHash[:63] + "A",
		"not hex":        genesisAnswerHash[:63] + "g",
		"trailing space": genesisAnswerHash[:63] + " ",
		"128 digits":     genesisAnswerHash + genesisAnswerHash,
	} {
		t.Run(label, func(t *testing.T) {
			err := genesisWithCommits(types.Commit{JobId: genesisPrimaryKey, AnswerHash: h}).Validate()
			require.ErrorContains(t, err, "answer_hash")
			require.ErrorContains(t, err, genesisPrimaryKey, "the refusal names the commit key")
		})
	}
	err := genesisWithCommits(types.Commit{JobId: genesisPrimaryKey}).Validate()
	require.ErrorContains(t, err, "answer_hash missing")
}

// F15 at genesis: a commit of any other genre (a verdict, a redo verdict, an epoch marker) and a key of no genre the
// chain serves carry no answer hash, well-formed or not: the genesis that gives them one is refused, naming the key.
func TestGenesisValidateRefusesTheAnswerHashOnOtherGenres(t *testing.T) {
	cases := append([]genesisCommitKey{{"0", types.CommitKeyInvalid, ""}}, genesisOtherKeys...)
	for _, tc := range cases {
		if tc.kind != types.CommitKeyInvalid {
			requireGenre(t, tc.key, tc.kind)
		} else {
			_, ok := types.ParseCommitKey(tc.key)
			require.False(t, ok, tc.key)
		}
		for _, h := range []string{genesisAnswerHash, "x"} {
			err := genesisWithCommits(
				types.Commit{JobId: genesisPrimaryKey, ResultCommit: genesisEmbeddingHash, AnswerHash: genesisAnswerHash},
				types.Commit{JobId: tc.key, ResultCommit: tc.result, AnswerHash: h},
			).Validate()
			require.ErrorContains(t, err, "answer_hash", tc.key)
			require.ErrorContains(t, err, tc.key, "the refusal names the commit key")
		}
	}
}

// F15 at genesis: the accepted form, so that the refusals above are the field's. A primary commit with a well-formed
// hash and the commits of every other genre with an empty field pass, and so does a key of no genre without one,
// which the scaffold genesis fixtures carry.
func TestGenesisValidateAcceptsTheAnswerHashByGenre(t *testing.T) {
	commits := []types.Commit{{JobId: genesisPrimaryKey, ResultCommit: genesisEmbeddingHash, AnswerHash: genesisAnswerHash}, {JobId: "0"}}
	for _, tc := range genesisOtherKeys {
		requireGenre(t, tc.key, tc.kind)
		commits = append(commits, types.Commit{JobId: tc.key, ResultCommit: tc.result})
	}
	require.NoError(t, genesisWithCommits(commits...).Validate())
}

// G154 at genesis: GenesisState.Validate applies the result rule a CreateCommit applies (types/genesis.go, through
// ValidateGenesisCommitResult). A genesis that carries a retired re-commit `<job>__redo__<m>`, with or without an
// answer hash, or a primary commit that carries the embedding itself instead of its hash, is refused, naming the
// key; the same genesis with the hash on the primary and without the re-commit passes
// (TestGenesisValidateAcceptsTheAnswerHashByGenre).
func TestGenesisValidateRefusesARetiredReCommitAndAVectorPrimary(t *testing.T) {
	const reCommit = "jobAH__redo__minerC"
	requireGenre(t, reCommit, types.CommitKeyRedo)
	primary := types.Commit{JobId: genesisPrimaryKey, ResultCommit: genesisEmbeddingHash, AnswerHash: genesisAnswerHash}
	for _, h := range []string{"", genesisAnswerHash} {
		err := genesisWithCommits(primary, types.Commit{JobId: reCommit, ResultCommit: genesisEmbeddingHash, AnswerHash: h}).Validate()
		require.Error(t, err, "a re-commit, answer hash %q", h)
		require.ErrorContains(t, err, reCommit, "the refusal names the commit key")
		if h == "" { // without the field the answer-hash rule has nothing to refuse: the result rule does
			require.ErrorContains(t, err, "is retired")
		}
	}
	vector := primary
	vector.ResultCommit = "12,-3,7"
	err := genesisWithCommits(vector).Validate()
	require.ErrorContains(t, err, "embedding hash")
	require.ErrorContains(t, err, genesisPrimaryKey, "the refusal names the commit key")
}
