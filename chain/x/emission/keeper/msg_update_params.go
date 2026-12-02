package keeper

import (
	"bytes"
	"context"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func (k msgServer) UpdateParams(ctx context.Context, req *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	authority, err := k.addressCodec.StringToBytes(req.Authority)
	if err != nil {
		return nil, errorsmod.Wrap(err, "invalid authority address")
	}

	if !bytes.Equal(k.GetAuthority(), authority) {
		expectedAuthorityStr, _ := k.addressCodec.BytesToString(k.GetAuthority())
		return nil, errorsmod.Wrapf(types.ErrInvalidSigner, "invalid authority; expected %s, got %s", expectedAuthorityStr, req.Authority)
	}

	if err := req.Params.Validate(); err != nil {
		return nil, err
	}
	// Counting the project only can lock governance for good; the application checks the project's
	// voting power first. Without that check wired, the switch is not turned on.
	if req.Params.GovernanceOrZero().ProjectOnlyTally {
		if k.deps.guard == nil {
			return nil, errorsmod.Wrap(types.ErrGovernanceGuard, "governance.project_only_tally needs the governance guard, which is not wired")
		}
		if err := k.deps.guard(ctx, req.Params); err != nil {
			return nil, errorsmod.Wrap(types.ErrGovernanceGuard, err.Error())
		}
	}

	// R169: GPU presence is measured by the availability challenges of x/jobs, so an epoch that pays it
	// must be one the presence source can measure (x/jobs/types::CheckPresenceCadence). With no source
	// wired, the epoch pays nothing and says so in its event: there is nothing to measure against.
	if req.Params.GPUPresencePaid() && k.deps.source != nil {
		if err := k.deps.source.CheckEpochBlocks(ctx, req.Params.EpochBlocks); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "GPU presence: "+err.Error())
		}
	}

	if err := k.Params.Set(ctx, req.Params); err != nil {
		return nil, err
	}

	// A params message replaces every field: one written without the governance or gate blocks turns
	// them off. The switches are reported so that such a change is visible.
	g, gate := req.Params.GovernanceOrZero(), req.Params.ValidatorGateOrZero()
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("emission_params_updated",
		sdk.NewAttribute("model", req.Params.Model.String()),
		sdk.NewAttribute("project_addresses", strconv.Itoa(len(req.Params.ProjectAddresses))),
		sdk.NewAttribute("project_only_tally", strconv.FormatBool(g.ProjectOnlyTally)),
		sdk.NewAttribute("validator_gate", strconv.FormatBool(gate.Enabled)),
		sdk.NewAttribute("public_delegation_open", strconv.FormatBool(gate.PublicDelegationOpen)),
		sdk.NewAttribute("external_validators_open", strconv.FormatBool(gate.ExternalValidatorsOpen)),
	))
	return &types.MsgUpdateParamsResponse{}, nil
}
