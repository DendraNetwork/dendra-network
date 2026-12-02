package app

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// x/jobs refuses a payout address at any module account of the application, from a list it holds because it
// cannot import this package. The list is the application's: a module account added here and not there would
// be a payout address the chain accepts.
func TestChainModuleAccountsAreTheApplications(t *testing.T) {
	var app []string
	for name := range GetMaccPerms() {
		app = append(app, name)
	}
	jobs := append([]string(nil), jobstypes.ChainModuleAccounts...)
	sort.Strings(app)
	sort.Strings(jobs)
	require.Equal(t, app, jobs)
}
