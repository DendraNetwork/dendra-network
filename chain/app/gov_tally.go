package app

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/address"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	emissionkeeper "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// calculateVoteResults is the vote count of x/gov, supplied to the gov keeper through depinject.
//
// With governance.project_only_tally set in the emission params, only the project votes. The count is
// the SDK's with every vote cast outside project_addresses removed uncounted: a project account
// votes with its own delegations, and a project validator, through its operator's vote, also votes
// with the shares of its delegators, whose own votes no longer count. An external validator casts
// nothing, since its operator is not a project account. The quorum of x/gov is measured against all
// bonded stake, and the project's validators carry their delegators into it, so a public delegation
// to them does not dilute the project's vote out of the quorum.
//
// The switch is read at each tally, so governance turns it off (and opens the vote) by a proposal the
// project passes. Turning it on, or changing the project's accounts while it is on, is refused unless
// those accounts could meet the quorum (projectVotingPowerGuard below), and Validate refuses it with no
// project address: nobody's vote would count, and no proposal could pass again to undo it.
func (app *App) calculateVoteResults(ctx context.Context, k govkeeper.Keeper, proposal govv1.Proposal,
) (math.LegacyDec, math.Int, map[govv1.VoteOption]math.LegacyDec, error) {
	p, err := app.EmissionKeeper.Params.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return math.LegacyZeroDec(), math.ZeroInt(), nil, fmt.Errorf("reading the emission params for the vote count: %w", err)
	}
	var voters []sdk.AccAddress
	if p.GovernanceOrZero().ProjectOnlyTally {
		if voters, err = app.EmissionKeeper.ProjectAccounts(p); err != nil {
			return math.LegacyZeroDec(), math.ZeroInt(), nil, err
		}
	}
	return voteResults(ctx, k, app.StakingKeeper, proposal, voters)
}

// stakingReader is what the count reads of x/staking.
type stakingReader interface {
	ValidatorAddressCodec() address.Codec
	IterateBondedValidatorsByPower(ctx context.Context, fn func(index int64, validator stakingtypes.ValidatorI) (stop bool)) error
	IterateDelegations(ctx context.Context, delegator sdk.AccAddress, fn func(index int64, delegation stakingtypes.DelegationI) (stop bool)) error
}

// voteResults counts the votes of a proposal and removes them. It returns the voting power that voted, the
// power of all bonded validators (x/gov measures the quorum against it) and the results. A nil voters gives the
// count of the SDK (x/gov/keeper/tally.go, NewDefaultCalculateVoteResultsAndVotingPower, sdk v0.54.4);
// TestVoteResultsMatchTheSDKCount compares the two. A non-nil voters gives the same count over their votes
// only: the quorum stays measured against all bonded validators. The voter is read from the key of the vote,
// the address the SDK decodes from the vote itself.
func voteResults(ctx context.Context, k govkeeper.Keeper, sk stakingReader, proposal govv1.Proposal,
	voters []sdk.AccAddress,
) (math.LegacyDec, math.Int, map[govv1.VoteOption]math.LegacyDec, error) {
	// The bonded validators and their power, read as the SDK's count reads them: an operator address that does
	// not decode is skipped there too.
	validators := map[string]govv1.ValidatorGovInfo{}
	totalValPower := math.ZeroInt()
	if err := sk.IterateBondedValidatorsByPower(ctx, func(_ int64, validator stakingtypes.ValidatorI) bool {
		valBz, err := sk.ValidatorAddressCodec().StringToBytes(validator.GetOperator())
		if err != nil {
			return false
		}
		power := validator.GetValidatorPower()
		validators[validator.GetOperator()] = govv1.NewValidatorGovInfo(valBz, power, validator.GetDelegatorShares(),
			math.LegacyZeroDec(), govv1.WeightedVoteOptions{})
		totalValPower = totalValPower.Add(power)
		return false
	}); err != nil {
		return math.LegacyZeroDec(), math.ZeroInt(), nil, err
	}

	projectOnly := voters != nil
	totalVotingPower := math.LegacyZeroDec()
	results := map[govv1.VoteOption]math.LegacyDec{
		govv1.OptionYes:        math.LegacyZeroDec(),
		govv1.OptionAbstain:    math.LegacyZeroDec(),
		govv1.OptionNo:         math.LegacyZeroDec(),
		govv1.OptionNoWithVeto: math.LegacyZeroDec(),
	}

	rng := collections.NewPrefixedPairRange[uint64, sdk.AccAddress](proposal.Id)
	var votesToRemove []collections.Pair[uint64, sdk.AccAddress]
	err := k.Votes.Walk(ctx, rng, func(key collections.Pair[uint64, sdk.AccAddress], vote govv1.Vote) (bool, error) {
		votesToRemove = append(votesToRemove, key)
		voter := key.K2()
		if projectOnly && !emissionkeeper.IsProjectAccount(voters, voter) {
			return false, nil
		}
		valAddrStr, err := sk.ValidatorAddressCodec().BytesToString(voter)
		if err != nil {
			return false, err
		}
		if val, ok := validators[valAddrStr]; ok {
			val.Vote = vote.Options
			validators[valAddrStr] = val
		}
		err = sk.IterateDelegations(ctx, voter, func(_ int64, delegation stakingtypes.DelegationI) bool {
			valAddrStr := delegation.GetValidatorAddr()
			val, ok := validators[valAddrStr]
			if !ok {
				return false
			}
			val.DelegatorDeductions = val.DelegatorDeductions.Add(delegation.GetShares())
			validators[valAddrStr] = val
			votingPower := delegation.GetShares().MulInt(val.BondedTokens).Quo(val.DelegatorShares)
			for _, option := range vote.Options {
				weight, _ := math.LegacyNewDecFromStr(option.Weight)
				results[option.Option] = results[option.Option].Add(votingPower.Mul(weight))
			}
			totalVotingPower = totalVotingPower.Add(votingPower)
			return false
		})
		return false, err
	})
	if err != nil {
		return math.LegacyZeroDec(), math.ZeroInt(), nil, fmt.Errorf("error while iterating delegations: %w", err)
	}
	for _, key := range votesToRemove {
		if err := k.Votes.Remove(ctx, key); err != nil {
			return math.LegacyDec{}, math.ZeroInt(), nil, fmt.Errorf("error while removing vote (%d/%s): %w", key.K1(), key.K2(), err)
		}
	}
	// The validators vote with what their delegators did not vote themselves. The sums are exact
	// fixed-point additions, so the order of the map does not change them.
	for _, val := range validators {
		if len(val.Vote) == 0 {
			continue
		}
		votingPower := val.DelegatorShares.Sub(val.DelegatorDeductions).MulInt(val.BondedTokens).Quo(val.DelegatorShares)
		for _, option := range val.Vote {
			weight, _ := math.LegacyNewDecFromStr(option.Weight)
			results[option.Option] = results[option.Option].Add(votingPower.Mul(weight))
		}
		totalVotingPower = totalVotingPower.Add(votingPower)
	}
	return totalVotingPower, totalValPower, results, nil
}

