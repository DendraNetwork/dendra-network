package minerapp

import (
	"strings"
	"testing"
)

// The plan of a withdrawal says, before the confirmation, that the automatic staking will not stake the withdrawn
// amount again; the page shows the sentence whole, however long the miner's warning is.
func TestStakeWithdrawalPlanShowsTheAutoStakeSentence(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	says := "Auto-stake switches off: the stake left, 19.999999 DNDR, is under the minimum of 20 DNDR, and the minimum would stake the withdrawn amount again. Below the required stake the miner receives no jobs."
	warning := "The stake left, 19.999999 DNDR, is under the 20 DNDR the chain requires: the miner stops drawing work and juries until it is staked again. " + says
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":true,"sent":false,"plan":"withdraw 5 DNDR","warning":"`+warning+`"}`)
	r := exchange(s, "POST", "/action", stakeCmd("stake-withdraw-plan", "5000000"), c, tab, nil)
	body := strings.ReplaceAll(r.Body.String(), "&#39;", "'")
	if r.Code != 200 || !strings.Contains(body, "the minimum would stake the withdrawn amount again. Below the required stake the miner receives no jobs.") {
		t.Fatalf("the plan does not show the sentence whole: %d %s", r.Code, r.Body)
	}
}
