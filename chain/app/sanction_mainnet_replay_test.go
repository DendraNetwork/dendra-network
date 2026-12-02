package app

import (
	"fmt"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// sanctionRealLengthReplays is how many pairs of nodes TestSanctionSealedRealLengthReplay replays the stages on.
const sanctionRealLengthReplays = 2

// TestSanctionSealedRealLengthReplay replays the stages of app/sanction_sealed_replay_test.go::sanctionSealedScenarioAt
// at the lengths of the mainnet table (dendra/onchain-staging/mainnet-genesis-table.json), undivided: commit and
// reveal phases of verdict_commit_blocks and verdict_reveal_blocks, the unwind bound audit_unwind_blocks, and the
// table's dispute window and resolve timeout, so that the redo jury concludes at the dispute's own deadline
// (audit_sampling.go::resolveDisputedAudit). TestSanctionReplayAppHashes and TestVRFReplayAppHashes run the same
// stages divided by sanctionSealedPhaseDivisor, which keeps them within their budget. The public tree has no
// table, and there the test is skipped.
func TestSanctionSealedRealLengthReplay(t *testing.T) {
	if sanctionMainnetTable(t) == nil {
		t.Skip("the real-length replay reads the mainnet table, and dendra/onchain-staging is not in this tree")
	}
	state, validators, actors, byID := sanctionGenesis(t)
	for repeat := 0; repeat < sanctionRealLengthReplays; repeat++ {
		t.Run(fmt.Sprintf("replay_%02d", repeat), func(t *testing.T) {
			a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
			b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
			defer a.app.Close()
			defer b.app.Close()
			sanctionCompare(t, a, b, 1, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
			tab := sanctionMainnetTable(t)
			// The sanction scenario's jobs params (app/sanction_replay_test.go::sanctionScenario), with the
			// table's dispute window and resolve timeout. The table's dispute_bond is above the 10 000 000 each
			// actor of sanctionGenesis holds, so the bond stays the scenario's.
			p := jobstypes.DefaultParams()
			p.CommitteeRevealDelay = 1
			p.CommitteeSeedSource = 1
			p.DisputeWindow = tab.number(t, "jobs.params.dispute_window")
			p.AuditResolveTimeout = tab.number(t, "jobs.params.audit_resolve_timeout")
			p.DisputeBond = 1000
			p.HoldBps = 10000
			p.AuditSampleBps = 10000
			p.VerificationMode = 1
			require.NoError(t, p.Validate())
			for _, c := range []*guardChain{a, b} {
				require.NoError(t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
			}
			var messages []sanctionMessage
			for _, miner := range actors[:20] {
				messages = append(messages,
					sanctionMessage{miner, &jobstypes.MsgCreateMiner{Creator: miner.address, Operator: miner.address, MinerId: miner.id, Stake: 100_000, EncPubkey: testEncPubkey}},
					sanctionMessage{miner, &jobstypes.MsgDeclareJudge{Creator: miner.address, MinerId: miner.id, Judge: true}})
			}
			sanctionBlock(t, a, b, messages...)
			sanctionSealedScenarioAt(t, a, b, actors, byID, sanctionBlock, p, tab, 1)
			t.Logf("compared every block through height %d", a.app.LastBlockHeight())
		})
	}
}