// projectVotingPowerGuard refuses emission params that count the project only while the project's
// accounts could not meet the quorum of x/gov, which would lock governance for good: no proposal
// could pass, the one that turns the count off included. The project's power is what the count would
// give if every project account voted: the tokens of each bonded validator whose operator is a project
// account, plus the project accounts' own delegations to the other bonded validators.
func (app *App) projectVotingPowerGuard(ctx context.Context, p emissiontypes.Params) error {
	if !p.GovernanceOrZero().ProjectOnlyTally {
		return nil
	}
	project, err := app.EmissionKeeper.ProjectAccounts(p)
	if err != nil {
		return err
	}
	bonded, err := app.StakingKeeper.GetBondedValidatorsByPower(ctx)
	if err != nil {
		return err
	}
	vc := app.StakingKeeper.ValidatorAddressCodec()
	power, total := math.LegacyZeroDec(), math.ZeroInt()
	external := map[string]stakingtypes.Validator{} // lookup only
	for _, v := range bonded {
		total = total.Add(v.Tokens)
		bz, err := vc.StringToBytes(v.OperatorAddress)
		if err != nil {
			return err
		}
		if emissionkeeper.IsProjectAccount(project, bz) {
			power = power.Add(math.LegacyNewDecFromInt(v.Tokens))
			continue
		}
		external[v.OperatorAddress] = v
	}
	for _, a := range project {
		if err := app.StakingKeeper.IterateDelegations(ctx, a, func(_ int64, d stakingtypes.DelegationI) bool {
			if v, ok := external[d.GetValidatorAddr()]; ok && v.DelegatorShares.IsPositive() {
				power = power.Add(d.GetShares().MulInt(v.Tokens).Quo(v.DelegatorShares))
			}
			return false
		}); err != nil {
			return err
		}
	}
	gp, err := app.GovKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	quorum, err := math.LegacyNewDecFromStr(gp.Quorum)
	if err != nil {
		return err
	}
	if !total.IsPositive() || power.LT(quorum.MulInt(total)) {
		return fmt.Errorf("governance.project_only_tally: the project's accounts hold %s of %s bonded tokens, under the quorum %s; "+
			"counted alone they could pass no proposal, this switch's own reversal included", power.TruncateInt(), total, gp.Quorum)
	}
	return nil
}
