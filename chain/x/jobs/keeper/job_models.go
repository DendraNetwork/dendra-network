package keeper

import (
	"context"
	"errors"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// jobModels are the three models a job is frozen on at opening.
type jobModels struct {
	model, judge, embed string
}

func (jm jobModels) apply(job *types.Job) {
	job.ModelId, job.JudgeModelId, job.EmbedModelId = jm.model, jm.judge, jm.embed
}

// jobModelsOf reads back the models a job was frozen on.
func jobModelsOf(job types.Job) jobModels {
	return jobModels{model: job.ModelId, judge: job.JudgeModelId, embed: job.EmbedModelId}
}

// jobModelsFor reads the models job `jobId` was frozen on; a job that is not stored has none. Any other
// read error is returned: a draw does not guess which miners may serve.
func (k Keeper) jobModelsFor(ctx context.Context, jobId string) (jobModels, error) {
	job, err := k.Job.Get(ctx, jobId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return jobModels{}, nil
		}
		return jobModels{}, err
	}
	return jobModelsOf(job), nil
}

// servesWork reports whether miner m may be drawn to answer the job: it listed the job's model and its
// embedder at or before the pool anchor `freeze`. A job that names no model (registry not enforced)
// filters nothing; a job that names a model and no embedder admits nobody.
func (jm jobModels) servesWork(m types.Miner, freeze uint64) bool {
	if jm.model == "" {
		return true
	}
	return servesAt(m, jm.model, freeze) && servesAt(m, jm.embed, freeze)
}

// servesAudit reports whether miner m may sit on the job's audit jury: it listed the job's judge and
// its embedder at or before the pool anchor `freeze`. Same rule for a job that names no judge.
func (jm jobModels) servesAudit(m types.Miner, freeze uint64) bool {
	if jm.judge == "" {
		return true
	}
	return servesAt(m, jm.judge, freeze) && servesAt(m, jm.embed, freeze)
}

// effectiveMinModelPool: `min_model_pool`, 0 selecting one server.
func effectiveMinModelPool(p types.Params) int {
	if p.MinModelPool == 0 {
		return 1
	}
	if p.MinModelPool > 1<<31-1 {
		return 1<<31 - 1
	}
	return int(p.MinModelPool)
}

// jobModelsAt decides the models of a job opened with `modelId` and `fee`, at the job's pool anchor.
//
// One reference height serves the whole job: the anchor of the frozen pool (`frozenPoolAnchor`). The
// model is read there at opening, the draws filter the servers of the model there, and the commits are
// checked against it there, so a job opened before a sunset is served after it on the same model.
//
// Registry not enforced: `model_id` must be empty, so no client believes a model guaranteed that nothing
// applies; the job carries three empty ids, the behaviour of a chain without registry.
//
// Registry enforced: the model must be a text or image model usable at the anchor, the fee at least its
// `min_job_fee_udndr`, and a judge and an embedding model must be in force at the anchor, the judge still
// servable when the job opens (`servableModel`); the three ids are frozen on the job. Any missing piece
// refuses the opening, legibly, before the escrow is taken.
func (k msgServer) jobModelsAt(ctx context.Context, params types.Params, modelId string, fee, anchor uint64) (jobModels, error) {
	if !params.EnforceModelRegistry {
		if modelId != "" {
			return jobModels{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
				"model_id must be empty while the model registry is not enforced: nothing would apply it")
		}
		return jobModels{}, nil
	}
	if err := modelregistrytypes.ValidateModelId(modelId); err != nil {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "model_id required (model registry enforced): %s", err)
	}
	freeze := int64(anchor)
	m, ok := k.modelRegistryKeeper.UsableForJob(ctx, modelId, freeze)
	if !ok {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrUnauthorized,
			"model %q is not active at the job's anchor height %d", modelId, freeze)
	}
	if !modelregistrytypes.IsWorkKind(m.Kind) {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"model %q is a %s model: a job runs on a text or image model", modelId, m.Kind)
	}
	if fee < m.MinJobFeeUdndr {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInsufficientFee,
			"fee %d below the minimum job fee %d of model %q", fee, m.MinJobFeeUdndr, modelId)
	}
	judge, ok := k.modelRegistryKeeper.CurrentOfKind(ctx, modelregistrytypes.ModelKind_MODEL_KIND_JUDGE, freeze)
	if !ok {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"no judge model in force at the job's anchor height %d: the job could not be audited", freeze)
	}
	// The anchor is the block before this one, so a revocation recorded in this very block does not reach
	// it: the judge read there may already be revoked. No transaction meets such a judge: the authority of
	// `x/modelregistry/keeper/msg_server_model.go::msgServer.RevokeModel` is governance, whose messages run
	// in the x/gov EndBlocker after every transaction of the block, and an opening in a later block reads an
	// anchor at or after the revocation, where `CurrentOfKind` already skips the revoked judge. Two cases
	// remain, and the refusal is their defence: an opening that governance itself executes after the
	// revocation in the same EndBlocker (in the same proposal, or in one executed after it), and a
	// hand-written genesis imported at a height above 1 (`x/modelregistry/keeper/genesis.go::Keeper.InitGenesis`
	// checks the record heights only for an import at 0 or 1) whose judge carries a revocation height above
	// the new chain's heights. A job frozen on such a judge could take no verdict (`commitModelAllowed`) and,
	// under the optimistic settlement, no answer either (`judgeClosesAnswers`): its escrow would wait for the
	// expiry.
	if _, ok := k.servableModel(ctx, judge.Id); !ok {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"judge model %q, in force at the job's anchor height %d, can no longer serve (revoked): the job could not be audited", judge.Id, freeze)
	}
	embed, ok := k.modelRegistryKeeper.CurrentOfKind(ctx, modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING, freeze)
	if !ok {
		return jobModels{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"no embedding model in force at the job's anchor height %d: the answers could not be compared", freeze)
	}
	return jobModels{model: m.Id, judge: judge.Id, embed: embed.Id}, nil
}

