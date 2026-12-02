package app

import (
	"testing"

	"cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Rule: the chain-level accounting check counts the judges' share a job retains as a debt of the jobs
// module, as its keeper twin does (x/jobs/keeper/jobs_surplus_judge_share_test.go). Its users,
// simulation_checks_test.go and chain_checks_simulation_test.go, would otherwise read retained judges'
// shares as surplus and let a deficit of that size pass.
func TestAppJobsSurplusCountsTheJudgesShare(t *testing.T) {
	state, validators, _, _ := sanctionGenesis(t)
	c := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	defer c.app.Close()
	ctx := c.headCtx()
	k := c.app.JobsKeeper
	balance := c.app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(jobstypes.ModuleName), "udndr").Amount

	before, err := jobsSurplus(ctx, k, balance)
	require.NoError(t, err, "premise: the genesis jobs module is backed")
	require.NoError(t, k.HeldJudgeShare.Set(ctx, "jJudgeShare", 800))
	after, err := jobsSurplus(ctx, k, balance.Add(math.NewInt(800)))
	require.NoError(t, err)
	require.Equal(t, before.Int64(), after.Int64(), "800 more coins and an 800 debt leave the surplus where it was")

	short := balance.Add(math.NewInt(799)).Sub(before)
	_, err = jobsSurplus(ctx, k, short)
	require.ErrorContains(t, err, "jobs underbacked", "one udndr short of the retained judges' share is a deficit")
}
