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

// Sealed juries (consensus epoch 16): the phase clock and its reads.
//
// A jury is sealed when it has a round entry (`VerdictRounds[juryKey]`), written when the jury is
// anchored with `sealed_verdicts` armed. The mode is a property of the jury, fixed at its anchor and
// never re-read from the params: a jury opened sealed is tallied on its reveals to the end, and a
// jury opened unsealed keeps the epoch 15 rules to the end, whatever governance does in between. A
// switch read at tally time would let a vote change the rules of an audit already under way.
//
// Phases, in block heights, with `a` the anchor height:
//
//	commit:  a < h <= commit_end      MsgSealVerdict accepted
//	reveal:  commit_end < h <= reveal_end   MsgRevealVerdict accepted
//
// The EndBlocker of `reveal_end` runs after the transactions of that block, so a reveal included at
// `reveal_end` is counted.

// sealedRound returns the phase clock of a jury. ok=false: the jury is in the open (no round entry). An
// error is a store that could not answer, which the callers treat as a refusal, never as "in clear".
func (k Keeper) sealedRound(ctx context.Context, juryKey string) (types.VerdictRound, bool, error) {
	r, err := k.VerdictRounds.Get(ctx, juryKey)
	if errors.Is(err, collections.ErrNotFound) {
		return types.VerdictRound{}, false, nil
	}
	if err != nil {
		return types.VerdictRound{}, false, err
	}
	return r, true, nil
}

// openSealedRound writes round 1 of a jury anchored at height `h`, with the rules of the jury copied
// from the params, and books the end of its commit phase when a replacement round is allowed.
// Validate guarantees both phases are above 0 and at most 2^32 blocks when `sealed_verdicts` is
// armed, so the sums fit an int64.
func (k Keeper) openSealedRound(ctx context.Context, juryKey string, h int64, p types.Params) (types.VerdictRound, error) {
	commitEnd := h + int64(p.VerdictCommitBlocks)
	r := types.VerdictRound{
		JuryKey:      juryKey,
		Round:        1,
		CommitEnd:    commitEnd,
		RevealEnd:    commitEnd + int64(p.VerdictRevealBlocks),
		MaxRounds:    p.AuditMaxRounds,
		CommitBlocks: p.VerdictCommitBlocks,
		RevealBlocks: p.VerdictRevealBlocks,
	}
	if err := k.VerdictRounds.Set(ctx, juryKey, r); err != nil {
		return r, err
	}
	// Under the judge rules the commit phase of an audit jury is booked even when no round may replace it, so
	// that its mute seats are billed when it ends (judge_rules.go::bookCommitPhase).
	if err := k.bookCommitPhase(ctx, r, juryKey); err != nil {
		return r, err
	}
	return r, nil
}

// auditRoundDomain separates a replacement draw from the first draw of the same jury, and the round
// number separates two replacements: knowing one draw must never give another.
const auditRoundDomain = "dendra/audit-round/v1|"

// runVerdictPhases closes the commit phases due at `h`, bounded and draining like the other passes
// of the EndBlocker (every due height, oldest first, `auditMaxPerBlock` per block).
func (k Keeper) runVerdictPhases(ctx context.Context, h int64, seed string) error {
	var due []collections.Pair[int64, string]
	if err := k.PendingVerdictPhase.Walk(ctx,
		new(collections.Range[collections.Pair[int64, string]]).
			EndExclusive(collections.PairPrefix[int64, string](h+1)),
		func(key collections.Pair[int64, string]) (bool, error) {
			due = append(due, key)
			return len(due) >= auditMaxPerBlock, nil
		}); err != nil {
		return err
	}
	for _, key := range due {
		if err := k.PendingVerdictPhase.Remove(ctx, key); err != nil {
			return err
		}
		if err := k.endCommitPhase(ctx, h, key.K1(), key.K2(), seed); err != nil {
			return err
		}
	}
	return nil
}

