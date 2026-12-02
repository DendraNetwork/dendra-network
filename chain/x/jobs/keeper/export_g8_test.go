package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Test hooks for G8. Compiled by go test only, like export_test.go.

// AnswersClosedForTest exposes job_models.go::answersClosed, the criterion the expiry reads.
func (k Keeper) AnswersClosedForTest(ctx context.Context, params types.Params, job types.Job) bool {
	return k.answersClosed(ctx, params, job)
}
