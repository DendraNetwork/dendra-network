package keeper_test

import (
	"strings"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// testAnswerHash is a well-formed answer hash for the fixtures that anchor a primary commit and test something
// else: CreateCommit checks its form, never its opening (only a juror holds the salt and the revealed answer).
var testAnswerHash = types.AnswerHash("fixture-job", "fixture-miner", "", "fixture-salt", []byte("fixture answer"))

// fixtureAnswerHash is the answer hash a fixture's commit under key carries, for the helpers that build commits of
// every genre: testAnswerHash on a primary key, none on any other.
func fixtureAnswerHash(key string) string {
	if p, ok := types.ParseCommitKey(key); ok && p.Kind == types.CommitKeyPrimary {
		return testAnswerHash
	}
	return ""
}

// F15: a primary commit `<jobId>__<minerId>` carries the answer hash, exactly 64 lowercase hex digits, or it is
// refused; nothing is written by a refusal.
func TestCreateCommitPrimaryRequiresTheAnswerHash(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	id := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: creator, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jAH", types.Job{JobId: "jAH"}))
	key := "jAH__" + id
	valid := types.AnswerHash("jAH", id, "", "salt", []byte("Seven times eight is 56."))
	require.True(t, types.IsAnswerHash(valid))

	for label, h := range map[string]string{
		"absent":         "",
		"63 digits":      valid[:63],
		"65 digits":      valid + "0",
		"upper case":     strings.ToUpper(valid),
		"one upper":      valid[:63] + "A",
		"not hex":        valid[:63] + "g",
		"trailing space": valid[:63] + " ",
		"128 digits":     valid + valid,
	} {
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: h})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, label)
		require.ErrorContains(t, err, "answer_hash", label)
		has, herr := f.keeper.Commit.Has(f.ctx, key)
		require.NoError(t, herr)
		require.False(t, has, "%s: a refused commit was written", label)
	}

	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: embeddingHashOf("1,2,3"), AnswerHash: valid})
	require.NoError(t, err)
	stored, err := f.keeper.Commit.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, valid, stored.AnswerHash)
	res, err := keeper.NewQueryServerImpl(f.keeper).GetCommit(f.ctx, &types.QueryGetCommitRequest{JobId: key})
	require.NoError(t, err)
	require.Equal(t, valid, res.Commit.AnswerHash, "the commit query reads the stored answer hash")
}

// F15: the answer hash is checked after the operator, the overwrite and the kit floor, so that a primary commit
// without it from a stranger reads that it is not the operator, from a kit under the floor reads "update the kit",
// and on a key already anchored reads that the key is set; only a commit that passes all three reads answer_hash.
func TestCreateCommitAnswerHashComesAfterOperatorAndKitFloor(t *testing.T) {
	f := initFixture(t)
	p := keeper.RedundantTestParams()
	p.MinKitVersion = 5
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	stranger, err := f.addressCodec.BytesToString([]byte("strangerAddr________________"))
	require.NoError(t, err)
	id := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: creator, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jAQ", types.Job{JobId: "jAQ"}))
	key := "jAQ__" + id

	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: stranger, JobId: key, ResultCommit: "1", KitVersion: 5})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: "1", KitVersion: 4})
	require.ErrorContains(t, err, "update the kit")
	require.NotContains(t, err.Error(), "answer_hash")
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: "1", KitVersion: 5})
	require.ErrorContains(t, err, "answer_hash missing")

	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: embeddingHashOf("1"), KitVersion: 5, AnswerHash: testAnswerHash})
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: "1", KitVersion: 5})
	require.ErrorContains(t, err, "index already set")
}

// F15 under no kit floor: a kit from before F15 sends no answer_hash, and the kit floor refuses no kit_version when it
// is 0, the default (types.DefaultParams) and the fixture's. Its primary commit then reads "answer_hash missing",
// never "update the kit", which only a floor above the declared kit gives
// (TestCreateCommitAnswerHashComesAfterOperatorAndKitFloor).
func TestCreateCommitWithoutTheAnswerHashUnderNoKitFloorReadsAnswerHashMissing(t *testing.T) {
	f := initFixture(t)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Zero(t, p.MinKitVersion, "premise: no kit floor")
	require.Zero(t, p.NextMinKitVersion, "premise: no kit floor announced")
	require.Zero(t, keeper.RedundantTestParams().MinKitVersion, "premise: the default kit floor is 0")
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	id := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: creator, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jAK", types.Job{JobId: "jAK"}))
	for _, kit := range []uint64{0, 4} {
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: "jAK__" + id, ResultCommit: "1", KitVersion: kit})
		require.ErrorContains(t, err, "answer_hash missing", "kit %d", kit)
		require.NotContains(t, err.Error(), "update the kit", "kit %d", kit)
	}
}

// F15: every other commit key (a verdict, a redo verdict, an epoch marker) carries no answer hash: it has no reader
// there, and a permanent byte without a reader is refused. The same commit without the field is accepted, so the
// refusal is the field's. The re-commit (`<job>__redo__<m>`) is retired since G154 and refused on its key whatever
// it carries (g154_sealed_embedding_test.go::TestG154RedoReCommitIsRefused).
func TestCreateCommitOtherKeysRefuseAnAnswerHash(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	id := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: creator, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jAO", types.Job{JobId: "jAO"}))

	for _, tc := range []struct {
		key  string
		kind types.CommitKeyKind
	}{
		{"jAO__verdict__" + id, types.CommitKeyVerdict},
		{"jAO__redo__verdict__" + id, types.CommitKeyRedoVerdict},
		{"e3__reveals__" + id, types.CommitKeyEpochMarker},
	} {
		parsed, ok := types.ParseCommitKey(tc.key)
		require.True(t, ok, tc.key)
		require.Equal(t, tc.kind, parsed.Kind, tc.key)
		for _, h := range []string{testAnswerHash, "x"} {
			_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: tc.key, ResultCommit: embeddingHashOf("1"), AnswerHash: h})
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, tc.key)
			require.ErrorContains(t, err, "answer_hash", tc.key)
			has, herr := f.keeper.Commit.Has(f.ctx, tc.key)
			require.NoError(t, herr)
			require.False(t, has, "%s: a refused commit was written", tc.key)
		}
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: tc.key, ResultCommit: "1"})
		require.NoError(t, err, "%s without an answer hash", tc.key)
		stored, err := f.keeper.Commit.Get(f.ctx, tc.key)
		require.NoError(t, err)
		require.Empty(t, stored.AnswerHash)
	}
}