// closeCommitPhase checks a sealed audit jury at the end of its commit phase (G58, wave 2).
//
// The bar does not move: a jury whose seals are below ⌈2/3⌉ of its seats (and the governed floor,
// `auditRelativeBar`) cannot conclude, whatever the seals say. Rather than wait for an unwind, the
// seats that did not seal are billed now and replaced by a fresh draw from the same candidates, and
// a new commit phase opens for the replacements only. The seals already made stay. Nothing has been
// revealed yet, so a replacement has nothing to copy; that is why a round never opens after a reveal.
//
// Removing the mute seats from the denominator would have been cheaper, and it is refused: an
// attacker always answers, so retiring a share q of honest mute seats lowers the stake it needs from
// 2/3 to 2(1-q)/(3-2q). Replacing them instead keeps the denominator a full jury. The cost of one
// replacement round, at the measured mute share q = 0.15: the attacker's share of the seats after
// replacement is s(1 + q - qs), so the stake it needs for two thirds of the seats goes from about
// 67 % to about 63 %. That is the price of the liveness, and `audit_max_rounds` = 1 refuses it.
//
// Only a seat that is replaced leaves. With fewer free candidates than mute seats, the mute seats left
// unreplaced stay on the jury, may still seal in the new round, and are billed if they do not, at the
// conclusion (under the judge rules, when that round's phase ends): the jury keeps its size and its bar.
//
// Nothing happens when: the entry is stale (the clock moved) or drained after its height, the jury is in its last round, it is
// not an audit jury (the redo jury is not replaced), the job is resolved, the job's judge model is
// revoked while the registry is enforced (no seat may seal, so none is billed and a replacement could
// not seal either; the deadline judges the audit again by the judge in force or closes it as never
// audited, audit_judge_revoked.go), the seals
// reach the bar, no seat is mute, the seed is not decentralised (a proposer must not choose the
// replacements, the rule `runOptimisticAudit` applies to the first draw), or no candidate is left.
func (k Keeper) closeCommitPhase(ctx context.Context, h, at int64, juryKey, seed string) error {
	round, sealed, err := k.sealedRound(ctx, juryKey)
	if err != nil {
		return err
	}
	// A close drained after its own height (more phases due at `at` than one block treats) opens nothing:
	// the reveal phase began at at+1, and a vote may already be public.
	if !sealed || round.CommitEnd != at || h > at || round.Round >= round.MaxRounds {
		return nil
	}
	if baseJobIdFromCommitteeKey(juryKey) != juryKey {
		return nil
	}
	jobId := juryKey
	job, err := k.Job.Get(ctx, jobId)
	if err != nil || jobIsResolved(job.State) {
		return nil
	}
	p, err := k.Params.Get(ctx)
	if err != nil || k.judgeRevoked(ctx, p, job) {
		return nil
	}
	seats := k.anchoredSeats(ctx, jobId)
	var keep, mute []string
	registered, sealedRegistered := 0, 0
	for _, mid := range seats {
		has, hErr := k.VerdictSeals.Has(ctx, collections.Join(jobId, mid))
		if hErr != nil {
			return hErr
		}
		isMiner, mErr := k.Miner.Has(ctx, mid)
		if mErr != nil {
			return mErr
		}
		if isMiner {
			registered++
		}
		if has {
			keep = append(keep, mid)
			if isMiner {
				sealedRegistered++
			}
		} else {
			mute = append(mute, mid)
		}
	}
	if sealedRegistered >= auditRelativeBar(p, registered) || len(mute) == 0 {
		return nil
	}
	if _, decentralized := k.committeeBaseSeedSourced(ctx, seed); !decentralized && p.CommitteeSeedSource == 1 {
		sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("audit_round_skipped",
			sdk.NewAttribute("job_id", jobId),
			sdk.NewAttribute("reason", "seed is not decentralized"),
		))
		return nil
	}
	cands, _, err := k.auditJudgeCandidates(ctx, jobId, job.MinerId, job.Disputer)
	if err != nil {
		// A candidate set that cannot be built (a job with no frozen pool) skips the replacement and
		// never stops the block: the jury keeps its seats and votes as it is.
		sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("audit_round_skipped",
			sdk.NewAttribute("job_id", jobId),
			sdk.NewAttribute("reason", err.Error()),
		))
		return nil
	}
	excluded := make(map[string]bool, len(seats)+len(round.Retired))
	for _, mid := range seats {
		excluded[mid] = true
	}
	for _, mid := range round.Retired {
		excluded[mid] = true
	}
	free := cands[:0:0]
	for _, c := range cands {
		if !excluded[c.id] {
			free = append(free, c)
		}
	}
	next := round.Round + 1
	fresh := drawMembersWithDomain(auditRoundDomain+strconv.FormatUint(next, 10)+"|", seed, jobId, free, len(mute))
	if len(fresh) == 0 {
		return nil
	}
	// One mute seat leaves per replacement, the first ones in anchored order; the others stay seated.
	fresh = fresh[:min(len(fresh), len(mute))] // a draw never returns more than asked; kept explicit
	replaced := mute[:len(fresh)]
	leaving := make(map[string]bool, len(replaced))
	for _, mid := range replaced {
		leaving[mid] = true
	}
	// Billed before they leave: the conclusion reads the anchored seats only, so it will not see them.
	onRedo := map[string]bool{}
	for _, mid := range k.anchoredSeats(ctx, redoAnchorKey(jobId)) {
		onRedo[mid] = true
	}
	for _, mid := range replaced {
		k.billUnansweredSeat(ctx, jobId, mid, true, onRedo[mid])
	}
	members := make([]string, 0, len(seats))
	for _, mid := range seats {
		if !leaving[mid] {
			members = append(members, mid)
		}
	}
	members = append(members, fresh...)
	// The anchor date stays the jury's: the lock counter dates the jury, and the seats kept were
	// drawn then.
	if err := k.AuditCommittee.Set(ctx, jobId, strings.Join(members, ",")); err != nil {
		return err
	}
	// The replacements weigh what they weigh now, at their seating; the seats kept keep the weight of the
	// draw (stake.go::recordSeatWeights), so a stake raised since then buys nothing.
	if err := k.recordSeatWeights(ctx, jobId, strings.Join(fresh, ",")); err != nil {
		return err
	}
	oldReveal := round.RevealEnd
	round.Round = next
	round.Retired = append(round.Retired, replaced...)
	round.CommitEnd = h + int64(round.CommitBlocks)
	round.RevealEnd = round.CommitEnd + int64(round.RevealBlocks)
	if err := k.VerdictRounds.Set(ctx, jobId, round); err != nil {
		return err
	}
	if err := k.PendingAuditResolve.Remove(ctx, collections.Join(oldReveal, jobId)); err != nil {
		return err
	}
	if err := k.PendingAuditResolve.Set(ctx, collections.Join(round.RevealEnd, jobId)); err != nil {
		return err
	}
	if err := k.bookCommitPhase(ctx, round, jobId); err != nil {
		return err
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("audit_round_opened",
		sdk.NewAttribute("job_id", jobId),
		sdk.NewAttribute("round", strconv.FormatUint(round.Round, 10)),
		sdk.NewAttribute("committee", strings.Join(members, ",")),
		sdk.NewAttribute("replacements", strings.Join(fresh, ",")),
		sdk.NewAttribute("retired", strings.Join(replaced, ",")),
		sdk.NewAttribute("commit_end", strconv.FormatInt(round.CommitEnd, 10)),
		sdk.NewAttribute("reveal_end", strconv.FormatInt(round.RevealEnd, 10)),
	))
	return nil
}

