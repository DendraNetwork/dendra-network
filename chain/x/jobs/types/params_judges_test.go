package types_test

import (
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A sealed jury's reveal phase takes at least two blocks (minVerdictRevealBlocks): a reveal is simulated on the
// state of the last committed block and delivered one block later at the earliest, and RevealVerdict checks the
// phase at both, so a phase of one block admits no reveal from a client that simulates its transactions (sealed judge
// review C2). Unarmed, the phases are not read.
func TestSealedVerdictsNeedARevealPhaseOfTwoBlocks(t *testing.T) {
	p := types.DefaultParams()
	p.SealedVerdicts, p.VerdictCommitBlocks, p.AuditMaxRounds = true, 120, 1
	for _, k := range []struct {
		blocks uint64
		ok     bool
	}{{0, false}, {1, false}, {2, true}, {60, true}} {
		p.VerdictRevealBlocks = k.blocks
		err := p.Validate()
		if (err == nil) != k.ok {
			t.Errorf("verdict_reveal_blocks %d: %v, want accepted=%v", k.blocks, err, k.ok)
		}
		if k.blocks == 1 && (err == nil || !strings.Contains(err.Error(), "verdict_reveal_blocks 1 < 2")) {
			t.Errorf("a reveal phase of one block is not refused for itself: %v", err)
		}
	}
	p.SealedVerdicts, p.VerdictRevealBlocks = false, 1
	if err := p.Validate(); err != nil {
		t.Fatalf("unarmed, a reveal phase of one block is refused: %v", err)
	}
}
