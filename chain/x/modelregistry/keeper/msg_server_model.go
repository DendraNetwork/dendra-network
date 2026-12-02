package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

func (k msgServer) checkAuthority(addr string) error {
	authority, err := k.addressCodec.StringToBytes(addr)
	if err != nil {
		return errorsmod.Wrap(err, "invalid authority address")
	}
	if !bytes.Equal(k.GetAuthority(), authority) {
		expectedAuthorityStr, _ := k.addressCodec.BytesToString(k.GetAuthority())
		return errorsmod.Wrapf(types.ErrInvalidSigner, "invalid authority; expected %s, got %s", expectedAuthorityStr, addr)
	}
	return nil
}

func (k msgServer) params(ctx context.Context) (types.Params, error) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return types.Params{}, errorsmod.Wrap(sdkerrors.ErrLogic, "modelregistry params unreadable")
	}
	if err := p.Validate(); err != nil {
		return types.Params{}, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return p, nil
}

func (k msgServer) existing(ctx context.Context, id string) (types.Model, error) {
	m, err := k.Models.Get(ctx, id)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return types.Model{}, errorsmod.Wrapf(types.ErrUnknownModel, "%q", id)
		}
		return types.Model{}, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return m, nil
}

// RegisterModel admits a model under a new id (governance). An id is never rewritten: a new version of a
// model is a new id that names its predecessor in `replaces`. The model activates at its announced height,
// at least `min_announce_blocks` after the vote, so every operator can fetch and check its artifacts first.
func (k msgServer) RegisterModel(ctx context.Context, req *types.MsgRegisterModel) (*types.MsgRegisterModelResponse, error) {
	if err := k.checkAuthority(req.Authority); err != nil {
		return nil, err
	}
	p, err := k.params(ctx)
	if err != nil {
		return nil, err
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	m := req.Model
	if err := m.ValidateBasic(); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidModel, err.Error())
	}
	if m.SunsetHeight != 0 || m.RevokedHeight != 0 || m.RegisteredHeight != 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidModel,
			"sunset_height, revoked_height and registered_height are written by the chain, not by the proposal")
	}
	has, err := k.Models.Has(ctx, m.Id)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if has {
		return nil, errorsmod.Wrapf(types.ErrModelExists, "%q: register a new id that replaces it", m.Id)
	}
	if m.ActivateHeight < h+int64(p.MinAnnounceBlocks) {
		return nil, errorsmod.Wrapf(types.ErrTooEarly, "activate_height %d < height %d + min_announce_blocks %d",
			m.ActivateHeight, h, p.MinAnnounceBlocks)
	}
	// An activation beyond the delay bound is unreachable, and the sums of the later messages must stay far
	// from the int64 limit (`types/params.go::MaxDelayBlocks`).
	if m.ActivateHeight > h+int64(types.MaxDelayBlocks) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "activate_height %d > height %d + %d (MaxDelayBlocks)",
			m.ActivateHeight, h, types.MaxDelayBlocks)
	}
	if m.Replaces != "" {
		prev, err := k.existing(ctx, m.Replaces)
		if err != nil {
			return nil, errorsmod.Wrap(err, "replaces")
		}
		if prev.Kind != m.Kind {
			return nil, errorsmod.Wrapf(types.ErrInvalidModel, "replaces %q of another kind", m.Replaces)
		}
	}
	if m.BaseModelId != "" {
		if _, err := k.existing(ctx, m.BaseModelId); err != nil {
			return nil, errorsmod.Wrap(err, "base_model_id")
		}
	}
	if types.IsScheduledKind(m.Kind) {
		taken, err := k.KindSchedule.Has(ctx, collections.Join(int32(m.Kind), m.ActivateHeight))
		if err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
		if taken {
			return nil, errorsmod.Wrapf(types.ErrScheduleSlot, "%s at height %d", m.Kind, m.ActivateHeight)
		}
	}
	// One weights digest and one weights merkle root per declarable record: the same weights under two
	// live ids would be two prices for one artifact. The two sets are the same, so a root cannot pass
	// where its digest would not.
	digests := map[string]bool{}
	for _, d := range m.PayloadDigests() {
		digests[d] = true
	}
	roots := map[string]bool{}
	for _, r := range m.PayloadMerkleRoots() {
		roots[r] = true
	}
	var clash, clashRoot string
	if err := k.Models.Walk(ctx, nil, func(id string, other types.Model) (bool, error) {
		if !other.DeclarableAt(h) {
			return false, nil
		}
		for _, d := range other.PayloadDigests() {
			if digests[d] {
				clash = id
				return true, nil
			}
		}
		for _, r := range other.PayloadMerkleRoots() {
			if roots[r] {
				clashRoot = id
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if clash != "" {
		return nil, errorsmod.Wrapf(types.ErrSameWeights, "model %q", clash)
	}
	if clashRoot != "" {
		return nil, errorsmod.Wrapf(types.ErrSameWeights, "model %q carries the same weights merkle root", clashRoot)
	}
	m.RegisteredHeight = h
	if err := k.setModel(ctx, m); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgRegisterModelResponse{}, nil
}

// DeregisterModel schedules the end of a model (governance). The model stays active until
// `sunset_height`, at least `min_transition_blocks` after the vote and after its activation, so the
// operators move to its successor without a gap. A job opened before the sunset is still served after it
// (`types/model.go::Model.UsableForJobAt`).
func (k msgServer) DeregisterModel(ctx context.Context, req *types.MsgDeregisterModel) (*types.MsgDeregisterModelResponse, error) {
	if err := k.checkAuthority(req.Authority); err != nil {
		return nil, err
	}
	p, err := k.params(ctx)
	if err != nil {
		return nil, err
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	m, err := k.existing(ctx, req.Id)
	if err != nil {
		return nil, err
	}
	if m.RevokedHeight != 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q is revoked", req.Id)
	}
	if m.SunsetHeight != 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q already ends at height %d", req.Id, m.SunsetHeight)
	}
	from := h
	if m.ActivateHeight > from {
		from = m.ActivateHeight
	}
	if req.SunsetHeight < addHeight(from, p.MinTransitionBlocks) {
		return nil, errorsmod.Wrapf(types.ErrTooEarly, "sunset_height %d < max(height, activate_height) %d + min_transition_blocks %d",
			req.SunsetHeight, from, p.MinTransitionBlocks)
	}
	m.SunsetHeight = req.SunsetHeight
	if err := k.setModel(ctx, m); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgDeregisterModelResponse{}, nil
}

// CancelSunset removes a scheduled end that is not reached yet (governance): the way back, with no
// download for anyone.
func (k msgServer) CancelSunset(ctx context.Context, req *types.MsgCancelSunset) (*types.MsgCancelSunsetResponse, error) {
	if err := k.checkAuthority(req.Authority); err != nil {
		return nil, err
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	m, err := k.existing(ctx, req.Id)
	if err != nil {
		return nil, err
	}
	if m.RevokedHeight != 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q is revoked", req.Id)
	}
	if m.SunsetHeight == 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q has no scheduled end", req.Id)
	}
	if h >= m.SunsetHeight {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q ended at height %d", req.Id, m.SunsetHeight)
	}
	m.SunsetHeight = 0
	if err := k.setModel(ctx, m); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgCancelSunsetResponse{}, nil
}

// RevokeModel stops a model at the current height (governance, emergency). It cannot be undone, and it
// reaches the jobs in flight on that model: they can no longer be served and end by expiry.
func (k msgServer) RevokeModel(ctx context.Context, req *types.MsgRevokeModel) (*types.MsgRevokeModelResponse, error) {
	if err := k.checkAuthority(req.Authority); err != nil {
		return nil, err
	}
	if len(req.Reason) == 0 || len(req.Reason) > types.MaxRevokeReasonLen {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reason must be 1 to %d bytes", types.MaxRevokeReasonLen)
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	m, err := k.existing(ctx, req.Id)
	if err != nil {
		return nil, err
	}
	if m.RevokedHeight != 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q is already revoked", req.Id)
	}
	if h < 1 {
		h = 1
	}
	m.RevokedHeight = h
	if err := k.setModel(ctx, m); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgRevokeModelResponse{}, nil
}

// SetModelPrice sets the three prices of a text or image model together (governance), under the rule of
// `types/model.go::ValidatePrices`. The minimum fee applies to the jobs opened after it; an escrow already
// taken is never touched.
func (k msgServer) SetModelPrice(ctx context.Context, req *types.MsgSetModelPrice) (*types.MsgSetModelPriceResponse, error) {
	if err := k.checkAuthority(req.Authority); err != nil {
		return nil, err
	}
	m, err := k.existing(ctx, req.Id)
	if err != nil {
		return nil, err
	}
	if !types.IsWorkKind(m.Kind) {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q is a %s model, it carries no price", req.Id, m.Kind)
	}
	if m.RevokedHeight != 0 {
		return nil, errorsmod.Wrapf(types.ErrModelState, "%q is revoked", req.Id)
	}
	if err := types.ValidatePrices(m.Kind, req.MinJobFeeUdndr, req.PriceOutPerMtokUdndr, req.PriceInPerMtokUdndr); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	m.MinJobFeeUdndr = req.MinJobFeeUdndr
	m.PriceOutPerMtokUdndr = req.PriceOutPerMtokUdndr
	m.PriceInPerMtokUdndr = req.PriceInPerMtokUdndr
	if err := k.setModel(ctx, m); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgSetModelPriceResponse{}, nil
}
