package keeper

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// maxCommitPayload bounds `result_commit` and `prompt_commit` on every genre of key. It was derived from the
// embedding a primary commit carried until G154: 384 values, each at most len("-1048576") = 8 bytes, separated by
// 383 commas. A primary now carries a 64-digit hash and a redo verdict one byte (types/commit_result.go), but an
// audit verdict, an epoch marker and `prompt_commit` keep only this bound, so it keeps its value: G154 tightens the
// genres it names and no other.
const maxCommitPayload = 384*len("-1048576") + (384 - 1)

// `kind` is a free-form label the sender supplies and that no on-chain decision reads (its only
// non-generated use is the write below). It is bounded rather than validated for that reason: an
// enum here would be a rule nothing enforces, while a bound stops the field from being a place to
// park bytes. The longest value the shipped code emits is "revealmark" (10).
const maxCommitKind = 32

// maxCommitWeightsHash is derived from the algorithm the field names. `weights_hash` exists to be
// compared, case-insensitively, with the registry's `weights_sha256`, and a SHA-256 written in hex is
// exactly `2 * sha256.Size` characters. Anything longer cannot match any anchor this chain stores, so
// accepting it only buys permanent bytes.
const maxCommitWeightsHash = 2 * sha256.Size

// maxCommitModelId is the registry's own bound on a model id.
const maxCommitModelId = modelregistrytypes.MaxModelIdLen

// maxCommitConfigHash is derived the same way as maxCommitWeightsHash: `config_hash` is compared with
// `x/modelregistry/types/model.go::ComputeConfig.Digest`, a SHA-256 written in 64 lowercase hex digits.
const maxCommitConfigHash = 2 * sha256.Size

