package keeper_test

import "github.com/DendraNetwork/dendra-network/chain/x/emission/types"

// withMiner names the judge of a seat as x/jobs writes it (x/jobs/keeper/judge_pay.go::TakeJudgeSeats), not
// held. held_pay_parity_test.go replaces this file on a trunk tree, whose JudgeSeat has no MinerId.
func withMiner(s *types.JudgeSeat, minerID string) {
	s.MinerId = minerID
	s.Held = false
}
