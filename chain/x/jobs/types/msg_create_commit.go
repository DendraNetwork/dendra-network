package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// ValidateBasic applies the stateless rules of a commit: the key has a shape (ParseCommitKey), and `result_commit`
// follows the rule of its genre (ValidateCommitResult, G154). The SDK runs no message handler in CheckTx
// (baseapp.go::runTx runs ValidateBasic, then the ante handler), so without this a primary commit carrying the
// plain embedding passed CheckTx, was gossiped by every mempool, and kept its bytes in the block that refused it.
// The handler keeps both rules (keeper/msg_server_commit.go::CreateCommit), with the same refusals, for a message
// that reaches it by another path.
func (msg *MsgCreateCommit) ValidateBasic() error {
	parsed, ok := ParseCommitKey(msg.JobId)
	if !ok {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"invalid commit key: expected \"<jobId>__<minerId>\", a role variant of it, or an epoch marker")
	}
	if err := ValidateCommitResult(parsed.Kind, msg.ResultCommit); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	return nil
}
