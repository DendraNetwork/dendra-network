package app

import (
	"context"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

type s5NoJudges struct{}

func (s5NoJudges) TakeJudgeSeats(context.Context) ([]emissiontypes.JudgeSeat, error) { return nil, nil }

func (s5NoJudges) TakeUnwoundDues(context.Context) ([]emissiontypes.UnwoundDue, error) {
	return nil, nil
}

func (s5NoJudges) PayJudgeSeat(context.Context, string, string, sdk.AccAddress, uint64) error {
	return nil
}

// Consensus epoch 16: the application wires x/jobs as the judges' pay source of x/emission. Without it
// the judges' fees would wait in JudgeFees for good, and every presence epoch would say no_source. The
// setter refuses a second source, so a second attempt panics exactly when the first one happened.
func TestS5_TheAppWiresTheJudgesPaySource(t *testing.T) {
	a := newGuardApp(t, dbm.NewMemDB())
	require.Panics(t, func() { a.EmissionKeeper.SetJudgePaySource(s5NoJudges{}) },
		"the judges' pay source is already set by New")
}
