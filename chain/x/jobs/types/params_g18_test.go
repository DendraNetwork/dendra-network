package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G18, `job_retention_blocks` (types/params.go::validateJobRetention). 0 keeps the deletion off and always
// validates. A posted value is at most JobRetentionMaxBlocks and at least each window that can still read a
// finished job; each window is made the binding one in turn, its value accepted and one block less refused,
// with the error naming it.
func TestG18Params_JobRetention(t *testing.T) {
	base := func() types.Params {
		p := types.DefaultParams()
		p.JobExpiryBlocks = 100 // the least job_expiry_blocks Validate accepts, so the other windows can bind
		// The least audit timeout the optimistic default accepts, one block after its dispute window (G160).
		p.AuditResolveTimeout = p.DisputeWindow + 1
		return p
	}
	require.NoError(t, base().Validate())

	for name, tc := range map[string]struct {
		set   func(p *types.Params)
		bound uint64
		field string
	}{
		"the compiled expiry": {func(p *types.Params) { p.JobExpiryBlocks = 0 }, types.JobExpiryFallbackBlocks, "the effective job_expiry_blocks"},
		"a posted expiry":     {func(p *types.Params) { p.JobExpiryBlocks = 500 }, 500, "the effective job_expiry_blocks"},
		"the audit deadline":  {func(p *types.Params) { p.AuditResolveTimeout = 300 }, 300, "audit_resolve_timeout"},
		"the appeal deadline": {func(p *types.Params) { p.AuditResolveTimeout, p.AppealWindow = 150, 400 }, 400, "appeal_window"},
		"the unwind age":      {func(p *types.Params) { p.AuditResolveTimeout, p.AuditUnwindBlocks = 150, 600 }, 600, "audit_unwind_blocks"},
	} {
		t.Run(name, func(t *testing.T) {
			p := base()
			tc.set(&p)
			p.JobRetentionBlocks = 0
			require.NoError(t, p.Validate(), "premise: the window alone is valid, and 0 always is")
			p.JobRetentionBlocks = tc.bound
			require.NoError(t, p.Validate(), "at the window")
			p.JobRetentionBlocks = tc.bound - 1
			err := p.Validate()
			require.ErrorContains(t, err, "job_retention_blocks")
			require.ErrorContains(t, err, tc.field)
		})
	}

	// The dispute window cannot bind alone: a posted window requires audit_resolve_timeout above it, which the
	// retention must already reach.
	p := base()
	p.DisputeWindow, p.AuditResolveTimeout = 120, 130
	p.JobRetentionBlocks = 120
	require.ErrorContains(t, p.Validate(), "audit_resolve_timeout")

	p = base()
	for _, v := range []uint64{1 << 32, 100} {
		p.JobRetentionBlocks = v
		require.NoError(t, p.Validate(), "%d", v)
	}
	for _, v := range []uint64{1<<32 + 1, math.MaxUint64} {
		p.JobRetentionBlocks = v
		require.ErrorContains(t, p.Validate(), "job_retention_blocks", "%d", v)
	}
	require.Equal(t, uint64(1<<32), types.JobRetentionMaxBlocks)
}
