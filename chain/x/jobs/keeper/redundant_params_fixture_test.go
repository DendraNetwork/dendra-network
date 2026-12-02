package keeper

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// redundantTestParams is the parameter set the keeper benches were written on: types.DefaultParams before G160,
// in verification_mode 0, with the seven fields that the optimistic default now sets back at their zero value
// (types/params.go::DefaultParams). Validate refuses it since G160, so no chain reaches it: a genesis and a
// parameter vote go through Validate (keeper/genesis.go::InitGenesis, keeper/msg_update_params.go::UpdateParams).
// A bench writes it with Params.Set, which skips Validate, to keep exercising the code it was written on; a bench
// of the optimistic path sets its mode and fields itself, as before. The redundant code it reaches stays in the
// binary, unreachable (scelle-durci, follow-up: retire it with its benches).
func redundantTestParams() types.Params {
	p := types.DefaultParams()
	p.VerificationMode = 0
	p.HoldBps = 0
	p.CommitteeRevealDelay = 0
	p.AuditSampleBps = 0
	p.DisputeWindow = 0
	p.DisputeBond = 0
	p.AuditResolveTimeout = 0
	return p
}

// RedundantTestParams exposes redundantTestParams to the external test package.
func RedundantTestParams() types.Params { return redundantTestParams() }

// optimisticOverlay returns p in the optimistic mode when p is in the refused redundant mode; any other set comes
// back unchanged. Of the seven fields Validate reads for mode 1, a value the bench set is kept, so a bench of
// that field still meets its own check; a field left at zero takes the smallest value Validate accepts
// (types/params.go::Validate): the whole payment held, a one-block reveal delay, the 500 bps audit floor, a bond
// of min_stake and at least 1, and, for a bench that left the dispute path closed, a one-block window with a
// timeout one block past it. A window the bench opened keeps its own timeout, zero included. The smallest values
// bind the fewest other fields (job_retention_blocks reads the window and the timeout).
func optimisticOverlay(p types.Params) types.Params {
	if p.VerificationMode != 0 {
		return p
	}
	p.VerificationMode = 1
	if p.HoldBps == 0 {
		p.HoldBps = 10000
	}
	if p.CommitteeRevealDelay == 0 {
		p.CommitteeRevealDelay = 1
	}
	if p.AuditSampleBps == 0 {
		p.AuditSampleBps = 500
	}
	if p.DisputeWindow == 0 {
		p.DisputeWindow = 1
		if p.AuditResolveTimeout == 0 {
			p.AuditResolveTimeout = 2
		}
	}
	if p.DisputeBond == 0 {
		p.DisputeBond = max(p.MinStake, 1)
	}
	return p
}

// optimisticInForce writes the set in force in the optimistic mode (optimisticOverlay) and returns it, for a
// bench that votes: since G160 MsgUpdateParams takes no set in the redundant mode (Validate) and no vote that
// changes the mode in force (msg_update_params.go::UpdateParams), so a vote bench runs on a chain in mode 1, as
// every chain does.
func optimisticInForce(t *testing.T, k Keeper, ctx context.Context) types.Params {
	t.Helper()
	p, err := k.Params.Get(ctx)
	require.NoError(t, err)
	p = optimisticOverlay(p)
	require.NoError(t, k.Params.Set(ctx, p))
	return p
}

// OptimisticInForce exposes optimisticInForce to the external test package.
func OptimisticInForce(t *testing.T, k Keeper, ctx context.Context) types.Params {
	t.Helper()
	return optimisticInForce(t, k, ctx)
}

// OptimisticOverlay exposes optimisticOverlay to the external test package.
func OptimisticOverlay(p types.Params) types.Params { return optimisticOverlay(p) }

// requireValidButForTheMode is the premise "a set governance could post" for a set a bench writes in the redundant
// mode. Since G160 Validate refuses that mode, so the premise is asserted in two parts: Validate refuses the set
// for its mode, and the same set in the optimistic mode (optimisticOverlay) passes every check. Any other set,
// and a genesis whose params are not in the redundant mode, is held to Validate as it is.
func requireValidButForTheMode(t *testing.T, v interface{ Validate() error }, msgAndArgs ...interface{}) {
	t.Helper()
	refused := func(err error) {
		t.Helper()
		require.ErrorContains(t, err, "verification_mode=0 is refused", msgAndArgs...)
	}
	switch x := v.(type) {
	case types.Params:
		if x.VerificationMode == 0 {
			refused(x.Validate())
			v = optimisticOverlay(x)
		}
	case *types.Params:
		if x.VerificationMode == 0 {
			refused(x.Validate())
			v = optimisticOverlay(*x)
		}
	case types.GenesisState:
		if x.Params.VerificationMode == 0 {
			refused(x.Validate())
			x.Params = optimisticOverlay(x.Params)
			v = x
		}
	case *types.GenesisState:
		if x.Params.VerificationMode == 0 {
			refused(x.Validate())
			c := *x
			c.Params = optimisticOverlay(c.Params)
			v = &c
		}
	}
	require.NoError(t, v.Validate(), msgAndArgs...)
}

// initGenesisButForTheMode imports gs the way a bench written on the redundant set did. A genesis in the refused
// mode is checked to be refused for its mode (genesis.go::InitGenesis validates the params last, after it has
// written the state, so the refusal is read from Params.Validate rather than from a half-written import), then
// imported in the optimistic mode (optimisticOverlay), every other check of the import running, and the bench's
// set written back with Params.Set so the bench goes on with the code it was written on. Any other genesis is
// imported as it is.
func initGenesisButForTheMode(t *testing.T, k Keeper, ctx context.Context, gs types.GenesisState) error {
	t.Helper()
	if gs.Params.VerificationMode != 0 {
		return k.InitGenesis(ctx, gs)
	}
	require.ErrorContains(t, gs.Params.Validate(), "verification_mode=0 is refused")
	posted := gs.Params
	gs.Params = optimisticOverlay(posted)
	if err := k.InitGenesis(ctx, gs); err != nil {
		return err
	}
	return k.Params.Set(ctx, posted)
}

// InitGenesisButForTheMode exposes initGenesisButForTheMode to the external test package.
func InitGenesisButForTheMode(t *testing.T, k Keeper, ctx context.Context, gs types.GenesisState) error {
	t.Helper()
	return initGenesisButForTheMode(t, k, ctx, gs)
}

// validateButForTheMode is Validate of the same set in the optimistic mode (optimisticOverlay), for a params set or
// a genesis. A bench that expects a refusal for its own reason reads it here: on a set in the redundant mode,
// Validate itself now answers with the refusal of the mode, and a bare require.Error would pass for that reason.
func validateButForTheMode(v interface{ Validate() error }) error {
	switch x := v.(type) {
	case types.Params:
		return optimisticOverlay(x).Validate()
	case *types.Params:
		return optimisticOverlay(*x).Validate()
	case types.GenesisState:
		x.Params = optimisticOverlay(x.Params)
		return x.Validate()
	case *types.GenesisState:
		c := *x
		c.Params = optimisticOverlay(c.Params)
		return c.Validate()
	}
	return v.Validate()
}

// ValidateButForTheMode exposes validateButForTheMode to the external test package.
func ValidateButForTheMode(v interface{ Validate() error }) error { return validateButForTheMode(v) }

// RequireValidButForTheMode exposes requireValidButForTheMode to the external test package.
func RequireValidButForTheMode(t *testing.T, v interface{ Validate() error }, msgAndArgs ...interface{}) {
	t.Helper()
	requireValidButForTheMode(t, v, msgAndArgs...)
}
