package app

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The judges of the mainnet genesis (consensus epoch 16, S5).
//
// The builder writes no value of the mainnet (genesis_mainnet.go): the table gives them. What it can do is
// refuse a table that contradicts a decision. Two are the owner's and are checked here:
//   - the juries vote sealed from the first block (G58): a jury in the open can be copied, and a jury opened
//     unsealed keeps its rules to the end, so a chain that starts in the open starts with copyable audits;
//   - G90 is armed at 5000 points of the retained part (R166, 2026-11-08): an honest primary of an audit
//     its jury could not conclude is paid half of its part, from the Reserve.
//
// The phase lengths and the number of rounds are the table's, under the module's own validation, which
// refuses a sealed jury with a phase of zero blocks or zero rounds.

// MainnetUnwoundHonestPayBps is the G90 rate the owner decided for the genesis (R166).
const MainnetUnwoundHonestPayBps = 5000

// checkMainnetJudges refuses a jobs.params object that does not seal the juries or does not arm G90 at the
// decided rate.
func checkMainnetJudges(jobsParams json.RawMessage) error {
	var p struct {
		SealedVerdicts      bool            `json:"sealed_verdicts"`
		UnwoundHonestPayBps json.RawMessage `json:"unwound_honest_pay_bps"`
	}
	if err := json.Unmarshal(jobsParams, &p); err != nil {
		return fmt.Errorf("table: params.jobs.params: %w", err)
	}
	if !p.SealedVerdicts {
		return fmt.Errorf("table: jobs.params.sealed_verdicts is false: the mainnet juries vote sealed from the first block (G58)")
	}
	bps, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(string(p.UnwoundHonestPayBps)), `"`), 10, 64)
	if err != nil {
		return fmt.Errorf("table: jobs.params.unwound_honest_pay_bps is not an integer: %w", err)
	}
	if bps != MainnetUnwoundHonestPayBps {
		return fmt.Errorf("table: jobs.params.unwound_honest_pay_bps is %d, and the genesis value decided is %d (R166)", bps, MainnetUnwoundHonestPayBps)
	}
	return nil
}
