package keeper_test

import (
	"strconv"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// CreateCommit binds a commit to its signer: it requires a "<jobId>__<minerId>" key and that the signer
// be the miner's operator, and it refuses to overwrite an existing commit.
func TestCommitMsgServerCreate(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)

	idM0 := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: idM0, Operator: creator, Stake: 1000})
	require.NoError(t, err)

	for i := 0; i < 5; i++ {
		// The job exists first. This test used to anchor five commits under job ids "0".."4" that no Job.Set
		// had created, and it passed only because CreateCommit did not check that the job existed.
		require.NoError(t, f.keeper.Job.Set(f.ctx, strconv.Itoa(i), types.Job{JobId: strconv.Itoa(i)}))
		expected := &types.MsgCreateCommit{Creator: creator, JobId: strconv.Itoa(i) + "__" + idM0, ResultCommit: testEmbeddingHash, AnswerHash: testAnswerHash}
		_, err := srv.CreateCommit(f.ctx, expected)
		require.NoError(t, err)
		rst, err := f.keeper.Commit.Get(f.ctx, expected.JobId)
		require.NoError(t, err)
		require.Equal(t, expected.Creator, rst.Creator)
	}
}

// An anchored commit is immutable, which is what gives the signature binding its value. UpdateCommit and
// DeleteCommit must always reject, even for the legitimate creator; otherwise it could watch the other
// miners' public commits, then rewrite its own to escape a slash, or delete it to escape the tally.
func TestCommitImmutableGO32(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator, err := f.addressCodec.BytesToString([]byte("signerAddr__________________"))
	require.NoError(t, err)
	idM0 := deriveIDFor(t, f, creator)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: idM0, Operator: creator, Stake: 1000})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "0", types.Job{JobId: "0"}))
	key := "0__" + idM0
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: creator, JobId: key, ResultCommit: embeddingHashOf("TRUE"), AnswerHash: testAnswerHash})
	require.NoError(t, err)

	_, err = srv.UpdateCommit(f.ctx, &types.MsgUpdateCommit{Creator: creator, JobId: key, ResultCommit: "CHEAT"})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.DeleteCommit(f.ctx, &types.MsgDeleteCommit{Creator: creator, JobId: key})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	// The original commit is intact after both attempts, so immutability is enforced.
	rst, err := f.keeper.Commit.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, embeddingHashOf("TRUE"), rst.ResultCommit)
}
