package keeper

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// jobExpiryBlocks is how long a job may sit unserved before its escrow returns to the client.
//
// It is the compiled default of `job_expiry_blocks`, selected when the parameter is
// 0 (`effectiveJobExpiry`, policy_params.go).
//
// 100_000 blocks is about 5.8 days at the target interval (5 s, x/chaintime), and equals the decided
// `job_expiry_blocks` of the mainnet table. The direction of the error matters more than the number:
// too short would claw back a job whose miner is merely slow, punishing an honest client and an honest
// miner at once, while too long only delays a refund that is certain. So it is generous on purpose.
//
// The number lives in types/params.go::JobExpiryFallbackBlocks, where Validate bounds
// `job_early_expiry_blocks` by the same effective expiry; reading it from there keeps the two equal.
const jobExpiryBlocks = int64(types.JobExpiryFallbackBlocks)

// Where the refund of an unserved job comes from: the `source` attribute of the `job_expired_refunded`
// event. The two exits share one refund (refundUnservedJob) and one event name, so a reader that counts
// refunds counts both; the attribute tells them apart.
const (
	refundSourceExpiry = "expiry" // the expiry pass of the EndBlocker, at job_expiry_blocks
	refundSourceEarly  = "early"  // the judgement of a MsgDeclareUnserved, at the end of its block
)

// The refusals of refundUnservedJob. Each caller decides what a refusal means for it.
var (
	errRefundNotHeld      = errors.New("the escrow is no longer held: something paid, refunded, disputed or resolved it")
	errRefundNoFee        = errors.New("the job holds no escrow (fee 0)")
	errRefundRefused      = errors.New("refund refused by the bank")
	errRefundNotPersisted = errors.New("the refunded job could not be persisted")
)

// declarationMaxPerBlock is how many declarations of MsgDeclareUnserved one end blocker judges, with the
// reasoning of jobExpiryMaxPerBlock: each costs a job read, a committee derivation, a bounded commit walk and
// at most one bank transfer, in a block nothing can interrupt. What does not fit stays booked and the next
// block judges it, in key order. A declaration costs its sender a transaction, so a backlog costs whoever
// builds it, and it only delays refunds: the expiry pass returns the same escrows on its own.
const declarationMaxPerBlock = 200

// jobExpiryRetryBlocks is how long before a failed refund is attempted again, about 83 minutes at the
// target interval. A bank refusal must not consume the appointment: dropping it would strand the money
// this file exists to return.
const jobExpiryRetryBlocks int64 = 1_000

// jobExpiryMaxPerBlock is how many escrows may be returned in a single block.
//
// The EndBlocker has no gas, so nothing else bounds this pass. The number is a rate rather than a
// limit: what does not fit is not dropped, it stays in the collection and the next block takes it,
// oldest first, so the cap only delays and never loses an escrow.
//
// The cap is justified by what it costs (a job read plus a bank transfer per entry, in a block
// nothing can interrupt), not by a gas ceiling: this chain has no per-block gas limit
// (`max_gas = -1`) and its validators run with `--minimum-gas-prices 0udndr`, so the only bound on
// a block is `max_bytes`.
const jobExpiryMaxPerBlock = 200

// revealMaxPerBlock is how many committee freezes may run in a single block, with the same reasoning.
// It matters more than it looks: the deferral in `abci.go` pushes a batch by a fixed stride, so every
// batch of the same residue class lands on the same height and merges. Without a cap the merged batch
// would grow without bound, the defect the expiry cap exists to prevent.
const revealMaxPerBlock = 200