// CreateCommit anchors a miner's commit. H1, signature binding (anti-impersonation): a commit key is
// "<jobId>__<minerId>", and only the miner's operator (the tx signer) may anchor that miner's commit.
// Otherwise anyone could anchor a proof in someone else's name and skew the verdict. Combined with L5
// (each miner has its own key), this locks down the identity of the proofs.
func (k msgServer) CreateCommit(ctx context.Context, msg *types.MsgCreateCommit) (*types.MsgCreateCommitResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid address: %s", err))
	}

	// 1) Decompose the key once, through the shared derivation.
	//
	// This used to be a local `LastIndex("__")`, while `commitProvesAssignedWork` held a second,
	// different one that also trimmed the `__verdict` / `__redo` roles. Two derivations for one key
	// shape stayed harmless while neither refused anything; the guard below refuses, so they must
	// agree. `types.ParseCommitKey` is now the only place that knows the shapes.
	parsed, pok := types.ParseCommitKey(msg.JobId)
	if !pok {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"invalid commit key: expected \"<jobId>__<minerId>\", a role variant of it, or an epoch marker")
	}
	minerId := parsed.MinerId

	// H6 (deferred reveal): if this job's committee is not revealed yet (beacon present but seed
	// empty), refuse the commit; otherwise assignedCommittee would fall back on a grindable seed.
	// It is read on the derived job id: with the old `key[:idx]` a verdict key looked up
	// `Beacon["<job>__verdict"]`, which never exists, so this check silently never applied to them.
	if parsed.JobScoped() {
		if b, berr := k.Beacon.Get(ctx, parsed.JobId); berr == nil && b.Seed == "" {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
				"committee not revealed yet (deferred reveal): retry after the reveal block")
		}
	}

	// 1bis) The job named by the key must exist.
	//
	// Without this, any registered miner writes a permanent entry under a jobId no job ever opened:
	// `UpdateCommit`/`DeleteCommit` are neutralised and the overwrite guard below refuses to replace
	// it, so the key is occupied for the life of the chain, at no cost to the writer beyond gas
	// (there is no custom ante handler, and no ValidateBasic anywhere in this module).
	//
	// It is deliberately gated on `JobScoped()`. The epoch marker `e<N>__reveals__<minerId>` is a
	// legitimate commit that names no job (produced by the reveal worker, armed by default).
	// Requiring a job for it would refuse every marker, at every epoch, on every judge node, cutting
	// the audit layer with the guard meant to protect it.
	//
	// Fail closed: a store that cannot answer is not an authorisation. `Has` returning an error means
	// the chain's state is unknown, and an unknown value on a security check is a refusal.
	if parsed.JobScoped() {
		known, jerr := k.Job.Has(ctx, parsed.JobId)
		if jerr != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic,
				"job existence unreadable: the commit cannot be evaluated (fail-closed refusal)")
		}
		if !known {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound,
				"no job with this id: a commit cannot be anchored under a job that was never opened")
		}
	}

	// 1ter) Length bounds, derived rather than chosen.
	//
	// Nothing bounded these fields, so a single transaction could carry roughly a mebibyte of
	// permanent state (the consensus engine's default MaxTxBytes was the only limit). The bound is
	// maxCommitPayload; the form of each genre is checked after the answer hash (ValidateCommitResult).
	if len(msg.ResultCommit) > maxCommitPayload {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "result_commit too long")
	}
	if len(msg.PromptCommit) > maxCommitPayload {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "prompt_commit too long")
	}
	if len(msg.Kind) > maxCommitKind {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "kind too long")
	}
	// The two model-registry fields need the same bound as the payload above.
	// That bound exists because a single transaction could otherwise carry roughly a mebibyte of
	// permanent state, and `model_id` and `weights_hash` are stored by the same write. Without this
	// check, a commit carrying 1 MiB in each field is accepted and stored, 2 MiB of state from one
	// transaction, on a chain whose block carries no gas limit and whose validators run at a zero
	// minimum gas price. It cannot be reclaimed either: `DeleteCommit` refuses by
	// design ("immutable commit (H1): deletion is forbidden (tally evasion)"), so the bytes stay for
	// the life of the chain.
	if len(msg.ModelId) > maxCommitModelId {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "model_id too long")
	}
	if len(msg.WeightsHash) > maxCommitWeightsHash {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "weights_hash too long")
	}
	// `config_hash` is not stored, but it rides in every commit transaction of every block: bounded too,
	// whether the registry is enforced or not.
	if len(msg.ConfigHash) > maxCommitConfigHash {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "config_hash too long")
	}
	// 2) the miner must exist, and the signer must be its operator
	miner, err := k.Miner.Get(ctx, minerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "unknown miner for this commit")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Creator != miner.Operator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized,
			"only the miner's operator may anchor its commit")
	}

	// 3) refuse to overwrite an existing commit
	ok, err := k.Commit.Has(ctx, msg.JobId)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	} else if ok {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "index already set")
	}

	// If the model registry is enforced (governance parameter, off by default), the model a commit names
	// must be the one its job was frozen on, for its role, served with its registered weights and compute
	// configuration (`job_models.go::commitModelAllowed`). Off keeps a devnet without registered models
	// working, and `weights_hash` and `config_hash` are then ignored.
	//
	// Fail closed: on a security check, a params read that fails does not mean "registry disarmed";
	// it means the state of the chain is unknown. A `perr == nil &&` turned that ignorance into an
	// authorisation in the attacker's favour, since the commit then passed with no model_id <->
	// artifact binding at all. Absence must be an error, never a pass.
	params, perr := k.Params.Get(ctx)
	if perr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic,
			"module parameters unreadable: the model registry cannot be evaluated (fail-closed refusal)")
	}
	// Epoch 16: on a sealed jury a vote travels sealed (MsgSealVerdict, then MsgRevealVerdict) and never
	// in the open. A verdict in the open is public the moment it lands, so any juror could copy the
	// majority; a redo verdict in the open likewise (the re-commit is retired, G154). The mode belongs to the jury,
	// fixed at its anchor (audit_round.go): the refusal reads the jury's clock, not the live switch, so a
	// jury anchored in the open before a vote arms sealed_verdicts keeps voting in the open to its end.
	if parsed.Kind == types.CommitKeyVerdict || parsed.Kind == types.CommitKeyRedo || parsed.Kind == types.CommitKeyRedoVerdict {
		juryKey := parsed.JobId
		if parsed.Kind != types.CommitKeyVerdict {
			juryKey = redoAnchorKey(parsed.JobId)
		}
		_, sealedJury, sErr := k.sealedRound(ctx, juryKey)
		if sErr != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "the jury's clock is unreadable (fail-closed refusal)")
		}
		if sealedJury {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
				"this jury votes sealed: jury votes go through MsgSealVerdict and MsgRevealVerdict, not in the open")
		}
	}
	// The kit floor applies to every commit (answers, verdicts, markers), at the height of the commit.
	if err := kitFloorAllows(params, uint64(sdk.UnwrapSDKContext(ctx).BlockHeight()), msg.KitVersion); err != nil {
		return nil, errorsmod.Wrap(err, "this commit is refused, update the kit")
	}
	// The answer hash (F15), by the genre of the key: required on a primary commit, refused on any other. It comes
	// after the operator, the overwrite and the kit floor, so that a stranger reads that it is not the operator, and a
	// kit from before F15 reads "update the kit" only when the kit floor in force at this height
	// (kit_floor.go::kitFloorAt) is above the kit_version the commit declares. Under a floor of 0, the default
	// (types/params.go::DefaultParams), or a floor at or below that kit_version, the same commit reads "answer_hash
	// missing". Nothing is written before it, so the order decides no acceptance.
	if err := commitAnswerHashAllowed(parsed.Kind, msg.AnswerHash); err != nil {
		return nil, err
	}
	// G154: the rule of `result_commit` by the genre of the key (types/commit_result.go::ValidateCommitResult), the
	// one the genesis import applies too. A primary carries the embedding hash, never the embedding; a re-commit is
	// retired; a redo verdict is "0" or "1". After the answer hash, so that a kit from before F15 reads that first.
	if err := types.ValidateCommitResult(parsed.Kind, msg.ResultCommit); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	if params.EnforceModelRegistry {
		if err := k.commitModelAllowed(ctx, params, parsed, msg.ModelId, msg.WeightsHash, msg.ConfigHash); err != nil {
			return nil, err
		}
	}

	commit := types.Commit{
		Creator:      msg.Creator,
		JobId:        msg.JobId,
		PromptCommit: msg.PromptCommit,
		ResultCommit: msg.ResultCommit,
		Kind:         msg.Kind,
		ModelId:      msg.ModelId,
		WeightsHash:  msg.WeightsHash,
		AnswerHash:   msg.AnswerHash,
	}
	if err := k.Commit.Set(ctx, commit.JobId, commit); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// Proof of vitality. Anchoring a commit is the only act that demonstrates a miner
	// produces: it is signed by its operator and carries a result. The last occurrence is dated,
	// which distinguishes a live miner from a registered, silent identity. Without this date,
	// "registered" was the only known quality of a miner, bought once for `min_stake`, which was
	// enough to occupy jury seats without ever voting. It is written for every commit, audit
	// verdicts included, since judging is production.
	//
	// Vitality must not be self-issued. `CreateCommit` alone requires neither that the miner be
	// assigned to the job nor that it was drawn onto the committee. Checking only that the job exists
	// (`Job.Has`) is not enough: `create-commit "<REAL_jobId>__<mSybil>"` still manufactured fresh
	// vitality for the price of gas, hence a permanent juror seat and immunity from eviction. The
	// missing proof of assignment is membership in the drawn committee, which
	// `commitProvesAssignedWork` checks (the union of primary, audit and redo roles, see
	// miner_vitality.go). Re-adjudication (`__redo__`) counts as production too; trimming only the
	// `__verdict` suffix missed it, so dedicated jurors lost their vitality and the pool shrank
	// towards nothing.
	//
	// Only the writing of the date is gated, never the commit itself: no existing path breaks, and
	// the guard is not punitive, since an unproven miner regains its vitality on its next assigned
	// commit.
	if h := sdk.UnwrapSDKContext(ctx).BlockHeight(); h > 0 {
		proves, pErr := k.commitProvesAssignedWork(ctx, msg.JobId, minerId)
		if pErr != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, pErr.Error())
		}
		if proves {
			if err := k.MinerLastCommitHeight.Set(ctx, minerId, uint64(h)); err != nil {
				return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
			}
		}
	}
	// Epoch 15: a juror's answer is dated and its missed draws cleared when the key is the
	// answer of a seat this job's anchored juries give the miner (judge.go::juryAnswer, the definition
	// the conclusion reads again). The membership is read from the anchors, which the conclusion
	// purges, so a verdict posted after the conclusion moves nothing.
	if err := k.noteJudgeAnswer(ctx, parsed, commit.ResultCommit, uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgCreateCommitResponse{}, nil
}

