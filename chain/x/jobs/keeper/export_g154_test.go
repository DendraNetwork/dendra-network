package keeper

import "context"

// RedoRespondersForTest reads, as audit_sampling.go::Keeper.resolveDisputedAudit does before it emits
// `redo_participation`, the seats of the redo anchor (redoCommitteeAllowed) and the members that answered
// (countRedoResponders). ok is false when the job has no redo anchor.
func (k Keeper) RedoRespondersForTest(ctx context.Context, jobId string) (responders, seats int, ok bool) {
	allowed, ok := k.redoCommitteeAllowed(ctx, jobId)
	if !ok {
		return 0, 0, false
	}
	return k.countRedoResponders(ctx, jobId, allowed), len(allowed), true
}
