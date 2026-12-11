package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The judge rules: consensus rules that the next consensus epoch ships, held behind one stored marker so
// that this binary replays epoch 16 unchanged.
//
//  1. A mute seat on a sealed audit jury counts as a missed draw when the last commit phase it was
//     summoned to ends (billMuteSeatsAtCommitEnd), not only when the audit concludes. On epoch 16 the
//     counter moved at the conclusion only, 180 blocks after the anchoring at the shortest, and a judge
//     that never sealed was drawn on every jury anchored in between (17 juries on the mainnet, 8/12, for a
//     cap of 3: eligibleAsJudgeAt read 0 the whole time).
//  2. A judge the draws skip, for its missed draws or for a lapsed window, declares again without a fee,
//     once per emission epoch (freeRedeclaration). On epoch 16 a declaration with missed draws paid the
//     ordinary fee, and a judge with an empty wallet stayed out for good.
//
// The marker is the height from which the rules apply. Nothing in this binary writes it on a running
// chain: the migration of the consensus epoch that ships the rules calls Migrator.ArmJudgeRules at its
// upgrade height, and a genesis carrying `judge_rules_active` (the export of a chain where they applied)
// arms it from its first block. Absent, the rules are off: the state of every epoch 16 chain, and of a
// node that replays the mainnet from its genesis.

