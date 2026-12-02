package keeper

import (
	"context"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// SealVerdict records a seat's commitment during the commit phase of a sealed jury (epoch 16).
//
// Refused, in this order: an unreadable signer; a jury that is neither audit nor redo; a seal that
// is not 64 lowercase hex characters; an unknown miner, or a signer that is not its operator (the
// key that signs its verdicts, as for MsgCreateCommit); a jury that is not sealed or not open; while
// the registry is enforced, a job whose judge model is revoked (G8: its verdicts decide nothing, the
// audit is judged again by the judge in force or closes as never audited, audit_judge_revoked.go); a
// round that is not the current one; a
// commit phase that is over; a miner not seated on that jury; a seat that has already sealed. A seal
// is never replaced: a judge that could re-seal after seeing how others behave would turn the
// commitment into an option.
func (k msgServer) SealVerdict(ctx context.Context, msg *types.MsgSealVerdict) (*types.MsgSealVerdictResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	juryKey, ok := types.JuryKeyOf(msg.JobId, msg.Jury)
	if !ok {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "job_id required and jury must be JURY_KIND_AUDIT or JURY_KIND_REDO")
	}
	if !types.IsLowerHex(msg.Seal, types.VerdictSealHexLen) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "seal must be 64 lowercase hex characters (sha256)")
	}
	if err := k.requireOperator(ctx, msg.Creator, msg.MinerId); err != nil {
		return nil, err
	}
	round, sealed, err := k.sealedRound(ctx, juryKey)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if !sealed {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "no sealed jury is open under this job and jury")
	}
	if err := k.refuseRevokedJudge(ctx, msg.JobId); err != nil {
		return nil, err
	}
	if msg.Round != round.Round {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "round %d is not the current round %d", msg.Round, round.Round)
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	h := sdkCtx.BlockHeight()
	if h > round.CommitEnd {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the commit phase of this jury is over")
	}
	if !k.anchoredOn(ctx, juryKey, msg.MinerId) {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "this miner holds no seat on this jury")
	}
	key := collections.Join(juryKey, msg.MinerId)
	has, err := k.VerdictSeals.Has(ctx, key)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if has {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "this seat has already sealed its verdict")
	}
	// The chain id the seal was made under is kept with it, and the reveal opens it under that id: a jury
	// in flight through an export and an import under a new chain id can still be opened. A replay from
	// another chain gains nothing, since the seal must already be in this chain's state.
	if err := k.VerdictSeals.Set(ctx, key, types.VerdictSeal{
		JuryKey: juryKey, MinerId: msg.MinerId, Round: msg.Round, Seal: msg.Seal, ChainId: sdkCtx.ChainID(),
	}); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		"verdict_sealed",
		sdk.NewAttribute("job_id", msg.JobId),
		sdk.NewAttribute("miner_id", msg.MinerId),
		sdk.NewAttribute("jury", msg.Jury.String()),
		sdk.NewAttribute("round", strconv.FormatUint(msg.Round, 10)),
	))
	return &types.MsgSealVerdictResponse{}, nil
}

// RevealVerdict opens a seal during the reveal phase (epoch 16).
//
// Refused: an unreadable signer; an unknown jury or vote; a salt that is not 64 lowercase hex
// characters; a signer that is not the miner's operator; a jury that is not sealed; while the registry
// is enforced, a job whose judge model is revoked, even for a seal made before the revocation (G8,
// audit_judge_revoked.go); a height outside the reveal phase; a seat with no seal; a round that is not
// the seal's; a seat already revealed; a vote and salt whose seal differs from the one recorded.
//
// An accepted reveal is the seat's answer, whatever the vote: the judge's window is dated and its
// missed draws are cleared, as `noteJudgeAnswer` does for a verdict in the open, and its vitality is
// dated, since the seat proves assigned work. An abstention answers and does not vote: the tally
// reads only the valid and invalid votes (`auditVerdictTally`).
func (k msgServer) RevealVerdict(ctx context.Context, msg *types.MsgRevealVerdict) (*types.MsgRevealVerdictResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	juryKey, ok := types.JuryKeyOf(msg.JobId, msg.Jury)
	if !ok {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "job_id required and jury must be JURY_KIND_AUDIT or JURY_KIND_REDO")
	}
	if !types.VoteIsKnown(msg.Vote) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "vote must be invalid, valid, abstain or ABSTAIN_ANSWER")
	}
	if !types.IsLowerHex(msg.Salt, types.VerdictSaltHexLen) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "salt must be 64 lowercase hex characters (32 bytes)")
	}
	if err := k.requireOperator(ctx, msg.Creator, msg.MinerId); err != nil {
		return nil, err
	}
	round, sealed, err := k.sealedRound(ctx, juryKey)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if !sealed {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "no sealed jury is open under this job and jury")
	}
	if err := k.refuseRevokedJudge(ctx, msg.JobId); err != nil {
		return nil, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	h := sdkCtx.BlockHeight()
	if h <= round.CommitEnd || h > round.RevealEnd {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "outside the reveal phase of this jury")
	}
	key := collections.Join(juryKey, msg.MinerId)
	seal, err := k.VerdictSeals.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "this seat has no seal to reveal")
	}
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Round != seal.Round {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "round %d is not the round %d of this seal", msg.Round, seal.Round)
	}
	has, err := k.VerdictReveals.Has(ctx, key)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if has {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "this seat has already revealed its verdict")
	}
	if seal.ChainId == "" || types.SealOf(seal.ChainId, msg.JobId, msg.MinerId, msg.Jury, msg.Round, msg.Vote, msg.Salt) != seal.Seal {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "the vote and salt do not open this seal")
	}
	if err := k.VerdictReveals.Set(ctx, key, types.VerdictReveal{
		JuryKey: juryKey, MinerId: msg.MinerId, Round: msg.Round, Vote: msg.Vote,
	}); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if h > 0 {
		if err := k.noteSealedAnswer(ctx, msg.MinerId, uint64(h), msg.Vote); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}
	// A judgement revealed in time is a paid seat; an abstention is not (judge_pay.go).
	if err := k.noteJudgeSeat(ctx, msg.MinerId, msg.Vote); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		"verdict_revealed",
		sdk.NewAttribute("job_id", msg.JobId),
		sdk.NewAttribute("miner_id", msg.MinerId),
		sdk.NewAttribute("jury", msg.Jury.String()),
		sdk.NewAttribute("round", strconv.FormatUint(msg.Round, 10)),
		sdk.NewAttribute("vote", msg.Vote.String()),
	))
	return &types.MsgRevealVerdictResponse{}, nil
}

// requireOperator refuses an unknown miner and a signer that is not its operator.
func (k msgServer) requireOperator(ctx context.Context, creator, minerId string) error {
	miner, err := k.Miner.Get(ctx, minerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "unknown miner")
		}
		return errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if creator != miner.Operator {
		return errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only the miner's operator may vote for its seat")
	}
	return nil
}