// servableModel returns the record of `id` when a job already open on it may still be served: registered
// and never revoked. The job's activity is not read again at its anchor: `jobModelsAt` checked it when the
// job opened, and the anchor is re-armed at a genesis import (`genesis.go`, JobPoolFreezeHeight is not
// exported), where reading the model at it again would refuse a job opened before its model's sunset.
func (k Keeper) servableModel(ctx context.Context, id string) (modelregistrytypes.Model, bool) {
	m, ok := k.modelRegistryKeeper.GetModel(ctx, id)
	if !ok || m.RevokedHeight != 0 {
		return modelregistrytypes.Model{}, false
	}
	return m, true
}

// judgeClosesAnswers reports whether the judge `job` was frozen on closes it to answers and re-inferences,
// the registry being enforced (the callers check it). Under the optimistic settlement (verification_mode 1)
// the primary is paid on its own answer, and only an audit checks that answer. Once the judge can no longer
// serve (`servableModel`: revoked or gone), no jury of it can rule on that audit; the audit of a revoked
// judge is judged again by the judge in force, or closes as never audited, the held pay released to the
// primary (`audit_judge_revoked.go::rejudgeRevokedAudit`, `closeUnjudged`). An answer given after that point
// would be paid unchecked, so none is taken; a re-inference would serve an audit its jury no longer decides.
// A rejudge freezes the job on the judge in force, which serves: the answers are no longer closed by it.
// Under the redundant settlement the committee's answers are compared with each other, and the judge's
// revocation closes nothing.
func (k Keeper) judgeClosesAnswers(ctx context.Context, params types.Params, job types.Job) bool {
	if params.VerificationMode != 1 {
		return false
	}
	_, ok := k.servableModel(ctx, job.JudgeModelId)
	return !ok
}

// answersClosed reports whether no answer can be committed on `job` any more: the rule `commitModelAllowed`
// applies to an answer or a re-inference key, read without a commit. While the registry is enforced, a job
// that names no model, or whose model can no longer serve (`servableModel`: revoked or gone), takes no
// answer, and neither does a job whose judge closes it under the optimistic settlement
// (`judgeClosesAnswers`). While it is not, every answer is accepted, so nothing is closed. The expiry no longer
// reads it (G8, follow-up s6): at a job's expiry an incomplete committee is refunded whether answers are
// closed or not (`job_expiry.go::canStillSettle`). It is kept as the statement its test reads; removing it
// goes with the citations of the G8 sheet.
func (k Keeper) answersClosed(ctx context.Context, params types.Params, job types.Job) bool {
	if !params.EnforceModelRegistry {
		return false
	}
	if job.ModelId == "" {
		return true
	}
	if _, ok := k.servableModel(ctx, job.ModelId); !ok {
		return true
	}
	return k.judgeClosesAnswers(ctx, params, job)
}

