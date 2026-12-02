// validator_gate.go keeps the stake of the network in the project's hands until governance opens it:
// staking hooks refuse a delegation from outside the project while public delegation is closed, a
// validator whose operator is outside the project while external validators are closed, and any
// bond that would bring external validators to external_max_bps of the stake.
//
// Only an increase is checked. x/staking calls AfterDelegationModified after a delegation grows and
// after it shrinks (a partial unbonding, a redelegation out), and refusing the second would lock
// delegators in. BeforeDelegationCreated and BeforeDelegationSharesModified record the shares as they
// were, in this module's store, and AfterDelegationModified compares. The record is state: it is
// written and read inside the same message, reverted with it when it fails, and never shared between
// the check and the delivery of a transaction, as memory would be.
//
// What the gate does not see, by design: a slash, and an unbonding or a slash of the project itself,
// can move the external share above the bound without any transaction to refuse.
//
// With the gate params absent (a chain that never set them, or the genesis before this module has
// loaded its params) every hook does nothing: the zero value of the switch is off.
package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// ValidatorGate implements the staking hooks of the gate.
type ValidatorGate struct{ k Keeper }

var _ stakingtypes.StakingHooks = ValidatorGate{}

// ProjectAccounts is the project's accounts of p, sorted by bytes, for IsProjectAccount.
func (k Keeper) ProjectAccounts(p types.Params) ([]sdk.AccAddress, error) {
	return k.projectAccounts(p)
}

// IsProjectAccount tells whether a is one of the sorted accounts ProjectAccounts returns.
func IsProjectAccount(sorted []sdk.AccAddress, a sdk.AccAddress) bool {
	return containsAccount(sorted, a)
}

// ValidatorGateHooks returns the staking hooks of the validator gate.
func (k Keeper) ValidatorGateHooks() ValidatorGate { return ValidatorGate{k: k} }

// gate reads the gate and the project's accounts. on is false when the params are absent or the gate
// is off. A read error other than absence is returned: an unknown gate does not let a bond through.
func (g ValidatorGate) gate(ctx context.Context) (on bool, gp types.ValidatorGateParams, project []sdk.AccAddress, err error) {
	p, err := g.k.Params.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return false, gp, nil, nil
	}
	if err != nil {
		return false, gp, nil, err
	}
	gp = p.ValidatorGateOrZero()
	if !gp.Enabled {
		return false, gp, nil, nil
	}
	if g.k.deps.staking == nil {
		return false, gp, nil, errors.New("emission: the validator gate is on and x/staking is not wired")
	}
	project, err = g.k.projectAccounts(p)
	return err == nil, gp, project, err
}

func pendingKey(del sdk.AccAddress, val sdk.ValAddress) collections.Pair[sdk.AccAddress, sdk.ValAddress] {
	return collections.Join(del, val)
}

func (g ValidatorGate) BeforeDelegationCreated(ctx context.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	on, _, _, err := g.gate(ctx)
	if err != nil || !on {
		return err
	}
	return g.k.GatePending.Set(ctx, pendingKey(del, val), math.LegacyZeroDec())
}

func (g ValidatorGate) BeforeDelegationSharesModified(ctx context.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	on, _, _, err := g.gate(ctx)
	if err != nil || !on {
		return err
	}
	d, err := g.k.deps.staking.GetDelegation(ctx, del, val)
	if err != nil {
		return err
	}
	return g.k.GatePending.Set(ctx, pendingKey(del, val), d.Shares)
}

func (g ValidatorGate) BeforeDelegationRemoved(ctx context.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return g.clearPending(ctx, del, val)
}

func (g ValidatorGate) clearPending(ctx context.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	err := g.k.GatePending.Remove(ctx, pendingKey(del, val))
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	return err
}

func (g ValidatorGate) AfterDelegationModified(ctx context.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	on, gp, project, err := g.gate(ctx)
	if err != nil {
		return err
	}
	if !on {
		return g.clearPending(ctx, del, val)
	}
	// Without a record, the delegation is taken as new: every share it holds is an increase.
	before, err := g.k.GatePending.Get(ctx, pendingKey(del, val))
	switch {
	case errors.Is(err, collections.ErrNotFound):
		before = math.LegacyZeroDec()
	case err != nil:
		return err
	}
	if err := g.clearPending(ctx, del, val); err != nil {
		return err
	}
	d, err := g.k.deps.staking.GetDelegation(ctx, del, val)
	if err != nil {
		return err
	}
	if !d.Shares.GT(before) {
		return nil
	}
	return g.checkBond(ctx, gp, project, del, val)
}

// checkBond decides whether del may add stake to val.
func (g ValidatorGate) checkBond(ctx context.Context, gp types.ValidatorGateParams, project []sdk.AccAddress, del sdk.AccAddress, val sdk.ValAddress) error {
	operator := sdk.AccAddress(val)
	external := !containsAccount(project, operator)
	switch {
	case containsAccount(project, del):
	case bytes.Equal(del, operator):
		if external && !gp.ExternalValidatorsOpen {
			return errorsmod.Wrapf(types.ErrValidatorGate, "external validators are closed: %s is not a project account", operator)
		}
	default:
		if !gp.PublicDelegationOpen {
			return errorsmod.Wrapf(types.ErrValidatorGate, "public delegation is closed: %s is not a project account", del)
		}
	}
	if !external {
		return nil
	}
	// External stake counts whatever the validator's status (an unbonded validator may be bonded at
	// the end of the block); project stake counts only while bonded. Both choices raise the external
	// share, the side the bound protects.
	vals, err := g.k.deps.staking.GetAllValidators(ctx)
	if err != nil {
		return err
	}
	ext, proj := math.ZeroInt(), math.ZeroInt()
	for _, v := range vals {
		bz, err := g.k.deps.staking.ValidatorAddressCodec().StringToBytes(v.OperatorAddress)
		if err != nil {
			return err
		}
		if containsAccount(project, bz) {
			if v.IsBonded() {
				proj = proj.Add(v.Tokens)
			}
			continue
		}
		ext = ext.Add(v.Tokens)
	}
	if ext.MulRaw(10000).GTE(ext.Add(proj).Mul(math.NewIntFromUint64(gp.ExternalMaxBps))) {
		return errorsmod.Wrapf(types.ErrValidatorGate, "external validators would hold %s of %s tokens, at least the %d bps external_max_bps allows",
			ext, ext.Add(proj), gp.ExternalMaxBps)
	}
	return nil
}

func (g ValidatorGate) AfterValidatorCreated(ctx context.Context, val sdk.ValAddress) error {
	on, gp, project, err := g.gate(ctx)
	if err != nil || !on {
		return err
	}
	if !containsAccount(project, sdk.AccAddress(val)) && !gp.ExternalValidatorsOpen {
		return errorsmod.Wrapf(types.ErrValidatorGate, "external validators are closed: %s is not a project account", sdk.AccAddress(val))
	}
	return nil
}

func (ValidatorGate) BeforeValidatorModified(context.Context, sdk.ValAddress) error { return nil }
func (ValidatorGate) AfterValidatorRemoved(context.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}
func (ValidatorGate) AfterValidatorBonded(context.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}
func (ValidatorGate) AfterValidatorBeginUnbonding(context.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}
func (ValidatorGate) BeforeValidatorSlashed(context.Context, sdk.ValAddress, math.LegacyDec) error {
	return nil
}
func (ValidatorGate) AfterUnbondingInitiated(context.Context, uint64) error { return nil }
