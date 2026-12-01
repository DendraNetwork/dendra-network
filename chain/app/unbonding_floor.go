package app

import (
	"encoding/json"
	"fmt"
	"math"
	"time"

	errorsmod "cosmossdk.io/errors"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/authz"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	icahosttypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/host/types"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// The rule on `staking.params.unbonding_time`: it is at least unbondingTimeFloor and at least the evidence
// window of the consensus params in force (evidenceWindow). It is checked in a genesis, and in every message that
// sets the staking params or the evidence params, in both directions.
//
// Below one block, the chain stops. A validator that leaves the active set in the EndBlock of H starts
// unbonding there and still signs H+1, because CometBFT applies a validator update two heights later.
// When `unbonding_time` is no longer than the time between H and H+1, the unbonding matures in the
// EndBlock of H+1 (x/staking/keeper/validator.go::UnbondAllMatureValidators, sdk v0.54.4), and a
// validator with no shares left is deleted. Block H+2 then carries a last commit signed by a validator
// the state no longer knows, and two handlers fail on it on every node, at every round:
//   - `baseapp.ValidateVoteExtensions` cannot find its key, so the proposer injects no envelope and
//     ProcessProposal rejects the block (vote_extensions.go::newProcessProposalHandler);
//   - the slashing BeginBlocker (x/slashing/abci.go, `IsValidatorJailed`) returns ErrNoValidatorFound,
//     so FinalizeBlock fails even for a block that some handler had accepted.
//
// The second one sits in the SDK, below anything a ProcessProposal fallback could exempt, so the guard
// is on the parameter. `unbonding_floor_test.go::TestUnbondingAtMostOneBlockStopsTheChain` replays the
// stop and its boundary: it happens exactly when `unbonding_time` is at most the block interval.
//
// Below the evidence window, a double signer keeps its stake. x/evidence drops a piece of evidence only when
// it is older than both bounds of the evidence params (x/evidence/keeper/infraction.go, `ageDuration >
// MaxAgeDuration && ageBlocks > MaxAgeNumBlocks`), and it slashes nothing once the validator is unbonded
// (`validator.IsUnbonded()`). A validator that signs twice and unbonds at once is out of reach after
// `unbonding_time`, while its evidence is still valid for the larger of the two bounds.
const unbondingTimeFloor = 24 * time.Hour

// evidenceBlockInterval converts the block bound of the evidence params into time. It is the target block interval
// of x/chaintime, which `block_interval_table_test.go::TestTargetBlockSecondsIsTheTables` holds equal to the one the
// mainnet genesis table assumes (`block_interval.seconds`, timeout_commit 5 s, about 5.02 s measured on the
// testnet); `unbonding_floor_test.go::TestEvidenceBlockIntervalIsTheTables` reads the table again. A chain slower
// than this stretches the block bound in time, and the rule is then short by that much.
const evidenceBlockInterval = time.Duration(chaintime.TargetBlockSeconds) * time.Second

// evidenceWindow is how long a piece of evidence stays valid under ev: the larger of its two bounds, the block
// bound at evidenceBlockInterval. A block bound too large for a duration gives the largest duration.
func evidenceWindow(ev cmtproto.EvidenceParams) time.Duration {
	blocks := time.Duration(0)
	if ev.MaxAgeNumBlocks > 0 {
		if ev.MaxAgeNumBlocks > math.MaxInt64/int64(evidenceBlockInterval) {
			blocks = time.Duration(math.MaxInt64)
		} else {
			blocks = time.Duration(ev.MaxAgeNumBlocks) * evidenceBlockInterval
		}
	}
	return max(ev.MaxAgeDuration, blocks)
}

// checkUnbondingTimeFloor refuses an unbonding time below unbondingTimeFloor.
func checkUnbondingTimeFloor(d time.Duration) error {
	if d < unbondingTimeFloor {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"staking unbonding_time %s is below the floor of %s: a validator could be deleted while it still signs, and the chain would stop",
			d, unbondingTimeFloor)
	}
	return nil
}

// checkUnbondingAgainstWindow refuses an unbonding time shorter than an evidence window.
func checkUnbondingAgainstWindow(ubt, window time.Duration) error {
	if ubt < window {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"staking unbonding_time %s is below the evidence window %s: a validator could sign twice and unbond before its evidence expires",
			ubt, window)
	}
	return nil
}

