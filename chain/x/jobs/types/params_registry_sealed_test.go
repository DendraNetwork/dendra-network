package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s13 (C2 of the review of follow-up s1): an enforced model registry requires
// sealed verdicts. With juries voting in the open, a human dispute on an optimistic job can be decided by the
// re-inference of the job's model by its redo jury (msg_server_adjudicate.go::AdjudicateDispute, the M4
// fallback), and that path does not depend on the judge; once the judge is revoked, the registry closes the
// whole adjudication and a cheater the re-inference would have convicted is paid. Sealed, a redo jury votes
// through MsgSealVerdict and MsgRevealVerdict, and the path does not exist. The pair is refused wherever the
// parameters are validated, so it can never be stored: a rule added after the genesis would make a stored
// state invalid.

const s13Refusal = "enforce_model_registry requires sealed_verdicts"

// s13Sealed arms sealed verdicts with the phases the mainnet genesis table posts (verdict_commit_blocks 120,
// verdict_reveal_blocks 60) and a single round.
func s13Sealed(p types.Params) types.Params {
	p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 120, 60, 1
	return p
}

func TestG8S13_AnEnforcedRegistryRequiresSealedVerdicts(t *testing.T) {
	for name, base := range map[string]types.Params{"redundant": types.DefaultParams(), "optimistic": e14Mode1()} {
		armed := base
		armed.EnforceModelRegistry = true
		require.ErrorContains(t, armed.Validate(), s13Refusal, "%s: the registry armed, juries in the open", name)
		gs := types.DefaultGenesis()
		gs.Params = armed
		require.ErrorContains(t, gs.Validate(), s13Refusal, "%s: refused by the genesis validation too", name)

		// The witnesses: the registry armed with sealed juries, sealed juries alone, and both off.
		require.NoError(t, s13Sealed(armed).Validate(), "%s: armed and sealed", name)
		require.NoError(t, s13Sealed(base).Validate(), "%s: sealed alone", name)
		require.NoError(t, base.Validate(), "%s: both off", name)
	}
}