// expireUnservedJob returns the client's escrow when nobody ever served the job, or when the service it
// got can no longer be settled.
//
// It refuses far more often than it refunds, and every refusal is deliberate:
//   - the job is gone: nothing to refund, the appointment is simply spent;
//   - the escrow is no longer held (escrowStillHeld): something paid, refunded, disputed or resolved it,
//     so settlement owns the money and this pass must not touch it;
//   - a commit exists that a settlement can still pay on (canStillSettle): the job was served and is
//     waiting to settle. The state can still read "open" at that moment, which is why the commit is
//     checked rather than trusting the state alone: refunding here would take the fee away from work
//     that was actually done. A commit that no settlement can ever pay on (another seat than the primary
//     in optimistic mode, or an incomplete committee in the other mode) does not hold the escrow: without
//     this, the fee stayed in the module for good.
//
// Best-effort like every other bank movement reached from the EndBlocker: a refusal is logged and
// rescheduled, never propagated. Returning an error here would abort the block, every validator would
// replay it and fail identically, and the chain would stop over one refund.
func (k Keeper) expireUnservedJob(ctx context.Context, jobId string, h int64) {
	log := sdk.UnwrapSDKContext(ctx).Logger()

	job, err := k.Job.Get(ctx, jobId)
	if err != nil {
		return // already gone: the appointment is spent, nothing is owed
	}
	if !escrowStillHeld(job.State) {
		return // it moved on; settlement owns the money from here
	}
	// Served? A commit is keyed "<jobId>__<minerId>" (commit_range.go), never by the bare jobId, and
	// CreateCommit refuses a JobId that carries no "__". A query on the bare key could never match, and
	// a job that had been served would be refunded to the client, taking the fee
	// away from work that was done. The bounded walk below is the same existence test the settlement
	// paths use, and it stops at the first key.
	// Served by whom? The prefix alone does not say, and any registered miner can write under it.
	// `CreateCommit` only checks that the signer is the operator of the miner it names
	// (msg_server_commit.go, "only the miner's operator may anchor its commit"); it never checks that
	// this miner was assigned to this job. A registered miner outside the committee could anchor
	// `<jobId>__<itsOwnId>` on somebody else's open job, this walk would see a key, `served` would be
	// true, and the expiry would hand the escrow back to nobody: the assigned committee never settles
	// (it never answered), and the client is never refunded. One registration and one gas fee would
	// freeze any open job's fee for good. The membership test below closes that: only a commit from a
	// miner the draw actually assigned counts as service.
	members, mErr := k.assignedCommittee(ctx, jobId, k.workCommitteeSize(ctx))
	if mErr != nil {
		// The committee is not derivable yet (deferred reveal pending) or the pool is unreadable. That
		// is an unknown on the criterion that decides where the money goes, and an unknown is neither
		// "served" nor "unserved": refuse and come back, like the store-failure branch below.
		log.Error("expireUnservedJob: assigned committee not derivable -> refusing to decide, rescheduled",
			"job_id", jobId, "err", mErr.Error())
		if sErr := k.PendingJobExpiry.Set(ctx, collections.Join(h+jobExpiryRetryBlocks, jobId)); sErr != nil {
			log.Error("expireUnservedJob: committee underivable and the retry could not be scheduled -> escrow unreachable",
				"job_id", jobId, "err", sErr.Error())
		}
		return
	}
	served, wErr := k.memberCommitted(ctx, jobId, members)
	if wErr != nil {
		// The store is unreadable on a criterion that decides where the money goes. No default is
		// supplied on a security check: an unknown is not "nobody served it". Refuse and retry.
		log.Error("expireUnservedJob: commit lookup failed -> refusing to refund, rescheduled",
			"job_id", jobId, "err", wErr.Error())
		if sErr := k.PendingJobExpiry.Set(ctx, collections.Join(h+jobExpiryRetryBlocks, jobId)); sErr != nil {
			log.Error("expireUnservedJob: commit lookup failed and the retry could not be scheduled -> escrow unreachable",
				"job_id", jobId, "err", sErr.Error())
		}
		return
	}
	if served {
		// A commit of the committee is service only if a settlement can still pay on it (canStillSettle).
		// Otherwise the escrow has no other way out: the job is refunded below like a job nobody served.
		// The commits stay stored, and nothing pays or slashes on a job whose escrow is returned.
		settleable, sErr := k.canStillSettle(ctx, job, members)
		if sErr != nil {
			// The criterion is unreadable: neither "settleable" nor "not". Refuse and come back.
			log.Error("expireUnservedJob: settlement criterion unreadable -> refusing to decide, rescheduled",
				"job_id", jobId, "err", sErr.Error())
			if rErr := k.PendingJobExpiry.Set(ctx, collections.Join(h+jobExpiryRetryBlocks, jobId)); rErr != nil {
				log.Error("expireUnservedJob: criterion unreadable and the retry could not be scheduled -> escrow unreachable",
					"job_id", jobId, "err", rErr.Error())
			}
			return
		}
		if settleable {
			// Served but not yet settled: the fee belongs to that work, not to a refund. It must not be
			// abandoned here either: returning outright drops the job out of the expiry queue for good, so
			// a committee that answered and then never settled would leave the escrow with no appointment
			// left to reclaim it. Come back later instead; if settlement happens meanwhile, the
			// `state != "open"` check above ends the cycle at the next visit.
			if rErr := k.PendingJobExpiry.Set(ctx, collections.Join(h+jobExpiryRetryBlocks, jobId)); rErr != nil {
				log.Error("expireUnservedJob: served-but-unsettled and the retry could not be scheduled -> escrow unreachable",
					"job_id", jobId, "err", rErr.Error())
			}
			return
		}
	}
	if job.Fee == 0 {
		return
	}

	refunded, rErr := k.refundUnservedAtomically(ctx, jobId, job, refundSourceExpiry)
	switch {
	case errors.Is(rErr, errRefundRefused), errors.Is(rErr, errRefundNotPersisted):
		// The bank refused (an unreadable client address, a module short of coins), or the marker could not
		// be written and the transfer was discarded with it. Nothing moved and the money is still owed, so
		// the appointment is renewed instead of being dropped.
		if err := k.PendingJobExpiry.Set(ctx, collections.Join(h+jobExpiryRetryBlocks, jobId)); err != nil {
			log.Error("expireUnservedJob: refund failed and the retry could not be scheduled -> escrow is now unreachable",
				"job_id", jobId, "fee", job.Fee, "err", err.Error())
			return
		}
		log.Error("expireUnservedJob: refund failed, nothing moved -> rescheduled, escrow still held",
			"job_id", jobId, "fee", job.Fee, "retry_at", h+jobExpiryRetryBlocks, "err", rErr.Error())
		return
	case rErr != nil:
		// Not reached: the state and the fee were checked above, on the same job. Spent, like a job that
		// moved on, since refundUnservedJob refused before moving anything.
		log.Error("expireUnservedJob: refund refused on a job checked refundable", "job_id", jobId, "err", rErr.Error())
		return
	}
	log.Info("expireUnservedJob: never served, or no longer settleable -> client escrow returned",
		"job_id", jobId, "client", job.Client, "refunded", refunded)
}

