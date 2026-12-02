package app

import (
	"testing"

	"cosmossdk.io/log/v2"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
)

// SDK v0.54 refuses an application whose EndBlockers leave x/bank out, but not one that runs it after another
// module; its upgrade guide asks for it first, so this bench pins the position.
func TestBankEndsTheBlockFirst(t *testing.T) {
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	order := app.ModuleManager.OrderEndBlockers
	require.NotEmpty(t, order)
	require.Equal(t, banktypes.ModuleName, order[0], "end blockers: %v", order)
}