// paramChanges is what a set of messages would set: the unbonding times and the evidence windows.
type paramChanges struct {
	ubts, windows []time.Duration
}

func (c paramChanges) empty() bool { return len(c.ubts) == 0 && len(c.windows) == 0 }

// icaHostBypassTypes are the messages an interchain-accounts host must not be allowed to execute: they set the
// params of the rule, or carry messages that do. The host executes without an ante, and its allow list reads
// only the outer type (ibc-go v11, host/keeper/relay.go).
var icaHostBypassTypes = []string{
	icahosttypes.AllowAllHostMsgs,
	sdk.MsgTypeURL(&govv1.MsgSubmitProposal{}),
	sdk.MsgTypeURL(&authz.MsgExec{}),
	sdk.MsgTypeURL(&stakingtypes.MsgUpdateParams{}),
	sdk.MsgTypeURL(&consensustypes.MsgUpdateParams{}),
}

// icaHostOpensBypass reports whether host params let the host execute one of icaHostBypassTypes.
func icaHostOpensBypass(p icahosttypes.Params) (string, bool) {
	if !p.HostEnabled {
		return "", false
	}
	for _, allowed := range p.AllowMessages {
		for _, bypass := range icaHostBypassTypes {
			if allowed == bypass {
				return allowed, true
			}
		}
	}
	return "", false
}

// collectParamChanges walks messages, and every message nested in them, and adds what they set to out. A message
// that opens the interchain-accounts host to icaHostBypassTypes is refused here, and so is a nested message that
// cannot be unpacked, since nothing could tell what it sets.
//
// The staking params and the evidence params can only be set by the gov module account, and a message carrying
// that authority reaches its keeper by three paths that start in a transaction: a proposal's messages, executed
// by x/gov without an ante; an authz MsgExec, in a proposal (grantee gov) or in a transaction (a grant made by a
// proposal); and a proposal submitted by a proposal. Two more paths have no transaction: the interchain-accounts
// host, closed at genesis (genesis_mainnet_ibc.go, R225) and refused here when a proposal would open it to the
// rule's messages; and a genesis that carries a proposal in its vote, which refuseGenesisUnbondingOutsideTheRule
// reads. The depth is bounded by the decoder (codectypes.MaxUnpackAnyRecursionDepth).
func collectParamChanges(msgs []sdk.Msg, out *paramChanges) error {
	for _, msg := range msgs {
		switch m := msg.(type) {
		case *stakingtypes.MsgUpdateParams:
			out.ubts = append(out.ubts, m.Params.UnbondingTime)
		case *consensustypes.MsgUpdateParams:
			if m.Evidence != nil {
				out.windows = append(out.windows, evidenceWindow(*m.Evidence))
			}
		case *icahosttypes.MsgUpdateParams:
			if t, open := icaHostOpensBypass(m.Params); open {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
					"the interchain accounts host would execute %s without an ante, which bypasses the rule on the staking unbonding time", t)
			}
		case *govv1.MsgSubmitProposal:
			inner, err := m.GetMsgs()
			if err != nil {
				return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a proposal's messages could not be read: "+err.Error())
			}
			if err := collectParamChanges(inner, out); err != nil {
				return err
			}
		case *authz.MsgExec:
			inner, err := m.GetMessages()
			if err != nil {
				return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "an authz exec's messages could not be read: "+err.Error())
			}
			if err := collectParamChanges(inner, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkParamChanges applies the rule to the values `own` sets, against every value that is or may come into
// force: `ubts` and `windows` hold the values in force, those of the proposals still pending, and own's. Every
// unbonding time own sets is at least the floor and every window; every window own sets is at most every
// unbonding time. Counting a pending proposal's values, and own's in any order, is conservative: a proposal that
// raises the unbonding time and the window together is refused against the unbonding time in force, and the
// two changes go in two proposals, in that order.
func checkParamChanges(own paramChanges, ubts, windows []time.Duration) error {
	for _, u := range own.ubts {
		if err := checkUnbondingTimeFloor(u); err != nil {
			return err
		}
		for _, w := range windows {
			if err := checkUnbondingAgainstWindow(u, w); err != nil {
				return err
			}
		}
	}
	for _, w := range own.windows {
		for _, u := range ubts {
			if err := checkUnbondingAgainstWindow(u, w); err != nil {
				return err
			}
		}
	}
	return nil
}

// proposalPending is the status of a proposal whose messages may still be executed.
func proposalPending(s govv1.ProposalStatus) bool {
	return s == govv1.StatusDepositPeriod || s == govv1.StatusVotingPeriod
}

// refuseUnbondingOutsideTheRule refuses a transaction whose messages would set the staking unbonding time or the
// evidence params against the rule. It runs in the ante handler (ante.go), and reads nothing unless the
// transaction sets one of them. The values it checks against are the ones in force and those of every proposal
// that may still pass: two proposals that each keep the rule against the state could break it together. A state
// that cannot be read refuses the transaction.
func (app *App) refuseUnbondingOutsideTheRule(ctx sdk.Context, msgs []sdk.Msg) error {
	var own paramChanges
	if err := collectParamChanges(msgs, &own); err != nil {
		return err
	}
	if own.empty() {
		return nil
	}
	sp, err := app.StakingKeeper.GetParams(ctx)
	if err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "staking params unreadable, the rule on the unbonding time cannot be checked: "+err.Error())
	}
	cp := app.GetConsensusParams(ctx)
	if cp.Evidence == nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "evidence params unreadable, the rule on the unbonding time cannot be checked")
	}
	var pending paramChanges
	if err := app.GovKeeper.Proposals.Walk(ctx, nil, func(_ uint64, p govv1.Proposal) (bool, error) {
		if !proposalPending(p.Status) {
			return false, nil
		}
		inner, err := p.GetMsgs()
		if err != nil {
			return true, fmt.Errorf("proposal %d: %w", p.Id, err)
		}
		return false, collectParamChanges(inner, &pending)
	}); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "pending proposals unreadable, the rule on the unbonding time cannot be checked: "+err.Error())
	}
	ubts := append(append([]time.Duration{sp.UnbondingTime}, pending.ubts...), own.ubts...)
	windows := append(append([]time.Duration{evidenceWindow(*cp.Evidence)}, pending.windows...), own.windows...)
	return checkParamChanges(own, ubts, windows)
}

