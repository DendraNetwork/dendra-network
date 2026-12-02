package app

import (
	"math"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"

	jobsmodulekeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
)

// newAnteHandler is the SDK's chain of decorators (`ante.NewAnteHandler`, the one the tx config module
// installs by default) with one option changed: the fee checker, which exempts the miners' work messages
// within their quota (R153). `app_config.go` sets `SkipAnteHandler` so that this one is the only one.
//
// One check runs before that chain: the rule on the staking unbonding time
// (unbonding_floor.go::refuseUnbondingOutsideTheRule), which reads the state only for a transaction that sets
// the staking params, the evidence params or the interchain-accounts host params.
func newAnteHandler(app *App) (sdk.AnteHandler, error) {
	chain, err := ante.NewAnteHandler(ante.HandlerOptions{
		AccountKeeper:   app.AuthKeeper,
		BankKeeper:      app.BankKeeper,
		SignModeHandler: app.txConfig.SignModeHandler(),
		SigGasConsumer:  ante.DefaultSigVerificationGasConsumer,
		TxFeeChecker:    freeWorkFeeChecker(app.JobsKeeper, app.AuthKeeper),
	})
	if err != nil {
		return nil, err
	}
	return func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		if err := app.refuseUnbondingOutsideTheRule(ctx, tx.GetMsgs()); err != nil {
			return ctx, err
		}
		return chain(ctx, tx, simulate)
	}, nil
}

// freeWorkFeeChecker exempts a transaction that pays nothing and that x/jobs recognises as a miner's work
// within the quota (`x/jobs/keeper/free_work.go::FreeWork`): it requires no fee and gets priority 0. Every
// other transaction, a work transaction beyond the quota included, takes the SDK's own rule: in CheckTx
// the fee must reach the validator's minimum gas prices.
//
// It runs inside the fee decorator, before the signatures are verified. The quota it consumes is written
// in the ante's store branch, which the base app drops when a later ante step fails, so a transaction
// with a forged signature consumes nothing. A message that fails after the ante keeps its consumption.
//
// It also tells FreeWork whether the transaction is the signer's first: the account exists with sequence 0
// and the transaction is ordered. The fee decorator runs before the sequence is incremented
// (x/auth/ante/ante.go::NewAnteHandler, SDK v0.54.4), so the sequence read is the one this transaction
// signs; an unordered transaction does not increment it and never counts as a first.
func freeWorkFeeChecker(jobs jobsmodulekeeper.Keeper, accounts ante.AccountKeeper) ante.TxFeeChecker {
	return func(ctx sdk.Context, tx sdk.Tx) (sdk.Coins, int64, error) {
		feeTx, ok := tx.(sdk.FeeTx)
		if !ok {
			return nil, 0, errorsmod.Wrap(sdkerrors.ErrTxDecode, "Tx must be a FeeTx")
		}
		if feeTx.GetFee().IsZero() {
			if sigTx, ok := tx.(authsigning.SigVerifiableTx); ok {
				if signers, err := sigTx.GetSigners(); err == nil {
					fresh := false
					if len(signers) == 1 {
						acc := accounts.GetAccount(ctx, signers[0])
						u, isUnordered := tx.(sdk.TxWithUnordered)
						fresh = acc != nil && acc.GetSequence() == 0 && !(isUnordered && u.GetUnordered())
					}
					free, err := jobs.FreeWork(ctx, tx.GetMsgs(), signers, fresh, feeTx.GetGas())
					if err != nil {
						return nil, 0, err
					}
					if free {
						return sdk.Coins{}, 0, nil
					}
				}
			}
		}
		return validatorMinGasPriceFee(ctx, feeTx)
	}
}

// validatorMinGasPriceFee is the SDK's default fee checker, unexported there
// (`x/auth/ante/validator_tx_fee.go::checkTxFeeWithValidatorMinGasPrices` and `getTxPriority`, SDK
// v0.54.4), restated here so that a transaction that is not exempt is treated exactly as before this ante.
func validatorMinGasPriceFee(ctx sdk.Context, feeTx sdk.FeeTx) (sdk.Coins, int64, error) {
	feeCoins := feeTx.GetFee()
	gas := feeTx.GetGas()
	if ctx.IsCheckTx() {
		minGasPrices := ctx.MinGasPrices()
		if !minGasPrices.IsZero() {
			requiredFees := make(sdk.Coins, len(minGasPrices))
			glDec := sdkmath.LegacyNewDec(int64(gas))
			for i, gp := range minGasPrices {
				fee := gp.Amount.Mul(glDec)
				requiredFees[i] = sdk.NewCoin(gp.Denom, fee.Ceil().RoundInt())
			}
			if !feeCoins.IsAnyGTE(requiredFees) {
				return nil, 0, errorsmod.Wrapf(sdkerrors.ErrInsufficientFee, "insufficient fees; got: %s required: %s", feeCoins, requiredFees)
			}
		}
	}
	return feeCoins, txPriority(feeCoins, int64(gas)), nil
}

// txPriority is the SDK's `getTxPriority`: the smallest gas price among the fee's denominations.
func txPriority(fee sdk.Coins, gas int64) int64 {
	var priority int64
	for _, c := range fee {
		p := int64(math.MaxInt64)
		gasPrice := c.Amount.QuoRaw(gas)
		if gasPrice.IsInt64() {
			p = gasPrice.Int64()
		}
		if priority == 0 || p < priority {
			priority = p
		}
	}
	return priority
}
