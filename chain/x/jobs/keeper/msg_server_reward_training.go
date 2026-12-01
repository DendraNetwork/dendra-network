package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// RewardTraining is dormant: it refuses every message, from any signer, the module authority included,
// and touches no state.
//
// It used to let the authority credit `Units * 10` to the `training_paid` pool for a miner. Nothing on
// chain proved that the training compute happened (no spot check, no redundancy, no verdict), so every
// such credit was a payout recorded without verification. The message is kept registered rather than
// removed because removing it would change the message registry, the Msg service descriptor and the
// autocli surface the genesis ships with, for no gain over a handler that cannot succeed.
//
// `Pools.TrainingPaid` is therefore never credited by a transaction and never read by the chain code,
// which reward_training_dormant_test.go::TestTrainingPaidHasNoReaderG98 enforces. The genesis import
// still writes the Pools record as a whole, so a genesis file could carry a non-zero value; the query
// then shows it and nothing pays it. Paying for training needs
// its own verification design and its own decision first; it is not a matter of re-enabling this body.
func (msgServer) RewardTraining(_ context.Context, _ *types.MsgRewardTraining) (*types.MsgRewardTrainingResponse, error) {
	return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
		"reward-training is dormant: no on-chain verification of training work exists, so nothing is paid for it")
}