// commitAnswerHashAllowed applies the rule of `answer_hash` (F15) to a commit message: required on a primary commit,
// refused on any other genre of key. The rule itself is `x/jobs/types/commit_answer_hash.go::ValidateCommitAnswerHash`,
// which the genesis import applies too (`types.GenesisState.Validate`): one rule for both paths that write a commit,
// so that a genesis cannot hold a commit this handler refuses. Here a refusal is an invalid request.
func commitAnswerHashAllowed(kind types.CommitKeyKind, h string) error {
	if err := types.ValidateCommitAnswerHash(kind, h); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	return nil
}

// Neutralised: an anchored commit is immutable, which is the foundation of H1. Otherwise an operator
// watches everyone else's public commits, then rewrites its own to align with the majority (escaping
// the slash) or deletes it to vanish from the tally, making the on-chain verdict forgeable at will.
// Only `CreateCommit` anchors, once, signed by the operator. Any correction goes through a
// governance-gated dispute.
func (k msgServer) UpdateCommit(ctx context.Context, msg *types.MsgUpdateCommit) (*types.MsgUpdateCommitResponse, error) {
	return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "immutable commit (H1): an anchored result cannot be rewritten")
}

func (k msgServer) DeleteCommit(ctx context.Context, msg *types.MsgDeleteCommit) (*types.MsgDeleteCommitResponse, error) {
	return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "immutable commit (H1): deletion is forbidden (tally evasion)")
}
