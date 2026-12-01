package keeper

import (
	"bytes"
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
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

	// Invariant #8 (anti-bubble), runtime guard: refuse any params update that would make Sybil
	// self-dealing on Demand +EV, that is, an emission drain through the WorkPool subsidy, capped at
	// Demand x WorkGateBps in msg_server_claim_subsidy.go. `params_invariant_test.go` only freezes the
	// compiled default; this closes the live governance path (raising work_gate_bps, or shifting the
	// split from cut towards team/treasury). The washed subsidy uses the jobs module's own WorkGateBps,
	// so the invariant is entirely intra-module.
	if !req.Params.WashSubsidyNegativeEV(req.Params.WorkGateBps) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"invariant #8 violated: these params would make Sybil self-dealing +EV (emission drain); lower work_gate_bps or raise cut+burn against team+treasury")
	}

	if err := k.checkTeamAddressPrefix(req.Params); err != nil {
		return nil, err
	}

	// R169: GPU presence is paid by x/emission once per emission epoch and measured here by the
	// availability challenges, so the two cadences must agree (types.CheckPresenceCadence). Emission
	// params that cannot be read refuse the vote: in doubt, no window the presence source cannot measure.
	epochBlocks, gpuPaid, eErr := k.emissionKeeper.PresenceEpochBlocks(ctx)
	if eErr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "emission params unreadable: the presence cadence cannot be checked")
	}
	if err := types.CheckPresenceCadence(req.Params, epochBlocks, gpuPaid); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}

	// A raise of the kit floor is announced (R151): the vote may not raise the floor in force at any
	// height of the notice the current parameters promise. The same read serves the settlement mode and the
	// model registry below.
	old, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "current params unreadable: neither a kit floor change nor the settlement mode can be checked (fail-closed refusal)")
	}
	h := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())
	if err := kitFloorChangeAllowed(old, req.Params, h); err != nil {
		return nil, err
	}
	// The settlement mode does not change by vote. A job does not record the mode it was opened under, and
	// the settlement paths read the mode in force, so a switch with jobs open settles them under rules they
	// were not opened under. From the redundant to the optimistic settlement, an answer given after the
	// job's judge was revoked (accepted, since the redundant settlement checks no judge) was paid on its own
	// (`msg_server_settle_semantic.go::settleOptimistic`) and its audit closed as never audited
	// (`audit_judge_revoked.go::closeUnjudged`). The mode changes only with an upgrade, whose migration
	// handles the open jobs. Checked last with the registry below, so that every other refusal keeps its own
	// reason.
	if req.Params.VerificationMode != old.VerificationMode {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"verification_mode does not change by vote (in force %d, proposed %d): it changes only with an upgrade, whose migration handles the open jobs",
			old.VerificationMode, req.Params.VerificationMode)
	}
	// The model registry is armed by vote, never disarmed by one: only an upgrade disarms it. Two votes would
	// otherwise do what the mode switch did. Disarmed, a commit is no longer checked against the job's models
	// (`job_models.go::commitModelAllowed`), so an answer given after the job's judge was revoked is accepted;
	// re-armed, that judge's audit closes as never audited (`audit_judge_revoked.go::closeUnjudged`) and the
	// held pay goes to the primary: the answer is paid unchecked. The other way is safe: a job opened while
	// the registry is off names no judge (`job_models.go::jobModelsAt`), so `judgeRevoked` never closes its
	// audit as never audited, and once the registry is armed its answers are refused (`commitModelAllowed`)
	// and the job ends by expiry. Arming by vote stays allowed, the testnet's path.
	if old.EnforceModelRegistry && !req.Params.EnforceModelRegistry {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"enforce_model_registry is not disarmed by vote: it is disarmed only with an upgrade, while a vote may arm it")
	}
	// The promise travels with the new parameters, whatever the vote wrote in the field. It moves only with a
	// vote that lowers the notice: any other vote leaves every field it does not target as it was, which is
	// what the governance tool verifies after a vote (dendra_gouvernance_param.sh --verifier).
	if req.Params.MinKitFloorNoticeBlocks < old.MinKitFloorNoticeBlocks {
		req.Params.KitFloorRaiseNotBefore = raiseNotBefore(old, h)
	} else {
		req.Params.KitFloorRaiseNotBefore = old.KitFloorRaiseNotBefore
	}

	if err := k.Params.Set(ctx, req.Params); err != nil {
		return nil, err
	}

	return &types.MsgUpdateParamsResponse{}, nil
}
