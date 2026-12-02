package keeper

import (
	"context"

	"cosmossdk.io/collections"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// EffectiveJobExpiryForTest is policy_params.go::effectiveJobExpiry, the expiry the keeper applies.
func EffectiveJobExpiryForTest(p types.Params) int64 { return effectiveJobExpiry(p) }

// The refusals of the shared refund, by name (job_expiry.go).
var (
	ErrRefundNotHeldForTest = errRefundNotHeld
	ErrRefundNoFeeForTest   = errRefundNoFee
)

// DeclarationMaxPerBlockForTest is job_expiry.go::declarationMaxPerBlock, the judgements of one end blocker.
const DeclarationMaxPerBlockForTest = declarationMaxPerBlock

// RefundUnservedJobForTest is job_expiry.go::refundUnservedJob, the refund the declaration and the expiry
// pass share.
func (k Keeper) RefundUnservedJobForTest(ctx context.Context, jobId string, job *types.Job, source string) (uint64, error) {
	return k.refundUnservedJob(ctx, jobId, job, source)
}

// WriteRawAnswerAnchorForTest stores raw bytes as the answer anchor of a job, the one way a test reaches an
// anchor that cannot be decoded: every write path of the module encodes a valid value.
func (k Keeper) WriteRawAnswerAnchorForTest(ctx context.Context, jobId string, raw []byte) error {
	bz, err := collections.EncodeKeyWithPrefix(k.JobAnswerAnchor.GetPrefix(), k.JobAnswerAnchor.KeyCodec(), jobId)
	if err != nil {
		return err
	}
	return k.storeService.OpenKVStore(ctx).Set(bz, raw)
}