// sealedJuryFinal reports whether the reveals of a sealed jury can no longer change: either every
// seal is opened after the commit phase (no seal can be added any more, so the outcome is fixed), or
// the reveal phase is over. `inEndBlock` says which side of the block's transactions the caller
// stands on: an EndBlocker at `reveal_end` has seen every reveal of that block, a transaction at
// `reveal_end` has not. A jury in the open is always final for this purpose (its rules are the epoch 15
// ones). An unreadable store is not final: nothing concludes on a state it cannot see.
func (k Keeper) sealedJuryFinal(ctx context.Context, juryKey string, h int64, inEndBlock bool) (final bool, round types.VerdictRound, sealed bool, err error) {
	round, sealed, err = k.sealedRound(ctx, juryKey)
	if err != nil {
		return false, round, false, err
	}
	if !sealed {
		return true, round, false, nil
	}
	if h > round.RevealEnd || (inEndBlock && h == round.RevealEnd) {
		return true, round, true, nil
	}
	if h <= round.CommitEnd {
		return false, round, true, nil
	}
	all, err := k.everySealRevealed(ctx, juryKey)
	if err != nil {
		return false, round, true, err
	}
	return all, round, true, nil
}

// everySealRevealed reports whether every seal of a jury has its reveal. Vacuously true with no seal.
func (k Keeper) everySealRevealed(ctx context.Context, juryKey string) (bool, error) {
	all := true
	err := k.VerdictSeals.Walk(ctx, collections.NewPrefixedPairRange[string, string](juryKey),
		func(key collections.Pair[string, string], _ types.VerdictSeal) (bool, error) {
			has, hErr := k.VerdictReveals.Has(ctx, key)
			if hErr != nil {
				return true, hErr
			}
			if !has {
				all = false
				return true, nil
			}
			return false, nil
		})
	return all, err
}

