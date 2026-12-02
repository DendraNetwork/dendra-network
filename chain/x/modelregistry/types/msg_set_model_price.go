package types

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

var _ sdk.HasValidateBasic = (*MsgSetModelPrice)(nil)

// ValidateBasic refuses, before any vote, a set of prices that no model can carry. x/gov runs it when a
// proposal is submitted (x/gov/keeper/proposal.go::Keeper.SubmitProposal), so a proposal from a client that
// omits field 5, whose input price reads as zero, fails at deposit rather than at execution.
//
// Only a text or image model carries a price (keeper/msg_server_model.go::SetModelPrice refuses a judge or an
// embedder), so the set must pass ValidatePrices for a work kind: the three prices above zero and at most the total
// supply (MaxPriceUdndr), and the input price at most the output price. The handler checks it again against the
// stored kind. The id must pass
// ValidateModelId, as every stored id does. The authority is left to the handler's checkAuthority; at deposit
// the governance signer rule refuses any other.
func (msg *MsgSetModelPrice) ValidateBasic() error {
	if err := ValidateModelId(msg.Id); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	if err := ValidatePrices(ModelKind_MODEL_KIND_TEXT, msg.MinJobFeeUdndr, msg.PriceOutPerMtokUdndr, msg.PriceInPerMtokUdndr); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	return nil
}