// memberCommitted reports whether a member of `members`, the job's work committee, has a commit on job
// `jobId`: the "served" criterion of both exits for an unserved escrow (expireUnservedJob and
// msg_server_declare_unserved.go). A commit is keyed "<jobId>__<minerId>" (commit_range.go); the walk visits
// the job's prefix only and stops at the first member. A commit from a miner outside the committee is not
// service, whatever its content: any registered miner can write under the prefix (see expireUnservedJob).
// A store it cannot read is an error, never "not served".
func (k Keeper) memberCommitted(ctx context.Context, jobId string, members map[string]bool) (bool, error) {
	served := false
	err := k.Commit.Walk(ctx, commitRange(jobId+"__"), func(key string, _ types.Commit) (bool, error) {
		// The key is "<jobId>__<minerId>"; the miner id is what follows the last separator, because a
		// jobId may itself contain one.
		if i := strings.LastIndex(key, "__"); i >= 0 && members[key[i+2:]] {
			served = true
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return false, err
	}
	return served, nil
}

// judgeDeclarations judges the declarations of MsgDeclareUnserved booked in PendingDeclaration, at most
// declarationMaxPerBlock of them, in the end blocker of height `h`, after every transaction of the block.
// Each judged entry is removed whatever the outcome: a refused declaration is not retried (its sender may
// declare again, and the expiry pass stays the backstop of every escrow). Only a store that cannot be walked
// or an entry that cannot be removed is returned; a judgement never halts the chain.
func (k Keeper) judgeDeclarations(ctx context.Context, h int64) error {
	var booked []string
	if err := k.PendingDeclaration.Walk(ctx, nil, func(jobId string) (bool, error) {
		booked = append(booked, jobId)
		return len(booked) >= declarationMaxPerBlock, nil
	}); err != nil {
		return err
	}
	for _, jobId := range booked {
		if err := k.PendingDeclaration.Remove(ctx, jobId); err != nil {
			return err
		}
		k.judgeDeclaration(ctx, jobId, h)
	}
	return nil
}

// judgeDeclaration re-judges one declaration with every criterion of the message
// (msg_server_declare_unserved.go::declarationAdmissible), now that the block's transactions have run: a
// member's commit, a settlement or a refund placed after the declaration in the same block wins. It then
// returns the escrow with the shared refund, source "early", in a context it discards on any failure.
// Best-effort like every bank movement of the end blocker: a refusal is logged, never returned.
func (k Keeper) judgeDeclaration(ctx context.Context, jobId string, h int64) {
	log := sdk.UnwrapSDKContext(ctx).Logger()
	if err := k.declarationAdmissible(ctx, jobId, h); err != nil {
		log.Info("judgeDeclaration: declaration refused at the end of the block", "job_id", jobId, "reason", err.Error())
		return
	}
	job, err := k.Job.Get(ctx, jobId)
	if err != nil {
		log.Error("judgeDeclaration: job unreadable after its judgement -> nothing moved", "job_id", jobId, "err", err.Error())
		return
	}
	refunded, err := k.refundUnservedAtomically(ctx, jobId, job, refundSourceEarly)
	if err != nil {
		log.Error("judgeDeclaration: refund failed, nothing moved -> the escrow waits for the expiry or a new declaration",
			"job_id", jobId, "fee", job.Fee, "err", err.Error())
		return
	}
	log.Info("judgeDeclaration: no committee member served the job -> client escrow returned",
		"job_id", jobId, "client", job.Client, "refunded", refunded)
}

// refundUnservedAtomically runs refundUnservedJob on a copy of `job` in a cached context, and writes the
// context back only when the transfer and the marker both succeeded: either the client is paid and the job
// reads "+expired+refunded", or nothing moved. Both end-blocker exits go through it (expireUnservedJob and
// judgeDeclaration); the end blocker has no transaction to undo a transfer whose marker failed, and a job
// paid back but still "open" could be refunded a second time, out of other clients' escrows.
func (k Keeper) refundUnservedAtomically(ctx context.Context, jobId string, job types.Job, source string) (uint64, error) {
	cache, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	refunded, err := k.refundUnservedJob(cache, jobId, &job, source)
	if err != nil {
		return 0, err
	}
	write()
	return refunded, nil
}

// refundUnservedJob returns the whole fee of job `jobId` to its client, marks the job "+expired+refunded" and
// emits `job_expired_refunded` with its `source`: the one refund of a job nobody served, shared by the expiry
// pass (expireUnservedJob, refundSourceExpiry) and the judgement of a declaration (judgeDeclaration,
// refundSourceEarly). `job` is the record the caller read; it is updated in place.
//
// The caller has decided that the job is unserved. This function re-checks only what makes a second refund
// impossible, whoever calls it: the escrow must still be held (escrowStillHeld) and the fee above 0. The
// marker it writes is one escrowStillHeld refuses and every payment path refuses (job_state.go), so a job
// refunded by one exit is refused by the other and pays nothing afterwards.
//
// The coins move first and the marker is written after, so a refused transfer writes nothing. A marker that
// cannot be written after the transfer leaves the coins moved in `ctx`: every caller runs it through
// refundUnservedAtomically, which discards that context on any returned error.
func (k Keeper) refundUnservedJob(ctx context.Context, jobId string, job *types.Job, source string) (uint64, error) {
	if !escrowStillHeld(job.State) {
		return 0, errRefundNotHeld
	}
	if job.Fee == 0 {
		return 0, errRefundNoFee
	}
	refunded := k.refundClient(ctx, job, job.Fee, job.Fee)
	if refunded == 0 {
		return 0, errRefundRefused
	}
	job.State += "+expired+refunded"
	if err := k.Job.Set(ctx, jobId, *job); err != nil {
		return refunded, errors.Join(errRefundNotPersisted, err)
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		"job_expired_refunded",
		sdk.NewAttribute("job_id", jobId),
		sdk.NewAttribute("client", job.Client),
		sdk.NewAttribute("refunded", strconv.FormatUint(refunded, 10)),
		sdk.NewAttribute("source", source),
	))
	return refunded, nil
}

// escrowStillHeld reports whether a job's state leaves its escrow in the module and owed to nobody yet: "open",
// or "open" with the verdict marker of the redundant settlement, "+finalized" (FinalizeJob) or "+verified"
// (VerifySemantic). Neither marker pays: Payout pays such a job once its committee is complete. FinalizeJob
// rules on a strict majority of the assigned committee, so two agreeing answers out of three finalize a job
// whose third member never answers; reading only "open" here took such a job out of the expiry for good, its
// escrow held with no appointment left (G8, follow-up s6). Every other state (paid, settled, refunded,
// disputed, resolved) is the settlement's. A list rather than a negation of the other markers: a state this
// pass does not know is left alone, never refunded.
func escrowStillHeld(state string) bool {
	switch state {
	case "open", "open+finalized", "open+verified":
		return true
	}
	return false
}

// canStillSettle reports whether a job that a member of its work committee (`members`) has committed on can
// still be settled, by the criterion of the settlement in force:
//   - optimistic mode (verification_mode 1): `msg_server_settle_semantic.go::settleOptimistic` pays the primary
//     (assignedCommittee(.,1)) on its own commit when the commit has the form of an embedding hash
//     (types/commit_result.go::ValidateCommitResult, G154), and on nothing else. That commit is the service; the
//     commit of another seat is not, and an unreadable primary commit can never be replaced, since commits are
//     immutable. A primary answer refused because the job's judge can no longer serve
//     (`job_models.go::judgeClosesAnswers`) leaves no such commit: the job cannot settle, and the expiry returns
//     the escrow to the client in full;
//   - otherwise (mode 0): nothing can settle since G154. The settlement by cosine is retired, and the raw one
//     (`Payout`, `SettlePay`, `FinalizeJob`) wants a strict majority of equal commits, which honest embedding
//     hashes, each naming its miner, never form (copies of one string posted by several accounts can, and are
//     not a service to wait for). Waiting would hold the escrow for ever; this pass runs only at or after the
//     job's expiry (policy_params.go::effectiveJobExpiry), and the escrow returns to the client.
//
// A state it cannot read is an error: the caller reschedules, it never guesses.
func (k Keeper) canStillSettle(ctx context.Context, job types.Job, members map[string]bool) (bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return false, err
	}
	if params.VerificationMode == 1 {
		prim, err := k.assignedCommittee(ctx, job.JobId, 1)
		if err != nil {
			return false, err
		}
		primId := ""
		for id := range prim {
			primId = id // assignedCommittee(.,1) yields at most one element
		}
		if primId == "" {
			return false, nil
		}
		c, err := k.Commit.Get(ctx, job.JobId+"__"+primId)
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return types.ValidateCommitResult(types.CommitKeyPrimary, c.ResultCommit) == nil, nil
	}
	return false, nil
}