// commitModelAllowed checks the model a commit names, while the registry is enforced. The genre of the
// key decides the model expected (`types.ParseCommitKey`, never the free-form `kind` of the message):
//   - an answer (`<job>__<miner>`) or a re-inference (`<job>__redo__<miner>`) names the job's model, and
//     under the optimistic settlement it also needs the job's judge (`judgeClosesAnswers`);
//   - a verdict (`<job>__verdict__<miner>`, `<job>__redo__verdict__<miner>`) names the job's judge;
//   - an epoch marker names no job: its model must be a judge model active at the current height.
//
// A job model must still be registered and never revoked (`servableModel`): opening established that it
// was usable at the job's anchor, a sunset never reaches a job already open, a revocation does. The
// anchor is not read again, since a genesis import re-arms it. A job opened while the registry was not
// enforced names no model, and is not served once it is enforced: it ends by expiry. Under the optimistic
// settlement (verification_mode 1 in `params`, the module parameters the caller already read), an answer
// or a re-inference on a job whose judge can no longer serve is refused as well: no audit could check
// it, and the primary would be paid for it unchecked. In every case `weights_hash` must be the sha256 of
// one of the model's weights or adapter artifacts, and `config_hash` must be exactly the digest of the
// model's compute configuration (`modelregistrytypes.ComputeConfig.Digest`, 64 lowercase hex digits): the
// judge's for a verdict or an epoch marker, the job model's otherwise. A refused commit is not stored, so
// nothing is paid for it, and a job whose committee was refused ends by expiry with its escrow returned
// to the client.
func (k msgServer) commitModelAllowed(ctx context.Context, params types.Params, parsed types.ParsedCommitKey, modelId, weightsHash, configHash string) error {
	if strings.TrimSpace(modelId) == "" {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "model_id required (model registry enforced)")
	}
	if strings.TrimSpace(weightsHash) == "" {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "weights_hash required (model registry enforced)")
	}
	if strings.TrimSpace(configHash) == "" {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "config_hash required (model registry enforced)")
	}
	var model modelregistrytypes.Model
	if parsed.Kind == types.CommitKeyEpochMarker {
		m, ok := k.modelRegistryKeeper.IsActiveAt(ctx, modelId, sdk.UnwrapSDKContext(ctx).BlockHeight())
		if !ok {
			return errorsmod.Wrap(sdkerrors.ErrUnauthorized, "model not registered or inactive")
		}
		if m.Kind != modelregistrytypes.ModelKind_MODEL_KIND_JUDGE {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "an epoch marker names a judge model, %q is a %s model", modelId, m.Kind)
		}
		model = m
	} else {
		job, err := k.Job.Get(ctx, parsed.JobId)
		if err != nil {
			return errorsmod.Wrap(sdkerrors.ErrLogic, "job unreadable: its models cannot be checked (fail-closed refusal)")
		}
		jm := jobModelsOf(job)
		want, role := jm.model, "model"
		if parsed.Kind == types.CommitKeyVerdict || parsed.Kind == types.CommitKeyRedoVerdict {
			want, role = jm.judge, "judge"
		}
		if want == "" {
			return errorsmod.Wrap(sdkerrors.ErrUnauthorized,
				"this job was opened while the model registry was not enforced: it names no model and cannot be served now")
		}
		if modelId != want {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "the commit names model %q, the job's %s is %q", modelId, role, want)
		}
		m, ok := k.servableModel(ctx, want)
		if !ok {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "model %q can no longer serve this job (revoked)", want)
		}
		if (parsed.Kind == types.CommitKeyPrimary || parsed.Kind == types.CommitKeyRedo) && k.judgeClosesAnswers(ctx, params, job) {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized,
				"the job's judge %q can no longer serve (revoked): no audit could check this answer", jm.judge)
		}
		model = m
	}
	// model_id <-> artifact binding. It binds the declaration to an artifact; it is not a proof of
	// execution, and the optimistic, statistical model is the accepted trade-off for consumer GPUs.
	if !model.WeightsMatch(weightsHash) {
		return errorsmod.Wrap(sdkerrors.ErrUnauthorized, "weights_hash does not match the weights registered for this model_id")
	}
	// The same binding for the compute configuration, which replays and fingerprints depend on: a commit
	// that declares another engine, cache, slot count or context is not a commit on the registered model.
	// Like the weights binding, it checks a declaration, not the run.
	if configHash != model.Compute.Digest() {
		return errorsmod.Wrap(sdkerrors.ErrUnauthorized, "config_hash does not match the compute configuration registered for this model_id")
	}
	return nil
}
