package keeper

import (
	"context"
	"encoding/hex"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Test hooks of the rejudge cost bench (o1_rejudge_cost_test.go). Compiled by go test only.

// CloseRevokedJudgeAuditsForTest runs the rejudge pass of height h (audit_judge_revoked.go::closeRevokedJudgeAudits)
// on the seed EndBlock derives for that height, so the bench measures that pass alone.
func (k Keeper) CloseRevokedJudgeAuditsForTest(ctx context.Context, h int64) error {
	return k.closeRevokedJudgeAudits(ctx, h, k.EndBlockSeedForTest(ctx, h))
}

// EndBlockSeedForTest is the seed EndBlock (abci.go) hands every pass of height h.
func (k Keeper) EndBlockSeedForTest(ctx context.Context, h int64) string {
	ah := hex.EncodeToString(sdk.UnwrapSDKContext(ctx).HeaderInfo().AppHash)
	if ah == "" {
		ah = "genesis"
	}
	return k.committeeBaseSeed(ctx, fmt.Sprintf("%s:%d", ah, h))
}
