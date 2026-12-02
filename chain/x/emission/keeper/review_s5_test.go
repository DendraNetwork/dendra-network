package keeper_test

// Adversarial review of S5, emission side. Fixtures: s5_judge_pay_test.go, presence_test.go.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// R6. Property: the single outflow cap is shared pro rata only by what the Reserve may actually pay.
// The judges' complement enters `owed` in full (presence.go::runPresenceEpoch), before the judges'
// own cap (judge_pay.go::payouts) cuts it to what the fees leave. With a stock of judges' fees above
// judge_pay_cap_per_epoch, the Reserve pays the judges nothing, yet the phantom complement dilutes
// every other role of the epoch (here a G90 due; GPU and delegator presence the same way).
func TestReviewS5_R6_ACappedComplementStillDilutesTheOtherRoles(t *testing.T) {
	reserve := uint64(18_000_000) // epoch cap = 5000
	f, src := s5Judges(t, reserve, 100_000, 20000, 1000)
	src.seats = []types.JudgeSeat{{Payee: acct("judge-a"), Shares: 1}}
	m := acct("miner-h")
	src.dues = []types.UnwoundDue{{Payee: m, Amount: 5000}}
	ev := f.epoch(t)
	t.Logf("cap=%s owed=%s prorata=%s judge_paid=%s judge_from_reserve=%s unwound_paid=%s",
		ev["cap"], ev["owed"], ev["prorata"], ev["judge_paid"], ev["judge_from_reserve"], ev["unwound_paid"])
	require.Equal(t, "0", ev["judge_from_reserve"], "premise: the judges are paid from their fees only")
	require.Equal(t, "5000", ev["unwound_paid"], "the only Reserve outflow of the epoch is the G90 due, within the cap, and it was cut pro rata against a complement nobody receives")
}