// judgeRulesActive reports whether the judge rules apply in this block. The marker is read on a meter of
// its own, so a transaction replayed before the activation uses the gas it used then: in a block, that gas
// is hashed into the results. A store that cannot answer returns its error.
func (k Keeper) judgeRulesActive(ctx context.Context) (bool, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := k.JudgeRulesHeight.Get(sdkCtx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
	if errors.Is(err, collections.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return sdkCtx.BlockHeight() >= height, nil
}

// ArmJudgeRules turns the judge rules on from the current block. The migration of the consensus epoch
// that ships them calls it at the upgrade height; no upgrade plan of this binary does.
func (m Migrator) ArmJudgeRules(ctx sdk.Context) error {
	return m.k.JudgeRulesHeight.Set(ctx, ctx.BlockHeight())
}

// billMuteSeatsAtCommitEnd is rule 1. It runs after closeCommitPhase on each commit phase due (runVerdictPhases)
// and bills, once, every seat of a sealed audit jury that holds no seal when that phase closed without opening
// another round. Such a seat can no longer seal (msg_server_verdict.go::SealVerdict refuses a height past
// commit_end), so it is mute for this audit. The round records it (`mute_billed`), and the conclusion does not
// bill those seats again (judge.go::recordMissedDraws): an audit still counts once per seat.
//
// A phase that opened another round bills nothing here: the mute seats it did not replace are summoned again,
// and the next close judges them; the seats it replaced were billed by closeCommitPhase, as on epoch 16.
// Nothing is billed when the rules are off, the appointment is stale (the clock moved, which a new round does),
// the round was billed already, the jury is not an audit jury (a redo seat is never billed,
// judge.go::recordMissedDraws), the job is unreadable, gone or resolved (its conclusion has billed), or every
// verdict of the job is refused (judgeRefusesVerdicts). Each mute seat goes through billUnansweredSeat, under
// the skips the conclusion applies, with what it reads now: a judge also seated on the job's redo jury is cleared
// by an answer there before this phase ends, not by one after it, which the conclusion of epoch 16 counted.
//
// The window this leaves: a judge is billed at the end of the commit phase, `verdict_commit_blocks` after the
// anchoring (120 blocks on the mainnet), and is drawn on the juries anchored before that. The wave is bounded,
// not suppressed: eligibleAsJudgeAt reads a counter that only a closed phase moves.
func (k Keeper) billMuteSeatsAtCommitEnd(ctx context.Context, at int64, juryKey string) error {
	active, err := k.judgeRulesActive(ctx)
	if err != nil || !active {
		return err
	}
	round, sealed, err := k.sealedRound(ctx, juryKey)
	if err != nil {
		return err
	}
	if !sealed || round.CommitEnd != at || round.MuteBilled || baseJobIdFromCommitteeKey(juryKey) != juryKey {
		return nil
	}
	job, err := k.Job.Get(ctx, juryKey)
	if err != nil || jobIsResolved(job.State) || k.judgeRefusesVerdicts(ctx, job) {
		return nil
	}
	onRedo := map[string]bool{}
	for _, mid := range k.anchoredSeats(ctx, redoAnchorKey(juryKey)) {
		onRedo[mid] = true
	}
	billed := map[string]bool{}
	for _, mid := range k.anchoredSeats(ctx, juryKey) {
		if billed[mid] {
			continue
		}
		billed[mid] = true
		has, hErr := k.VerdictSeals.Has(ctx, collections.Join(juryKey, mid))
		if hErr != nil {
			return hErr
		}
		if !has {
			k.billUnansweredSeat(ctx, juryKey, mid, true, onRedo[mid])
		}
	}
	round.MuteBilled = true
	return k.VerdictRounds.Set(ctx, juryKey, round)
}

// mutesBilledAtCommitEnd reports whether the sealed audit jury of `jobId` billed its mute seats when its last
// commit phase closed (billMuteSeatsAtCommitEnd). With the rules off it reads nothing on the caller's meter, so
// a conclusion in a transaction costs what it cost on epoch 16. An unreadable marker or round reads false: the
// conclusion then bills as on epoch 16, best effort like the rest of the count.
func (k Keeper) mutesBilledAtCommitEnd(ctx context.Context, jobId string) bool {
	if active, err := k.judgeRulesActive(ctx); err != nil || !active {
		return false
	}
	round, sealed, err := k.sealedRound(ctx, jobId)
	return err == nil && sealed && round.MuteBilled
}

// bookCommitPhase books the end of the commit phase of `round`, the round `juryKey` just opened
// (audit_round.go::openSealedRound, closeCommitPhase), so that runVerdictPhases ends it. Epoch 16 books it
// only when a replacement round is allowed (round < max_rounds). Under the judge rules an audit jury's phase is
// booked in any case, so that billMuteSeatsAtCommitEnd bills its mute seats when it ends; a redo jury, never
// billed, reads no marker and books as on epoch 16.
func (k Keeper) bookCommitPhase(ctx context.Context, round types.VerdictRound, juryKey string) error {
	book := round.Round < round.MaxRounds
	if !book && baseJobIdFromCommitteeKey(juryKey) == juryKey {
		var err error
		if book, err = k.judgeRulesActive(ctx); err != nil {
			return err
		}
	}
	if !book {
		return nil
	}
	return k.PendingVerdictPhase.Set(ctx, collections.Join(round.CommitEnd, juryKey))
}

// endCommitPhase ends the commit phase of `juryKey` due at `at` (runVerdictPhases): closeCommitPhase, then
// rule 1, which reads what the close left, a new round or the seats still mute (billMuteSeatsAtCommitEnd).
func (k Keeper) endCommitPhase(ctx context.Context, h, at int64, juryKey, seed string) error {
	if err := k.closeCommitPhase(ctx, h, at, juryKey, seed); err != nil {
		return err
	}
	return k.billMuteSeatsAtCommitEnd(ctx, at, juryKey)
}

// freeRedeclaration is rule 2. It says whether the judge declaration `m` of a miner carrying missed draws is a
// free work message (free_work.go::declarationPays), where on epoch 16 any count made it pay: a judge the draws
// skip, with an empty wallet, could never come back. Free when all of these hold:
//   - it declares a judge (`judge = true`): a withdrawal clears the count too, and keeps its fee;
//   - the rules are on;
//   - its last declaration (MinerJudgeDeclaredHeight) lies in an earlier emission epoch than the height the
//     transaction is counted at (free_work.go::quotaHeight). A declaration dates itself (judge.go::declareJudge),
//     so a judge comes back for free at most once per epoch; within the epoch the next way back pays, as on
//     epoch 16. A missing date, a keeper without x/emission or an epoch of 0 blocks bound nothing: it pays;
//   - the draws skip the judge at that height (judgeDrawnAt, the predicate of judge.go::eligibleAsJudgeAt): its
//     count reached the cap, or neither a verdict nor a declaration lies within its window. A judge the draws
//     still seat has nothing to come back from, and must not wipe its count for free.
//
// The reason the fee exists holds within that bound. A mute judge is skipped again after the cap of seats (rule 1
// counts them at each commit end). A judge that seals and never reveals is counted at the conclusion of each
// audit only, as on epoch 16, so it stays drawn until the cap of its audits concluded; either way it comes back
// for free once an epoch at most. With the rules off it reads the marker on no meter and nothing else, so the
// paid declaration costs the gas of epoch 16. A read that fails grants nothing and returns the error, as
// FreeWork does for its other reads.
func (k Keeper) freeRedeclaration(ctx context.Context, p types.Params, m *types.MsgDeclareJudge) (bool, error) {
	if !m.Judge {
		return false, nil
	}
	active, err := k.judgeRulesActive(ctx)
	if err != nil || !active || k.emissionKeeper == nil {
		return false, err
	}
	epochBlocks, _, err := k.emissionKeeper.PresenceEpochBlocks(ctx)
	if err != nil || epochBlocks == 0 {
		return false, err
	}
	declared, err := k.MinerJudgeDeclaredHeight.Get(ctx, m.MinerId)
	if errors.Is(err, collections.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	h := quotaHeight(sdk.UnwrapSDKContext(ctx))
	if emissionEpochOf(declared, epochBlocks) >= emissionEpochOf(h, epochBlocks) {
		return false, nil
	}
	drawn, err := k.judgeDrawnAt(ctx, m.MinerId, h, judgeFilterOf(p, true))
	if err != nil {
		return false, err
	}
	return !drawn, nil
}

// judgeDrawnAt is judge.go::eligibleAsJudgeAt with its reads checked: whether the draws at `height` can seat
// the judge `minerId`, from the same entries in the same order, but a read that fails returns its error where
// eligibleAsJudgeAt takes it for an answer. Rule 2 asks it so that a store that cannot answer grants nothing;
// the draws keep eligibleAsJudgeAt, and a bench holds the two equal on readable stores
// (TestJudgeRulesDrawnAtAgreesWithTheDraws).
func (k Keeper) judgeDrawnAt(ctx context.Context, minerId string, height uint64, f judgeFilter) (bool, error) {
	if inPool, err := k.MinerJudge.Has(ctx, minerId); err != nil || !inPool {
		return false, err
	}
	missed, err := k.MinerMissedDraws.Get(ctx, minerId)
	if err == nil && missed >= f.missedMax {
		return false, nil
	}
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return false, err
	}
	for _, dates := range []collections.Map[string, uint64]{k.MinerLastVerdictHeight, k.MinerJudgeDeclaredHeight} {
		date, err := dates.Get(ctx, minerId)
		if err == nil && withinWindow(height, date, f.window) {
			return true, nil
		}
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return false, err
		}
	}
	return false, nil
}

// emissionEpochOf numbers the emission epoch that holds height h. The presence model of x/emission closes
// an epoch at each multiple of epoch_blocks (x/emission/keeper/epoch.go::RunEpoch), so the heights
// (n x epoch_blocks, (n+1) x epoch_blocks] are epoch n+1, and height 0, before any block, is epoch 0.
// epochBlocks is above 0 (freeRedeclaration).
func emissionEpochOf(h, epochBlocks uint64) uint64 {
	if h%epochBlocks == 0 {
		return h / epochBlocks
	}
	return h/epochBlocks + 1
}
