package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G160 (plongement-scelle, follow-up s3). In verification_mode 0, `Payout` and `FinalizeJob` settle on equal
// result strings. Since G154 a primary commit anchors the hash of its embedding, which names the miner, so two
// honest miners never anchor the same string, and the only majority left is accounts that post the same
// string: 64 zeros from several identities take the stake. The redundant mode is therefore refused by
// `Params.Validate`, which a genesis (`GenesisState.Validate`, `keeper/genesis.go::InitGenesis`) and every
// parameter vote (`keeper/msg_update_params.go::UpdateParams`) go through, and the shipped set is the optimistic
// one.
func TestValidateRefusesTheRedundantMode(t *testing.T) {
	p := types.DefaultParams()
	p.VerificationMode = 0
	require.ErrorContains(t, p.Validate(), "verification_mode=0 is refused")

	gs := types.DefaultGenesis()
	gs.Params.VerificationMode = 0
	require.ErrorContains(t, gs.Validate(), "verification_mode=0 is refused", "a genesis cannot start a chain in the redundant mode")

	p.VerificationMode = 2
	require.ErrorContains(t, p.Validate(), "verification_mode must be 1", "a mode above 1 stays refused")
}

// The shipped set is optimistic and valid on its own, so `init` writes a genesis the chain accepts.
func TestDefaultParamsAreOptimistic(t *testing.T) {
	p := types.DefaultParams()
	require.Equal(t, uint64(1), p.VerificationMode)
	require.NoError(t, p.Validate())
	require.NoError(t, types.DefaultGenesis().Validate())
	// Each field mode 1 requires, read from the set rather than restated: a default that drifted below one of
	// these floors would be refused by Validate above.
	require.Equal(t, uint64(10000), p.HoldBps, "the whole payment held until the audit is final")
	require.Greater(t, p.CommitteeRevealDelay, uint64(0), "a deferred reveal")
	require.Greater(t, p.DisputeBond, uint64(0), "disputing is never free")
	require.Greater(t, p.AuditResolveTimeout, p.DisputeWindow, "a dispute that can be opened has a deadline")
}
