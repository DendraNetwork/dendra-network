package keeper

import (
	"context"
	"errors"
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// InitGenesis initializes the module's state from a provided genesis state.
func (k Keeper) InitGenesis(ctx context.Context, genState types.GenesisState) error {
	// R169: the cadence rule between this module and x/emission (types.CheckPresenceCadence), for any
	// genesis, not only one the mainnet builder wrote. x/jobs is initialised after x/emission
	// (app/app_config.go), so the emission params are already in store here. A keeper built without x/emission
	// (a module bench) has no presence to pay and nothing to check.
	if k.emissionKeeper != nil {
		epochBlocks, gpuPaid, eErr := k.emissionKeeper.PresenceEpochBlocks(ctx)
		if eErr != nil {
			return fmt.Errorf("presence cadence: the emission params cannot be read: %w", eErr)
		}
		if err := types.CheckPresenceCadence(genState.Params, epochBlocks, gpuPaid); err != nil {
			return fmt.Errorf("presence cadence: %w", err)
		}
	}
	initHMiners := sdk.UnwrapSDKContext(ctx).BlockHeight()
	// One anchor, computed once and used by both loops. Deriving it twice let the two sides agree by
	// coincidence instead of by construction; `frozenPoolAnchor` is now the only place that decides.
	anchor := frozenPoolAnchor(initHMiners)
	for _, elem := range genState.MinerMap {
		// Checked here because this is the init path that cannot be skipped. `Validate()` runs
		// from `ValidateGenesis`, which the CLI and the launch kit call; `InitChain` calls `InitGenesis`
		// directly. A guard that lived only in the first could be disarmed by not running a command.
		// Failing here refuses the block instead of recording a chosen identifier for good.
		if err := types.ValidateMinerIdentity(elem.MinerId, elem.Creator); err != nil {
			return err
		}
		// The encryption key CreateMiner requires (types.ValidEncPubkey), here for the same reason: an imported
		// miner without one would leave its clients nothing on chain to check the relay's key against.
		if err := types.ValidateMinerEncPubkey(elem); err != nil {
			return err
		}
		// The served list, by the rule `Validate` applies (R3): an accepted vote that lowered
		// max_served_models leaves the lists already declared, which must load.
		if err := types.ValidateServedModels(elem); err != nil {
			return err
		}
		// A since_height is absolute, like every height of the model registry (R7). An import at height 0 or
		// 1 restarts the heights, and a list dated above 1 would keep the miner out of every draw until its
		// former height: such a state is exported at a height, never at zero height.
		if initHMiners <= 1 {
			for _, s := range elem.Served {
				if s.SinceHeight > 1 {
					return fmt.Errorf("miner %q: served model %q since height %d in an import at height %d: "+
						"the model heights are absolute, export at a height instead of a zero-height export", elem.MinerId, s.ModelId, s.SinceHeight, initHMiners)
				}
			}
		}
		// The payout address, held to what CreateMiner and UpdateMiner accept, with this chain's address codec:
		// an address of another prefix would leave the miner's pay in the module while the job reads paid.
		if elem.PayoutAddress != "" {
			if err := k.payoutAccount(elem.PayoutAddress); err != nil {
				return fmt.Errorf("miner %q: %w", elem.MinerId, err)
			}
		}
		// The operator is the payee of a miner without a payout address: no module account, as CreateMiner and
		// UpdateMiner hold it (payeeAccount). Only that rule here, read whatever the prefix: the spelling is the
		// genesis validation's (types.ValidateMinerAccounts), which this import never ran before.
		if name, isModule := types.ModuleAccountOf(elem.Operator); isModule {
			return fmt.Errorf("miner %q: operator %q is the account of module %s", elem.MinerId, elem.Operator, name)
		}
		if err := k.Miner.Set(ctx, elem.MinerId, elem); err != nil {
			return err
		}
		// Arm the vitality guard again after an import. `MinerRegisteredHeight` is not
		// exported, so an imported miner arrives with no registration date, and `pruneInactiveMiners`
		// never touches an undated miner: the whole imported population could never be pruned, the
		// eviction guard silently disabled by the migration. The registration is dated at the import
		// height, so the grace window starts fresh (never a retroactive punishment) and the guard is armed
		// again. On a new chain MinerMap is empty, so this is a no-op (miners are dated at create-miner).
		// There is no `initH > 0` guard, because that guard was the defect.
		// It looked harmless ("on a new chain this is a no-op"), but the loop it wrapped is already a
		// no-op on a new chain, since `MinerMap` is empty there. What the guard did was disarm the
		// re-anchoring in the case that needs it most: the SDK leaves the header height at 0 during
		// InitChain whenever `InitialHeight` is not > 1, which is what `dendrad export
		// --for-zero-height` produces. An import at height 0 therefore re-anchored nobody, and
		// `jobPoolFreezeHeight` then returned an error for every imported job: every draw deferred
		// forever, with no error path anyone watches.
		// The value comes from `frozenPoolAnchor` (pool_freeze.go), one block below the import height:
		// `initH` itself would tie with a create-miner landing in the first finalised block and let a
		// newcomer into every imported pool. No reader confuses the anchor with an absence: both
		// `minerInFrozenPool` and `pruneInactiveMiners` branch on the Get error, never on the value.
		if _, e := k.MinerRegisteredHeight.Get(ctx, elem.MinerId); e != nil {
			if err := k.MinerRegisteredHeight.Set(ctx, elem.MinerId, anchor); err != nil {
				return err
			}
		}
	}
	// Epoch 15: the declared judges travel, and each is re-dated at the import anchor, the
	// same value as the registration above and for the same reason: an absolute height means nothing
	// after a genesis, and a judge imported with no date would be a candidate on no window. Re-dating
	// reopens the trial window, the grace a re-anchored registration already gives, so an
	// import never empties the jury pool. The missed-draw count travels as is: a count, not a height.
	// The last verdict height is not carried (keys.go says why) and starts absent, like any judge that
	// has not answered yet on this chain.
	for _, id := range genState.MinerJudge {
		if err := k.MinerJudge.Set(ctx, id); err != nil {
			return err
		}
		if _, e := k.MinerJudgeDeclaredHeight.Get(ctx, id); e != nil {
			if err := k.MinerJudgeDeclaredHeight.Set(ctx, id, anchor); err != nil {
				return err
			}
		}
	}
	for _, e := range genState.MinerMissedDraws {
		if err := k.MinerMissedDraws.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	// Epoch 16, the stake, after the miners it re-anchors.
	//   - The unbonding queue: each entry is re-dated at the import anchor, since a height does not
	//     survive a genesis. The anchor is the height every imported job is frozen at, so an entry stays
	//     slashable for every fault an imported job can still bring, never fewer. Its indexes are rebuilt
	//     from it as stake_queue.go::putUnbonding writes them, the held index of the held entries included
	//     (held_pay.go), and the sequence restarts above the largest imported one.
	//   - The card attestations (with their expiry index), the registration window and the registration
	//     times, all in block time, as they are.
	//   - The stake low-water marks, not exported: every imported miner gets one at the anchor, on the
	//     stake it holds, so GPU presence pays it from the first full window after the import.
	var nextSeq uint64
	for _, e := range genState.UnbondingQueue {
		if e.Amount == 0 {
			return fmt.Errorf("unbonding_queue: entry %d has amount 0", e.Seq)
		}
		if err := types.ValidateQueueIdentity(e); err != nil {
			return fmt.Errorf("unbonding_queue: entry %d: %w", e.Seq, err)
		}
		// Held pay is owed to a payee, an account of this chain the entry will be paid to (held_pay.go), held to
		// the check of every payee (payeeAccount): no module account, as Validate holds it.
		if e.Held {
			if err := k.payeeAccount("recipient", e.Recipient); err != nil {
				return fmt.Errorf("unbonding_queue: held entry %d: %w", e.Seq, err)
			}
		}
		if has, err := k.UnbondingQueue.Has(ctx, e.Seq); err != nil {
			return err
		} else if has {
			return fmt.Errorf("unbonding_queue: duplicated sequence %d", e.Seq)
		}
		e.CreationHeight = int64(anchor)
		if err := k.UnbondingQueue.Set(ctx, e.Seq, e); err != nil {
			return err
		}
		if err := k.UnbondingByTime.Set(ctx, collections.Join(e.CompletionTime, e.Seq)); err != nil {
			return err
		}
		if err := k.UnbondingByMiner.Set(ctx, collections.Join(e.MinerId, e.Seq)); err != nil {
			return err
		}
		if e.Held {
			if err := k.UnbondingHeld.Set(ctx, collections.Join3(e.MinerId, e.CompletionTime, e.Seq)); err != nil {
				return err
			}
		}
		nextSeq = max(nextSeq, e.Seq+1)
	}
	if err := k.UnbondingSeq.Set(ctx, nextSeq); err != nil {
		return err
	}
	for _, c := range genState.AddressCards {
		if c.Card == nil {
			return fmt.Errorf("address_cards: %q has no card", c.Address)
		}
		if err := k.AddressCard.Set(ctx, c.Address, *c.Card); err != nil {
			return err
		}
		if err := k.AddressCardByExpiry.Set(ctx, collections.Join(c.Card.ExpiresAt, c.Address)); err != nil {
			return err
		}
	}
	if w := genState.RegistrationWindow; w != nil {
		if err := k.RegistrationWindow.Set(ctx, *w); err != nil {
			return err
		}
	}
	for _, rt := range genState.MinerRegisteredTime {
		if err := k.MinerRegisteredTime.Set(ctx, rt.Key, rt.Unix); err != nil {
			return err
		}
	}
	//   - The highest card epoch per address, as it is: a revoked card stays below it after the import.
	for _, ce := range genState.AddressCardEpochs {
		if err := k.AddressCardEpoch.Set(ctx, ce.Key, ce.Value); err != nil {
			return err
		}
	}
	//   - The weights the jurors were seated with, as they are, with the committees they belong to.
	for _, sw := range genState.SeatWeights {
		if err := k.SeatWeight.Set(ctx, collections.Join(sw.Committee, sw.MinerId), sw.Weight); err != nil {
			return err
		}
	}
	//   - The availability challenges each miner passed in its presence window, as they are.
	for _, pc := range genState.PresenceChecksPassed {
		if err := k.PresenceChecksPassed.Set(ctx, pc.MinerId, pc.Count); err != nil {
			return err
		}
	}
	//   - G125: the convictions that withdrew a welcome, as they are, registered miner or not.
	for _, wr := range genState.WelcomeRevoked {
		if err := k.WelcomeRevoked.Set(ctx, collections.Join(wr.MinerId, wr.JobId)); err != nil {
			return err
		}
	}
	//   - G125: the miners that entered the welcome through the registration cap.
	for _, id := range genState.WelcomeAdmitted {
		if err := k.WelcomeAdmitted.Set(ctx, id); err != nil {
			return err
		}
	}
	if err := k.Miner.Walk(ctx, nil, func(key string, m types.Miner) (bool, error) {
		return false, k.StakeLow.Set(ctx, key, types.StakeLow{SinceHeight: int64(anchor), Low: m.Stake})
	}); err != nil {
		return err
	}
	// Dispute re-anchoring (counterpart of BlocksRemaining below).
	// In genesis, `DisputeHeight` carries the number of blocks elapsed since the dispute was opened,
	// not an absolute height (see ExportGenesis). It is re-anchored on the init height, which keeps
	// the remaining time of the window exactly.
	// The result may be negative (the window had already expired before the export), which is
	// intended and safe: `DisputeHeight` is a signed int64, no business logic tests its value (a
	// dispute is recognised by the `+disputed` state), and a negative value makes adjudication
	// immediately possible, the behaviour owed to an expired window.
	initHJobs := sdk.UnwrapSDKContext(ctx).BlockHeight()
	// The two anchors cannot drift, by construction.
	//
	// `MinerRegisteredHeight` and `JobPoolFreezeHeight` are compared at every committee draw, so they
	// must be written with the same value. A runtime comparison of two heights read from the same ctx
	// cannot enforce that: the condition is always false, so it looks like a live guard while being
	// unable to fire, which makes a later reader believe the invariant is watched.
	//
	// Both loops write `anchor` instead, computed once above by `frozenPoolAnchor`. There is one value,
	// so there is nothing to keep in agreement.
	_ = initHJobs // read by the dispute re-anchoring below; the anchors no longer derive from it
	for _, elem := range genState.JobMap {
		// G154: the id rule of OpenJob, before any job or commit is stored (types.ValidateGenesisJobId).
		if err := types.ValidateGenesisJobId(elem); err != nil {
			return err
		}
		// The discriminant is the state marker; using the value was the defect.
		// `DisputeHeight` travels as an age, so a dispute opened at the export block encodes as
		// `elapsed = 0`, which `!= 0` cannot tell apart from a job that was never disputed. The
		// freshest dispute, the only one whose re-commit window still had its full length, was left at
		// 0 on import, and `msg_server_adjudicate.go` (`BlockHeight() < DisputeHeight +
		// DisputeWindow`) stopped blocking: the window was cancelled entirely, and the fresh committee
		// could be adjudicated before it had a chance to re-submit.
		// The export side already treats the state as authoritative ("a dispute is recognised by the
		// `+disputed` state"); this reads it instead of deriving it from a number that has no room for
		// a sentinel.
		if jobIsDisputed(elem.State) {
			elem.DisputeHeight = initHJobs - elem.DisputeHeight
		}
		if err := k.Job.Set(ctx, elem.JobId, elem); err != nil {
			return err
		}
		// Arm the miner-pool freeze again, with the same pattern as
		// `MinerRegisteredHeight` above. It is not exported, so an imported job arrives without an
		// anchor, and under the "absence is an error" rule its three draws would be deferred forever.
		// It is dated at the import height, so `registered == freeze` for the whole imported
		// population and `<=` holds for all of them, which is correct: they were all there before.
		//
		// It deliberately takes the same value as the miner side, from the same function. The two are
		// compared (`reg <= freeze`), so arming one without the other, or arming them from two
		// expressions that merely agree today, is how they drift apart silently. The tie that `initH`
		// produced against a first-block `create-miner` was that kind of silent equality; see
		// `frozenPoolAnchor` for the window it opened and why one block below closes it. No
		// `initH > 0` guard either: the loop is already a no-op on a chain with no jobs.
		if _, e := k.JobPoolFreezeHeight.Get(ctx, elem.JobId); e != nil {
			if err := k.JobPoolFreezeHeight.Set(ctx, elem.JobId, anchor); err != nil {
				return err
			}
		}
	}
	// G99: the live-job index is never exported; every Job.Set above rebuilt it. It is checked against the
	// jobs it indexes before anything reads it, so a store that already held stray entries, or an index that
	// stopped being wired to the collection, refuses the import instead of hiding a job from the end blocker.
	if err := k.checkLiveJobIndex(ctx); err != nil {
		return err
	}
	if genState.Pools != nil {
		if err := k.Pools.Set(ctx, *genState.Pools); err != nil {
			return err
		}
	}
	for _, elem := range genState.CommitMap {
		// The answer hash (F15), by the rule CreateCommit applies: checked here too, since InitChain calls
		// InitGenesis and never GenesisState.Validate, through the one function Validate calls
		// (types.ValidateGenesisCommitAnswerHash). A refusal stores nothing of the commit.
		if err := types.ValidateGenesisCommitAnswerHash(elem); err != nil {
			return err
		}
		// The result rule (G154), for the same reason, through the function Validate calls
		// (types.ValidateGenesisCommitResult).
		if err := types.ValidateGenesisCommitResult(elem); err != nil {
			return err
		}
		if err := k.Commit.Set(ctx, elem.JobId, elem); err != nil {
			return err
		}
	}
	for _, elem := range genState.BeaconMap {
		if err := k.Beacon.Set(ctx, elem.JobId, elem); err != nil {
			return err
		}
	}

	// Deadlines arrive as remaining time and are re-anchored on the restart height; an appointment
	// exported in absolute terms would fall behind the restarted chain and never fire.
	initH := sdk.UnwrapSDKContext(ctx).BlockHeight()

	// Added state (GenesisState fields 7+).
	// This whole block tolerates emptiness: a genesis produced by an earlier binary has none of these
	// fields, and the import must then behave as it did before.
	for _, e := range genState.HeldFee {
		if err := k.HeldFee.Set(ctx, e.JobId, e.Amount); err != nil {
			return err
		}
	}
	for _, e := range genState.HeldBurn {
		if err := k.HeldBurn.Set(ctx, e.JobId, e.Amount); err != nil {
			return err
		}
	}
	// The retained protocol cut and the pending subsidy right, per job. Coins the
	// module holds and a right a miner earned both travel, or an export strands them without an owner.
	for _, set := range []struct {
		m       collections.Map[string, uint64]
		entries []types.HeldAmount
	}{
		{k.HeldValidatorShare, genState.HeldValidatorShare},
		{k.HeldTeamShare, genState.HeldTeamShare},
		{k.HeldTreasuryShare, genState.HeldTreasuryShare},
		{k.HeldDemand, genState.HeldDemand},
		{k.HeldJudgeShare, genState.HeldJudgeShare}, // epoch 16
	} {
		for _, e := range set.entries {
			if err := set.m.Set(ctx, e.JobId, e.Amount); err != nil {
				return err
			}
		}
	}
	for _, e := range genState.PendingReveal {
		if err := k.PendingReveal.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	// The expiry appointment travels like its neighbours: as an age, re-anchored on the import height.
	for _, e := range genState.PendingJobExpiry {
		if err := k.PendingJobExpiry.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	for _, e := range genState.PendingAudit {
		if err := k.PendingAudit.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	for _, e := range genState.PendingAuditResolve {
		if err := k.PendingAuditResolve.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	for _, e := range genState.PendingAppealResolve {
		if err := k.PendingAppealResolve.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	// Epoch 16: sealed juries in progress. Seals and reveals are signed statements and are restored
	// as they are; the clock is re-anchored on the import height, phase by phase, so a jury exported
	// in its reveal phase resumes in its reveal phase.
	for _, s := range genState.VerdictSeals {
		if err := k.VerdictSeals.Set(ctx, collections.Join(s.JuryKey, s.MinerId), s); err != nil {
			return err
		}
	}
	for _, r := range genState.VerdictReveals {
		if err := k.VerdictReveals.Set(ctx, collections.Join(r.JuryKey, r.MinerId), r); err != nil {
			return err
		}
	}
	for _, e := range genState.VerdictRounds {
		if err := k.VerdictRounds.Set(ctx, e.JuryKey, types.VerdictRound{
			JuryKey: e.JuryKey, Round: e.Round,
			CommitEnd: initH + e.CommitBlocksRemaining, RevealEnd: initH + e.RevealBlocksRemaining,
			MaxRounds: e.MaxRounds, CommitBlocks: e.CommitBlocks, RevealBlocks: e.RevealBlocks, Retired: e.Retired,
			MuteBilled: e.MuteBilled,
		}); err != nil {
			return err
		}
	}
	for _, e := range genState.PendingVerdictPhase {
		if err := k.PendingVerdictPhase.Set(ctx, collections.Join(initH+e.BlocksRemaining, e.Id)); err != nil {
			return err
		}
	}
	// The judge rules (judge_rules.go) apply from the first block of a chain exported while they applied, and
	// stay off otherwise: no epoch 16 genesis carries the flag, so a replay from one keeps them off.
	if genState.JudgeRulesActive {
		if err := k.JudgeRulesHeight.Set(ctx, 0); err != nil {
			return err
		}
	}
	// The judges' pay: seats earned and not yet read, the weight lists and the trap roots. All are
	// counts or signed statements, so they travel as they are, their periods held to G155 by a zero-height
	// import (checkImportedJudgePeriods).
	if err := k.checkImportedJudgePeriods(ctx, genState, initH); err != nil {
		return err
	}
	for _, e := range genState.JudgeSeatUnits {
		if err := k.JudgeSeatUnits.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.JudgeWeights {
		if err := k.JudgeWeights.Set(ctx, collections.Join(e.Period, e.MinerId), e.WeightBps); err != nil {
			return err
		}
	}
	if genState.JudgeWeightsPeriod > 0 {
		if err := k.JudgeWeightsPeriod.Set(ctx, genState.JudgeWeightsPeriod); err != nil {
			return err
		}
	}
	for _, e := range genState.JudgeTrapRoots {
		if err := k.JudgeTrapRoots.Set(ctx, e.Period, e.Root); err != nil {
			return err
		}
	}
	for _, e := range genState.UnwoundHonestDue { // G90: an amount owed, carried as it is
		if err := k.UnwoundHonestDue.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.AuditCommittee {
		if err := k.AuditCommittee.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	// The anchored work committee travels too. Without it the import would derive it again
	// from the stake of that moment, and the anchoring would not survive the first restart.
	for _, e := range genState.WorkCommittee {
		if err := k.WorkCommittee.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.ValidatorVrfPubkey {
		if err := k.ValidatorVrfPubkey.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.MinerOptimisticCount {
		if err := k.MinerOptimisticCount.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.AvailFailCount {
		if err := k.AvailFailCount.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	for _, e := range genState.AvailFailWindowStart {
		if err := k.AvailFailWindowStart.Set(ctx, e.Key, e.Value); err != nil {
			return err
		}
	}
	if genState.AvailChallenge != "" {
		if err := k.AvailChallenge.Set(ctx, genState.AvailChallenge); err != nil {
			return err
		}
	}
	// A selected audit stays selected across a migration. Losing this marker would replay
	// the lottery on retry, reopening the one-in-two escape through the import path. Same class as M7.
	for _, id := range genState.AuditSelected {
		if err := k.AuditSelected.Set(ctx, id); err != nil {
			return err
		}
	}
	// The retry queue of due releases survives: HeldFee travels (field 7), but without this queue
	// nothing would attempt the transfer again, a slow confiscation of what is owed.
	for _, id := range genState.PendingHeldRelease {
		if err := k.PendingHeldRelease.Set(ctx, id); err != nil {
			return err
		}
	}
	// The opened-audits counter is monotonic and travels, otherwise the partition sum
	// breaks forever after a migration (classes recounted while `opened` restarts from zero).
	if genState.AuditsOpened > 0 {
		if err := k.AuditsOpened.Set(ctx, genState.AuditsOpened); err != nil {
			return err
		}
	}
	// Held-fund timestamps arrive as an age (elapsed blocks) and are re-anchored on the restart height.
	//
	// The age is lost whenever the restart height is below it, and this clamp is where. Measured on one
	// held fee exported with an age of 60 blocks, imported again at three heights and read 29 blocks
	// later: at h=1 the age reads 30, at h=30 it reads 59, at h=200 it reads 89, the correct answer being
	// 89 every time. Below the accumulated age the clamp fires, `since` becomes 0, and the debt looks
	// exactly as old as the new chain. On a chain restarted from a fresh genesis, every retention age is
	// therefore understated for its first blocks.
	//
	// The clamp itself is correct: a uint64 anchor cannot express "60 blocks old" at height 1, because the
	// anchor would have to be negative. Carrying the age across a height reset means storing the age,
	// which changes the state shape (collection, genesis field, migration) and is an owner's decision.
	// This note keeps readers from taking the clamp for a guarantee: `held_oldest_age` is the figure
	// `audit_sampling.go` names as what makes "held is not lost" falsifiable, and an understated age is a
	// false green on exactly that axis.
	for _, e := range genState.HeldSinceElapsed {
		if err := k.HeldSince.Set(ctx, e.Key, reanchorElapsed(sdk.UnwrapSDKContext(ctx).BlockHeight(), e.Value)); err != nil {
			return err
		}
	}
	// Committee anchor timestamps follow the same relative rule as HeldSince, including the loss
	// documented above: below the accumulated age the lock looks young instead of old.
	for _, e := range genState.CommitteeSinceElapsed {
		if err := k.CommitteeSince.Set(ctx, e.Key, reanchorElapsed(sdk.UnwrapSDKContext(ctx).BlockHeight(), e.Value)); err != nil {
			return err
		}
	}
	// G16: the answer anchor of each job, carried as an age with the rule of HeldSince. The clamp at 0
	// understates an age, never overstates it, so the early declaration can only come later. An entry must
	// name an imported job whose committee seed has landed: an anchor written before the reveal would start
	// the count before any commit is accepted, and recordAnswerAnchor never rewrites it.
	for _, e := range genState.JobAnswerAnchorElapsed {
		known, err := k.Job.Has(ctx, e.Key)
		if err != nil {
			return err
		}
		if !known {
			return fmt.Errorf("job_answer_anchor_elapsed entry %q names no job", e.Key)
		}
		if b, bErr := k.Beacon.Get(ctx, e.Key); bErr == nil && b.Seed == "" {
			return fmt.Errorf("job_answer_anchor_elapsed entry %q names a job whose committee is not revealed yet", e.Key)
		} else if bErr != nil && !errors.Is(bErr, collections.ErrNotFound) {
			return bErr
		}
		if err := k.JobAnswerAnchor.Set(ctx, e.Key, reanchorElapsed(sdk.UnwrapSDKContext(ctx).BlockHeight(), e.Value)); err != nil {
			return err
		}
	}
	// G16: declarations booked and not judged yet, the overflow of declarationMaxPerBlock. The first end
	// blocker after the import judges them on the imported state (job_expiry.go::judgeDeclarations).
	for _, id := range genState.PendingDeclaration {
		known, err := k.Job.Has(ctx, id)
		if err != nil {
			return err
		}
		if !known {
			return fmt.Errorf("pending_declaration entry %q names no job", id)
		}
		if err := k.PendingDeclaration.Set(ctx, id); err != nil {
			return err
		}
	}
	// G18: the deleted ids first, then the finish heights, re-anchored on the import height like HeldSince, with
	// their queue rebuilt (job_prune.go::finishedJobIndex keeps the two as twins). A deleted id that names an
	// imported job, a finish height on a live job, one on a missing id that was not deleted (only the commits
	// of a deleted job can outlive it), and the same id twice are refused: each would let the deletion pass act
	// on a state the chain never had.
	for _, id := range genState.JobTombstone {
		present, err := k.Job.Has(ctx, id)
		if err != nil {
			return err
		}
		if present {
			return fmt.Errorf("job_tombstone entry %q names a job that is still stored", id)
		}
		if err := k.JobTombstone.Set(ctx, id); err != nil {
			return err
		}
	}
	for _, e := range genState.JobFinishedElapsed {
		job, err := k.Job.Get(ctx, e.Key)
		switch {
		case errors.Is(err, collections.ErrNotFound):
			dead, dErr := k.JobTombstone.Has(ctx, e.Key)
			if dErr != nil {
				return dErr
			}
			if !dead {
				return fmt.Errorf("job_finished_elapsed entry %q names no job and no deleted id", e.Key)
			}
		case err != nil:
			return err
		case jobIsLive(job.State):
			return fmt.Errorf("job_finished_elapsed entry %q names a job that is not finished", e.Key)
		}
		if seen, err := k.JobFinishHeight.Has(ctx, e.Key); err != nil {
			return err
		} else if seen {
			return fmt.Errorf("job_finished_elapsed entry %q appears twice", e.Key)
		}
		finished := int64(reanchorElapsed(sdk.UnwrapSDKContext(ctx).BlockHeight(), e.Value))
		if err := k.JobFinishHeight.Set(ctx, e.Key, finished); err != nil {
			return err
		}
		if err := k.JobFinished.Set(ctx, collections.Join(finished, e.Key)); err != nil {
			return err
		}
	}

	// Invariant #8, enforced at runtime: refuse at load time a genesis whose params would make Sybil
	// self-dealing +EV (an emission drain). It doubles the guard in GenesisState.Validate() in case an
	// init path bypasses validate-genesis.
	if !genState.Params.WashSubsidyNegativeEV(genState.Params.WorkGateBps) {
		return errors.New("invariant #8 violated: these genesis params would make Sybil self-dealing +EV (emission drain)")
	}

	// No init path may install unvalidated parameters.
	//
	// `validate-genesis` calls `GenesisState.Validate()`, but nothing forces an init path to go through
	// it: a hand-made, imported or third-party genesis reaches InitGenesis directly. Every cross-bound in
	// `Params.Validate()`, including those refusing an armed optimistic mode without deterrence, without
	// a dispute bond, or without an unpredictable committee seed, would then hold only for those who
	// chose to run it. A guard that depends on the tool used to start the chain is only a convention.
	//
	// The refusal is loud and happens at init, the only moment where fixing it still costs a
	// configuration file instead of a chain reset.
	if err := genState.Params.Validate(); err != nil {
		return fmt.Errorf("invalid genesis parameters (refused at load time): %w", err)
	}
	if err := k.checkTeamAddressPrefix(genState.Params); err != nil {
		return fmt.Errorf("invalid genesis parameters (refused at load time): %w", err)
	}

	// Enforcing the registry used to need a cross-check here, refusing an active model without a weights
	// anchor. No such model can exist any more: every write path of x/modelregistry requires a pinned
	// weights or adapter artifact (`x/modelregistry/types/model.go::Model.ValidateBasic`).
	return k.Params.Set(ctx, genState.Params)
}

// Imported ages are unbounded uint64 values; compare before subtracting to keep the zero clamp.
func reanchorElapsed(height int64, elapsed uint64) uint64 {
	if height <= 0 || elapsed >= uint64(height) {
		return 0
	}
	return uint64(height) - elapsed
}

// checkImportedJudgePeriods holds a zero-height import to G155 (scelle-durci, borne-poids-s2). A judges' period is
// an absolute height, a boundary of the emission epoch, and a list or a trap root names one no higher than the
// block that writes it plus one epoch (msg_server_judge_weights.go::maxPostablePeriod). An import at height 0 or 1
// restarts the heights (the header height a `--for-zero-height` export leads to, as for the served models above):
// a last period carried from the former chain would sit far above the new heights, every later list would be
// refused (a period must be above the last one) and the weighted pay would read the carried list until the new
// heights reach it, the freeze G155 removed. Such an import is refused, as the served-model heights are (R7): the
// state is exported at a height. The bound is the one a post in block 1 meets. An import at a height keeps the
// heights, and every period it carries met the bound of its own post, under the epoch in force then; a bound at
// the import's epoch would refuse an honest export taken after a vote that shortened the epoch, so none is applied.
// The weight entries are bounded too: InitGenesis does not run GenesisState.Validate, which ties them to the last
// period. A keeper built without x/emission (a module bench) has no epoch and nothing to bound, as for R169.
func (k Keeper) checkImportedJudgePeriods(ctx context.Context, genState types.GenesisState, initH int64) error {
	if initH > 1 || k.emissionKeeper == nil {
		return nil
	}
	if genState.JudgeWeightsPeriod == 0 && len(genState.JudgeWeights) == 0 && len(genState.JudgeTrapRoots) == 0 {
		return nil
	}
	epochBlocks, _, err := k.emissionKeeper.PresenceEpochBlocks(ctx)
	if err != nil {
		return fmt.Errorf("judges' periods: the emission params cannot be read: %w", err)
	}
	if epochBlocks == 0 {
		return fmt.Errorf("judges' periods: epoch_blocks is 0, so a period carried by a zero-height import cannot be bounded")
	}
	// Params.Validate of x/emission caps epoch_blocks at 2^32, so the sum cannot wrap.
	maxPeriod := 1 + epochBlocks
	refuse := func(what string, period uint64) error {
		return fmt.Errorf("%s %d in an import at height %d is above block 1 plus one emission epoch (%d): "+
			"the periods are absolute heights, export at a height instead of a zero-height export", what, period, initH, maxPeriod)
	}
	if genState.JudgeWeightsPeriod > maxPeriod {
		return refuse("judge_weights_period", genState.JudgeWeightsPeriod)
	}
	for _, e := range genState.JudgeWeights {
		if e.Period > maxPeriod {
			return refuse("judge weight of period", e.Period)
		}
	}
	for _, e := range genState.JudgeTrapRoots {
		if e.Period > maxPeriod {
			return refuse("trap root of period", e.Period)
		}
	}
	return nil
}

// checkLiveJobIndex reports the first difference, in id order, between LiveJob and the live jobs
// (job_live.go::jobIsLive): a live job missing from the index, which the consensus walks would never read,
// or an entry that names no live job. One walk of each, run at import only.
func (k Keeper) checkLiveJobIndex(ctx context.Context) error {
	if err := k.Job.Walk(ctx, nil, func(id string, job types.Job) (bool, error) {
		if !jobIsLive(job.State) {
			return false, nil
		}
		has, err := k.LiveJob.Has(ctx, id)
		if err != nil {
			return true, err
		}
		if !has {
			return true, fmt.Errorf("live job %q is missing from the live-job index: the consensus walks would never read it", id)
		}
		return false, nil
	}); err != nil {
		return err
	}
	return k.LiveJob.Walk(ctx, nil, func(id string) (bool, error) {
		job, err := k.Job.Get(ctx, id)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return true, err
		}
		if err != nil || !jobIsLive(job.State) {
			return true, fmt.Errorf("live-job index entry %q names no live job", id)
		}
		return false, nil
	})
}

// ExportGenesis returns the module's exported genesis.
func (k Keeper) ExportGenesis(ctx context.Context) (*types.GenesisState, error) {
	var err error

	genesis := types.DefaultGenesis()
	genesis.Params, err = k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := k.Miner.Walk(ctx, nil, func(_ string, val types.Miner) (stop bool, err error) {
		genesis.MinerMap = append(genesis.MinerMap, val)
		return false, nil
	}); err != nil {
		return nil, err
	}
	// Dispute deadline: exported relative, never absolute.
	// `DisputeHeight` is a height of the old chain. Exported as is and imported into a chain starting
	// from zero, the guard `BlockHeight() < DisputeHeight + DisputeWindow` (msg_server_adjudicate.go)
	// stays true for the entire height of the old chain: adjudication becomes unreachable, the
	// disputer's bond stays locked, and the job is frozen for good. So the blocks elapsed since the
	// dispute opened are exported, and InitGenesis re-anchors them. Same reasoning as
	// `BlocksRemaining` for the pending queues.
	expHJobs := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if err := k.Job.Walk(ctx, nil, func(_ string, val types.Job) (stop bool, err error) {
		// The same discriminant as the import, which it must be for the round trip to be one. A
		// dispute opened at this very block encodes as `elapsed = 0`, indistinguishable from a job
		// that was never disputed. Reading the `+disputed` marker instead of the number restores the
		// one bit the age encoding has no room for.
		if jobIsDisputed(val.State) {
			val.DisputeHeight = expHJobs - val.DisputeHeight
		}
		genesis.JobMap = append(genesis.JobMap, val)
		return false, nil
	}); err != nil {
		return nil, err
	}
	// An absent item must not be exported as a zero item, otherwise export/import is not an identity.
	// On a chain where nothing ever touched the pools, the key `pools/value/` is absent; exporting a
	// zero-valued `Pools{}` anyway makes `InitGenesis` write it, so the imported chain carries a key the
	// original did not have. Semantically that is a no-op (every reader treats absence as zero, see
	// `msg_server_adjudicate.go`), but the app hash differs: a node built from the export and one from the
	// original no longer hold the same state, and a round trip that is not an identity cannot prove a
	// migration.
	//
	// Declaring `pools/value/` as a known divergence in the test would have silenced a field that carries
	// money (Treasury, MinerLocked) and hidden a real pool divergence forever. The cause is fixed instead:
	// absent at export, absent in genesis (`genesis.Pools` stays nil), and the import writes nothing
	// (guarded by `genState.Pools != nil`). Exact in both directions, with no coverage lost.
	if pools, perr := k.Pools.Get(ctx); perr == nil {
		genesis.Pools = &pools
	} else if !errors.Is(perr, collections.ErrNotFound) {
		return nil, perr
	}
	if err := k.Commit.Walk(ctx, nil, func(_ string, val types.Commit) (stop bool, err error) {
		genesis.CommitMap = append(genesis.CommitMap, val)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Beacon.Walk(ctx, nil, func(_ string, val types.Beacon) (stop bool, err error) {
		genesis.BeaconMap = append(genesis.BeaconMap, val)
		return false, nil
	}); err != nil {
		return nil, err
	}

	// Added state (see genesis.proto fields 7+).
	// Deliberately not exported: DecentralizedSeed, DecentralizedSeedContributors,
	// DecentralizedSeedContributorPower, BlockHash, and `Available`.
	//
	// The first four are caches indexed by height, produced by the vote extensions. `Available` is
	// indexed by epoch (msg_server_prove_availability.go) and purged at every epoch boundary
	// (availability.go). After a genesis, neither a height nor an epoch index designates anything any
	// more: carrying them over would produce keys pointing nowhere, and a height-based computation on
	// them would only produce a meaningless number.
	//
	// Not exported either, and re-dated or left absent on import for the reason keys.go gives: the
	// judge declaration height (re-dated at the anchor, like the registration height) and the last
	// verdict height (absent, the trial window reopened by the re-dating decides instead).
	//
	// Their absence is a documented choice, which matters because "collection not exported" does not mean
	// "data lost".
	if err := k.HeldFee.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.HeldFee = append(genesis.HeldFee, types.HeldAmount{JobId: k2, Amount: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.HeldBurn.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.HeldBurn = append(genesis.HeldBurn, types.HeldAmount{JobId: k2, Amount: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	for _, set := range []struct {
		m   collections.Map[string, uint64]
		out *[]types.HeldAmount
	}{
		{k.HeldValidatorShare, &genesis.HeldValidatorShare},
		{k.HeldTeamShare, &genesis.HeldTeamShare},
		{k.HeldTreasuryShare, &genesis.HeldTreasuryShare},
		{k.HeldDemand, &genesis.HeldDemand},
		{k.HeldJudgeShare, &genesis.HeldJudgeShare}, // epoch 16
	} {
		out := set.out
		if err := set.m.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
			*out = append(*out, types.HeldAmount{JobId: k2, Amount: v})
			return false, nil
		}); err != nil {
			return nil, err
		}
	}
	// Remaining time, not an absolute height (see genesis.proto/PendingEntry). Floor at 1: a deadline
	// already past at export time must fire at the block after the restart, instead of sitting behind
	// the current height, where the walk, which matches the exact height, would never see it.
	now := sdk.UnwrapSDKContext(ctx).BlockHeight()
	remaining := func(deadline int64) int64 {
		if r := deadline - now; r > 0 {
			return r
		}
		return 1
	}

	// The composite-key KeySets get one explicit Walk each. A generic helper would require an
	// interface whose signature matches collections.KeySet exactly; writing them out is longer but
	// cannot get the contract wrong.
	if err := k.PendingReveal.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingReveal = append(genesis.PendingReveal, types.PendingEntry{BlocksRemaining: remaining(key.K1()), Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingJobExpiry.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingJobExpiry = append(genesis.PendingJobExpiry, types.PendingEntry{BlocksRemaining: remaining(key.K1()), Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingAudit.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingAudit = append(genesis.PendingAudit, types.PendingEntry{BlocksRemaining: remaining(key.K1()), Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingAuditResolve.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingAuditResolve = append(genesis.PendingAuditResolve, types.PendingEntry{BlocksRemaining: remaining(key.K1()), Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingAppealResolve.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingAppealResolve = append(genesis.PendingAppealResolve, types.PendingEntry{BlocksRemaining: remaining(key.K1()), Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.AuditCommittee.Walk(ctx, nil, func(k2, v string) (bool, error) {
		genesis.AuditCommittee = append(genesis.AuditCommittee, types.StringEntry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.WorkCommittee.Walk(ctx, nil, func(k2, v string) (bool, error) {
		genesis.WorkCommittee = append(genesis.WorkCommittee, types.StringEntry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.ValidatorVrfPubkey.Walk(ctx, nil, func(k2, v string) (bool, error) {
		genesis.ValidatorVrfPubkey = append(genesis.ValidatorVrfPubkey, types.StringEntry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.MinerOptimisticCount.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.MinerOptimisticCount = append(genesis.MinerOptimisticCount, types.Uint64Entry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.AvailFailCount.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.AvailFailCount = append(genesis.AvailFailCount, types.Uint64Entry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.AvailFailWindowStart.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.AvailFailWindowStart = append(genesis.AvailFailWindowStart, types.Uint64Entry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// The jury pool and the missed-draw counts travel (genesis.proto, fields 31
	// and 32). The two heights of the judge state do not; see the note above.
	if err := k.MinerJudge.Walk(ctx, nil, func(id string) (bool, error) {
		genesis.MinerJudge = append(genesis.MinerJudge, id)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.MinerMissedDraws.Walk(ctx, nil, func(k2 string, v uint64) (bool, error) {
		genesis.MinerMissedDraws = append(genesis.MinerMissedDraws, types.Uint64Entry{Key: k2, Value: v})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// Two simple-key KeySets that carry a selection (AuditSelected) and a debt
	// (PendingHeldRelease), not a cache, so they travel across a migration.
	if err := k.AuditSelected.Walk(ctx, nil, func(id string) (bool, error) {
		genesis.AuditSelected = append(genesis.AuditSelected, id)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingHeldRelease.Walk(ctx, nil, func(id string) (bool, error) {
		genesis.PendingHeldRelease = append(genesis.PendingHeldRelease, id)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if opened, oErr := k.AuditsOpened.Get(ctx); oErr == nil {
		genesis.AuditsOpened = opened
	}
	// Held-fund timestamps are exported as an age (elapsed time), with the same rule as PendingEntry:
	// an absolute height from the old chain dates nothing on the new one.
	expHHeld := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if err := k.HeldSince.Walk(ctx, nil, func(jobId string, since uint64) (bool, error) {
		elapsed := uint64(0)
		if expHHeld > int64(since) {
			elapsed = uint64(expHHeld) - since
		}
		genesis.HeldSinceElapsed = append(genesis.HeldSinceElapsed, types.Uint64Entry{Key: jobId, Value: elapsed})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// Committee anchor timestamps, exported as an age (the committees themselves travel in
	// audit_committee above). A timestamp that did not travel would silence `oldest_lock_age` at the
	// migration, when an old lock most deserves to be seen.
	if err := k.CommitteeSince.Walk(ctx, nil, func(key string, since uint64) (bool, error) {
		elapsed := uint64(0)
		if expHHeld > int64(since) {
			elapsed = uint64(expHHeld) - since
		}
		genesis.CommitteeSinceElapsed = append(genesis.CommitteeSinceElapsed, types.Uint64Entry{Key: key, Value: elapsed})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// G16: the answer anchors, as an age with the same rule. No path writes an anchor above the height that
	// writes it (work_committee.go::recordAnswerAnchor), so the age is exact; the clamp at 0 only guards a
	// hand-made state, in the direction that delays the declaration.
	if err := k.JobAnswerAnchor.Walk(ctx, nil, func(jobId string, anchor uint64) (bool, error) {
		elapsed := uint64(0)
		if expHHeld > 0 && uint64(expHHeld) > anchor {
			elapsed = uint64(expHHeld) - anchor
		}
		genesis.JobAnswerAnchorElapsed = append(genesis.JobAnswerAnchorElapsed, types.Uint64Entry{Key: jobId, Value: elapsed})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PendingDeclaration.Walk(ctx, nil, func(jobId string) (bool, error) {
		genesis.PendingDeclaration = append(genesis.PendingDeclaration, jobId)
		return false, nil
	}); err != nil {
		return nil, err
	}
	// G18: the finish heights, as an age with the same rule; the queue they key is rebuilt by the import. No
	// path writes a finish height above the height that writes it (job_prune.go), so the age is exact.
	if err := k.JobFinishHeight.Walk(ctx, nil, func(jobId string, finished int64) (bool, error) {
		elapsed := uint64(0)
		if expHHeld > finished && finished >= 0 {
			elapsed = uint64(expHHeld - finished)
		}
		genesis.JobFinishedElapsed = append(genesis.JobFinishedElapsed, types.Uint64Entry{Key: jobId, Value: elapsed})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.JobTombstone.Walk(ctx, nil, func(jobId string) (bool, error) {
		genesis.JobTombstone = append(genesis.JobTombstone, jobId)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if ac, e := k.AvailChallenge.Get(ctx); e == nil {
		genesis.AvailChallenge = ac
	} else if !errors.Is(e, collections.ErrNotFound) {
		return nil, e
	}
	// Epoch 16 (genesis.proto, fields 70 to 72): the sealed juries in progress. The clock is exported
	// as signed distances to each phase end, never floored: a phase already over stays over after the
	// import, which a floor at 1 would reopen.
	if err := k.VerdictSeals.Walk(ctx, nil, func(_ collections.Pair[string, string], s types.VerdictSeal) (bool, error) {
		genesis.VerdictSeals = append(genesis.VerdictSeals, s)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.VerdictReveals.Walk(ctx, nil, func(_ collections.Pair[string, string], r types.VerdictReveal) (bool, error) {
		genesis.VerdictReveals = append(genesis.VerdictReveals, r)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.VerdictRounds.Walk(ctx, nil, func(_ string, r types.VerdictRound) (bool, error) {
		genesis.VerdictRounds = append(genesis.VerdictRounds, types.VerdictRoundEntry{
			JuryKey: r.JuryKey, Round: r.Round,
			CommitBlocksRemaining: r.CommitEnd - now, RevealBlocksRemaining: r.RevealEnd - now,
			MaxRounds: r.MaxRounds, CommitBlocks: r.CommitBlocks, RevealBlocks: r.RevealBlocks, Retired: r.Retired,
			MuteBilled: r.MuteBilled,
		})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if genesis.JudgeRulesActive, err = k.judgeRulesActive(ctx); err != nil {
		return nil, err
	}
	// The appointment is relative to the same clock, so it is exported the same way, not floored: an
	// appointment carried as "1 block left" while its clock says the phase is over would be skipped as
	// stale anyway (closeCommitPhase compares it with the clock).
	if err := k.PendingVerdictPhase.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		genesis.PendingVerdictPhase = append(genesis.PendingVerdictPhase, types.PendingEntry{BlocksRemaining: key.K1() - now, Id: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// The judges' pay (genesis.proto, fields 75 to 78; the held share travels with the cut above).
	if err := k.JudgeSeatUnits.Walk(ctx, nil, func(mid string, n uint64) (bool, error) {
		genesis.JudgeSeatUnits = append(genesis.JudgeSeatUnits, types.Uint64Entry{Key: mid, Value: n})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.JudgeWeights.Walk(ctx, nil, func(key collections.Pair[uint64, string], w uint64) (bool, error) {
		genesis.JudgeWeights = append(genesis.JudgeWeights, types.JudgeWeightEntry{Period: key.K1(), MinerId: key.K2(), WeightBps: w})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if period, pErr := k.JudgeWeightsPeriod.Get(ctx); pErr == nil {
		genesis.JudgeWeightsPeriod = period
	} else if !errors.Is(pErr, collections.ErrNotFound) {
		return nil, pErr
	}
	if err := k.JudgeTrapRoots.Walk(ctx, nil, func(period uint64, root string) (bool, error) {
		genesis.JudgeTrapRoots = append(genesis.JudgeTrapRoots, types.TrapRootEntry{Period: period, Root: root})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.UnwoundHonestDue.Walk(ctx, nil, func(mid string, amt uint64) (bool, error) {
		genesis.UnwoundHonestDue = append(genesis.UnwoundHonestDue, types.Uint64Entry{Key: mid, Value: amt})
		return false, nil
	}); err != nil {
		return nil, err
	}
	// Epoch 16, the stake: the queue, the cards, the registration window and times. The indexes, the
	// sequence and the low-water marks are rebuilt on import.
	if err := k.UnbondingQueue.Walk(ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		genesis.UnbondingQueue = append(genesis.UnbondingQueue, e)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.AddressCard.Walk(ctx, nil, func(addr string, c types.AddressCard) (bool, error) {
		card := c
		genesis.AddressCards = append(genesis.AddressCards, types.AddressCardEntry{Address: addr, Card: &card})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if w, e := k.RegistrationWindow.Get(ctx); e == nil {
		genesis.RegistrationWindow = &w
	} else if !errors.Is(e, collections.ErrNotFound) {
		return nil, e
	}
	if err := k.MinerRegisteredTime.Walk(ctx, nil, func(id string, t int64) (bool, error) {
		genesis.MinerRegisteredTime = append(genesis.MinerRegisteredTime, types.TimeEntry{Key: id, Unix: t})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.AddressCardEpoch.Walk(ctx, nil, func(addr string, epoch uint64) (bool, error) {
		genesis.AddressCardEpochs = append(genesis.AddressCardEpochs, types.Uint64Entry{Key: addr, Value: epoch})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.SeatWeight.Walk(ctx, nil, func(seat collections.Pair[string, string], w uint64) (bool, error) {
		genesis.SeatWeights = append(genesis.SeatWeights, types.SeatWeightEntry{Committee: seat.K1(), MinerId: seat.K2(), Weight: w})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.PresenceChecksPassed.Walk(ctx, nil, func(id string, n types.PresenceCount) (bool, error) {
		genesis.PresenceChecksPassed = append(genesis.PresenceChecksPassed, types.PresenceCountEntry{MinerId: id, Count: n})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.WelcomeRevoked.Walk(ctx, nil, func(key collections.Pair[string, string]) (bool, error) {
		genesis.WelcomeRevoked = append(genesis.WelcomeRevoked, types.WelcomeRevokedEntry{MinerId: key.K1(), JobId: key.K2()})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.WelcomeAdmitted.Walk(ctx, nil, func(id string) (bool, error) {
		genesis.WelcomeAdmitted = append(genesis.WelcomeAdmitted, id)
		return false, nil
	}); err != nil {
		return nil, err
	}

	return genesis, nil
}
