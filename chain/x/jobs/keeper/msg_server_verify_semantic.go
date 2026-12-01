package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// VerifySemantic is retired (G154). It clustered the embeddings a k=3 committee anchored by integer cosine, and
// slashed the outliers; since G154 a commit carries the hash of its embedding, never the embedding
// (types/commit_result.go::ValidateCommitResult), and the chain computes no cosine. The message stays in the
// protocol so that a client sending it reads why, never an unknown route; it moves nothing.
func (k msgServer) VerifySemantic(ctx context.Context, msg *types.MsgVerifySemantic) (*types.MsgVerifySemanticResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
		"verify-semantic is retired (G154): the chain holds no embedding to compare; verification goes through the audit juries")
}
