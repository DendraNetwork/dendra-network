package keeper

import (
	"context"

	"cosmossdk.io/collections"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The activity of a model is computed from its heights (`types/model.go::Model.ActiveAt`); nothing
// stores an "active" flag. x/jobs reads these functions through its ModelRegistryKeeper interface. A
// read error answers "not found": the zero value, never a permission.

// GetModel returns the record of `id`.
func (k Keeper) GetModel(ctx context.Context, id string) (types.Model, bool) {
	m, err := k.Models.Get(ctx, id)
	if err != nil {
		return types.Model{}, false
	}
	return m, true
}

// IsActiveAt returns the model `id` when it is active at `height`.
func (k Keeper) IsActiveAt(ctx context.Context, id string, height int64) (types.Model, bool) {
	m, ok := k.GetModel(ctx, id)
	if !ok || !m.ActiveAt(height) {
		return types.Model{}, false
	}
	return m, true
}

// UsableForJob returns the model `id` when a job anchored at `freeze` may be served on it: active at the
// anchor and never revoked (`types/model.go::Model.UsableForJobAt`).
func (k Keeper) UsableForJob(ctx context.Context, id string, freeze int64) (types.Model, bool) {
	m, ok := k.GetModel(ctx, id)
	if !ok || !m.UsableForJobAt(freeze) {
		return types.Model{}, false
	}
	return m, true
}

// Declarable reports whether a miner may list `id` among the models it serves, at `height`.
func (k Keeper) Declarable(ctx context.Context, id string, height int64) bool {
	m, ok := k.GetModel(ctx, id)
	return ok && m.DeclarableAt(height)
}

// CurrentOfKind returns the judge or embedding model in force at `height`: among the models of that kind
// active at `height`, the one with the highest activation height. The schedule index is walked from
// `height` downwards, so a newly activated model takes over by itself at its activation height, and a
// revoked or retired one hands back to the previous active model.
func (k Keeper) CurrentOfKind(ctx context.Context, kind types.ModelKind, height int64) (types.Model, bool) {
	if !types.IsScheduledKind(kind) || height < 1 {
		return types.Model{}, false
	}
	rng := new(collections.Range[collections.Pair[int32, int64]]).
		StartInclusive(collections.Join(int32(kind), int64(0))).
		EndInclusive(collections.Join(int32(kind), height)).
		Descending()
	iter, err := k.KindSchedule.Iterate(ctx, rng)
	if err != nil {
		return types.Model{}, false
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		id, err := iter.Value()
		if err != nil {
			return types.Model{}, false
		}
		if m, ok := k.IsActiveAt(ctx, id, height); ok && m.Kind == kind {
			return m, true
		}
	}
	return types.Model{}, false
}

// WeightsMatch reports whether `hash` is the sha256 of a weights or adapter artifact of model `id`.
func (k Keeper) WeightsMatch(ctx context.Context, id, hash string) bool {
	m, ok := k.GetModel(ctx, id)
	return ok && m.WeightsMatch(hash)
}

// setModel writes a model and its schedule entry.
func (k Keeper) setModel(ctx context.Context, m types.Model) error {
	if err := k.Models.Set(ctx, m.Id, m); err != nil {
		return err
	}
	if types.IsScheduledKind(m.Kind) {
		return k.KindSchedule.Set(ctx, collections.Join(int32(m.Kind), m.ActivateHeight), m.Id)
	}
	return nil
}