// refuseGenesisUnbondingOutsideTheRule applies the rule to a genesis: its staking unbonding time (the module's
// default of 21 days when it has no staking section), the evidence window of its consensus params, and the
// values every proposal of its gov state that may still pass would set. A genesis without consensus params, which
// CometBFT never sends, is judged on the floor alone.
func refuseGenesisUnbondingOutsideTheRule(cdc codec.JSONCodec, appState []byte, cp *cmtproto.ConsensusParams) error {
	if len(appState) == 0 {
		return nil // nothing to read; the module genesis decides, as it did before this guard
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(appState, &state); err != nil {
		return fmt.Errorf("genesis app state: %w", err)
	}
	var all paramChanges
	ubt := stakingtypes.DefaultParams().UnbondingTime
	if raw, ok := state[stakingtypes.ModuleName]; ok {
		var st stakingtypes.GenesisState
		if err := cdc.UnmarshalJSON(raw, &st); err != nil {
			return fmt.Errorf("genesis staking state: %w", err)
		}
		ubt = st.Params.UnbondingTime
	}
	all.ubts = append(all.ubts, ubt)
	if cp != nil && cp.Evidence != nil {
		all.windows = append(all.windows, evidenceWindow(*cp.Evidence))
	}
	if raw, ok := state[govtypes.ModuleName]; ok {
		var gov govv1.GenesisState
		if err := cdc.UnmarshalJSON(raw, &gov); err != nil {
			return fmt.Errorf("genesis gov state: %w", err)
		}
		for _, p := range gov.Proposals {
			if p == nil || !proposalPending(p.Status) {
				continue
			}
			inner, err := p.GetMsgs()
			if err != nil {
				return fmt.Errorf("genesis: proposal %d: %w", p.Id, err)
			}
			if err := collectParamChanges(inner, &all); err != nil {
				return fmt.Errorf("genesis: proposal %d: %w", p.Id, err)
			}
		}
	}
	if err := checkParamChanges(all, all.ubts, all.windows); err != nil {
		return fmt.Errorf("genesis: %w", err)
	}
	return nil
}