// forEachJuryVote feeds a tally (antievasion.go::juryTally) with one jury's votes. A sealed jury is
// read on its reveals and only on them: an abstention answered but does not vote, and a verdict in
// clear on a sealed jury is not read at all (CreateCommit refuses it while `sealed_verdicts` is armed,
// and the mode belongs to the jury). The audit jury in the open is read on its verdict commits, "0" being
// invalid; a redo jury in the open on its redo verdict commits, likewise (G154). It returns false
// when the clock cannot be read, and the tally is then empty: nothing concludes on an unknown state.
func (k Keeper) forEachJuryVote(ctx context.Context, jobId, juryKey string, vote func(mid string, invalid bool)) bool {
	_, sealed, err := k.sealedRound(ctx, juryKey)
	if err != nil {
		return false
	}
	if sealed {
		_ = k.VerdictReveals.Walk(ctx, collections.NewPrefixedPairRange[string, string](juryKey),
			func(key collections.Pair[string, string], r types.VerdictReveal) (bool, error) {
				if types.VoteCounts(r.Vote) {
					vote(key.K2(), r.Vote == types.VerdictVote_VERDICT_VOTE_INVALID)
				}
				return false, nil
			})
		return true
	}
	if juryKey == jobId {
		prefix := jobId + "__verdict__"
		_ = k.Commit.Walk(ctx, commitRange(prefix), func(key string, c types.Commit) (bool, error) {
			if !strings.HasPrefix(key, prefix) {
				return false, nil
			}
			vote(strings.TrimPrefix(key, prefix), strings.TrimSpace(c.ResultCommit) == "0")
			return false, nil
		})
		return true
	}
	// G154: a redo jury in the open votes like the audit jury, by its verdict commits
	// `<jobId>__redo__verdict__<mid>`, which CreateCommit and the genesis import hold to "0" (invalid) or "1"
	// (types/commit_result.go::ValidateCommitResult). The re-commit of a vector it posted before is retired.
	if juryKey == redoAnchorKey(jobId) {
		prefix := jobId + "__redo__verdict__"
		_ = k.Commit.Walk(ctx, commitRange(prefix), func(key string, c types.Commit) (bool, error) {
			if !strings.HasPrefix(key, prefix) {
				return false, nil
			}
			vote(strings.TrimPrefix(key, prefix), c.ResultCommit == types.RedoVerdictInvalid)
			return false, nil
		})
	}
	return true
}

// concludeSealedRedo runs the permissionless adjudication of a disputed job whose redo jury, sealed or
// (G154) in the open, has voted, in a cache context, as the module's authority: one decision rule, the one a transaction
// would apply (msg_server_adjudicate.go::AdjudicateDispute). It returns true when the adjudication
// concluded; a refusal (below the bar, a tie) writes nothing and the caller goes on.
func (k Keeper) concludeSealedRedo(ctx context.Context, jobId string) bool {
	creator, err := k.addressCodec.BytesToString(k.GetAuthority())
	if err != nil {
		return false
	}
	cc, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	if _, err := NewMsgServerImpl(k).AdjudicateDispute(cc, &types.MsgAdjudicateDispute{Creator: creator, JobId: jobId}); err != nil {
		return false
	}
	write()
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("redo_jury_concluded",
		sdk.NewAttribute("job_id", jobId),
	))
	return true
}

// clearSealedJuries purges both juries of a job, the audit jury and the redo jury. It is called by
// `clearAuditCommittee` after `recordMissedDraws`, which reads the reveals to know who answered, so
// the purge must come after the count.
func (k Keeper) clearSealedJuries(ctx context.Context, jobId string) {
	k.clearSealedJury(ctx, jobId)
	k.clearSealedJury(ctx, redoAnchorKey(jobId))
}

// clearSealedJury forgets the seals, the reveals and the clock of one jury. Called with the anchors
// when the audit concludes. Best effort, like the purge it sits next to: a stale entry decides
// nothing once the anchors are gone, because every handler requires the seat to be anchored.
func (k Keeper) clearSealedJury(ctx context.Context, juryKey string) {
	var keys []collections.Pair[string, string]
	_ = k.VerdictSeals.Walk(ctx, collections.NewPrefixedPairRange[string, string](juryKey),
		func(key collections.Pair[string, string], _ types.VerdictSeal) (bool, error) {
			keys = append(keys, key)
			return false, nil
		})
	for _, key := range keys {
		_ = k.VerdictSeals.Remove(ctx, key)
	}
	keys = keys[:0]
	_ = k.VerdictReveals.Walk(ctx, collections.NewPrefixedPairRange[string, string](juryKey),
		func(key collections.Pair[string, string], _ types.VerdictReveal) (bool, error) {
			keys = append(keys, key)
			return false, nil
		})
	for _, key := range keys {
		_ = k.VerdictReveals.Remove(ctx, key)
	}
	_ = k.VerdictRounds.Remove(ctx, juryKey)
}
