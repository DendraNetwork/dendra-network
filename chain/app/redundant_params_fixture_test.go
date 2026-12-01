package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// appRedundant returns p in verification_mode 0 with the seven fields that the optimistic default sets
// (types/params.go::DefaultParams) back at their zero value: appRedundant(jobstypes.DefaultParams()) is the
// default set before G160, the one the application benches below were written on, as
// x/jobs/keeper/redundant_params_fixture_test.go::redundantTestParams is for the keeper benches. Validate refuses
// that mode since G160, so neither a genesis nor a vote reaches it (keeper/genesis.go::InitGenesis,
// keeper/msg_update_params.go::UpdateParams): a bench writes it with Params.Set, which skips Validate, to keep
// exercising the redundant code it was written on, which stays in the binary, unreachable (scelle-durci,
// follow-up: retire it with its benches).
func appRedundant(p jobstypes.Params) jobstypes.Params {
	p.VerificationMode = 0
	p.HoldBps = 0
	p.CommitteeRevealDelay = 0
	p.AuditSampleBps = 0
	p.DisputeWindow = 0
	p.DisputeBond = 0
	p.AuditResolveTimeout = 0
	return p
}

// appRedundantParams is the default set before G160 (appRedundant).
func appRedundantParams() jobstypes.Params { return appRedundant(jobstypes.DefaultParams()) }

// appRequireSettable is the premise "a set governance could post" of a bench that writes its set with Params.Set.
// A set in the optimistic mode is held to Validate as it is. A set in the redundant mode is held to it in two
// parts: Validate refuses it for its mode, and the same set in the optimistic mode passes every other check, each
// field the bench set kept and each optimistic field it left at zero at the smallest value Validate accepts, as
// x/jobs/keeper/redundant_params_fixture_test.go::optimisticOverlay does.
func appRequireSettable(t *testing.T, p jobstypes.Params) {
	t.Helper()
	if p.VerificationMode != 0 {
		require.NoError(t, p.Validate())
		return
	}
	require.ErrorContains(t, p.Validate(), "verification_mode=0 is refused")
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
	require.NoError(t, p.Validate(), "the same set in the optimistic mode")
}
