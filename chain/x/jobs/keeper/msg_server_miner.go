package keeper

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

func (k msgServer) CreateMiner(ctx context.Context, msg *types.MsgCreateMiner) (*types.MsgCreateMinerResponse, error) {
	// The signer's bytes are decoded once, here, and reused by the identity guard below and by the
	// bond further down. Decoding twice would let the guard and the escrow disagree about which
	// address is being registered if the two calls ever diverged.
	signerBz, err := k.addressCodec.StringToBytes(msg.Creator)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid address: %s", err))
	}

	// Identity guard: the miner id is derived from the signer, never chosen by it.
	//
	// `miner_id` cannot be free text supplied by the party it identifies. Three problems would follow,
	// all closed here:
	//   - Impersonation: nothing would stop a newcomer from registering `m-pc-01` or any name an operator
	//     is already publicly known by, and the registry key is what payouts, the payee journal and
	//     every dashboard read.
	//   - Leakage: the default id would be whatever the client has at hand, often a hostname, recorded
	//     on-chain and public forever.
	//   - Re-entry under a new name: an evicted or slashed identity could come back under a fresh
	//     string from the same key, and nothing on-chain would tie the two together.
	// A derived id makes the address-to-identity binding total and publicly recomputable: anyone can
	// check offline that a given miner id belongs to a given account, with no chain query.
	//
	// This guard deliberately sits before the bond: every check that can refuse the message must fire
	// before `SendCoinsFromAccountToModule` below. The state machine reverts on error, so the order
	// does not affect correctness today; still, a guard downstream of a fund movement is one refactor
	// away from a fund-loss bug, and keeping the order costs nothing.
	//
	// The refusal quotes the expected identifier. An error that only says "wrong id" forces the
	// operator to reimplement the derivation to find out what to send; the answer is already computed
	// here, so it is handed over.
	wantID, derr := types.DeriveMinerID(signerBz)
	if derr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "cannot derive the miner id: "+derr.Error())
	}
	if msg.MinerId != wantID {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			fmt.Sprintf("miner_id must be derived from the signer address, not chosen: expected %q, got %q. One address registers exactly one miner, under exactly one identifier.", wantID, msg.MinerId))
	}

	// Check if the value already exists
	ok, err := k.Miner.Has(ctx, msg.MinerId)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	} else if ok {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "index already set")
	}

	// Minimum bond: refuse a stake below the registration stake, the lower of the miner's and the judge's
	// required stakes at this block time (stake.go::registrationStake): a judge alone registers at its own
	// minimum, and the work draw asks min_stake of whoever it takes (committee.go::drawEligibleAt).
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	now := blockUnix(ctx)
	if req := registrationStake(params, now); msg.Stake < req {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			fmt.Sprintf("stake %d < required stake %d (min_stake %d, judge minimum %d)", msg.Stake, req, params.MinStake, judgeMinStake(params)))
	}
	// The registration cap, before any coin moves (registration_cap.go): a stake at min_stake is not counted.
	if err := k.admitRegistration(ctx, params, msg.Creator, msg.MinerId, msg.Stake, now); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}

	// An empty Operator would make key rotation impossible forever, since RotateMinerKeys checks
	// ownership against it.
	if msg.Operator == "" {
		// The canonical spelling of the signer, whatever spelling the message carries for it.
		if msg.Operator, err = k.addressCodec.BytesToString(signerBz); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, err.Error())
		}
	}
	// The operator signs commits, verdicts and claims and the payout address receives coins: a string that is
	// not an account of this chain would leave the miner unable to work, or its pay undeliverable. Both are
	// checked before the bond, like the identity, and both by payeeAccount: without a payout address the
	// operator is the payee.
	if err := k.payeeAccount("operator", msg.Operator); err != nil {
		return nil, err
	}
	if msg.PayoutAddress != "" {
		if err := k.payoutAccount(msg.PayoutAddress); err != nil {
			return nil, err
		}
	}
	// The models the miner serves, checked before the bond like every other refusal.
	served, err := k.servedList(ctx, params, nil, msg.ServedModels, sdk.UnwrapSDKContext(ctx).BlockHeight())
	if err != nil {
		return nil, err
	}
	// On-chain anchoring of the miner's X25519 encryption key, signed by its account key. The client
	// encrypts the prompt to this pubkey, read on-chain, rather than to the one announced to the relay,
	// which defeats pubkey substitution at the relay (MITM). The anchor is required: a miner registered
	// without one leaves the client nothing to check the relay's key against, and the substitution works
	// again for every job that miner serves (docs/INVARIANTS.md, invariant 2). An empty key is therefore
	// refused like a malformed one: 32 bytes, hex-encoded (types.ValidEncPubkey, the one rule, which the
	// genesis import applies too). Checked before the bond, like every refusal. Rotation reads the same rule
	// with one difference: an empty key in MsgRotateMinerKeys means "unchanged".
	if !types.ValidEncPubkey(msg.EncPubkey) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "invalid enc_pubkey (required: 32 X25519 bytes, hex-encoded)")
	}

	// Real bond: the stake is escrowed as actual coins, from the signer into the jobs module account.
	// A `Stake` field that is only a counter lets a miner declare an enormous stake without depositing
	// anything, and a slash then removes nothing bankable. The bond is a real deposit held by the
	// module: a slash removes it for good, and exit refunds what is left. This fails when the signer
	// lacks the funds, so there is no miner without an effective bond.
	// `signerBz` is the same decode the identity guard used at the top of this function, so the address
	// that pays the bond is by construction the address the miner id was derived from.
	bond := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(msg.Stake)))
	if err := k.bankKeeper.SendCoinsFromAccountToModule(ctx, sdk.AccAddress(signerBz), types.ModuleName, bond); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInsufficientFunds, "bond: "+err.Error())
	}

	// Ed25519 VRF pubkey anchored on-chain (ECVRF): used to prove availability with a verifiable VRF
	// proof, and later for committee selection. Optional; when present, 32 bytes hex.
	if msg.VrfPubkey != "" {
		if b, derr := hex.DecodeString(msg.VrfPubkey); derr != nil || len(b) != 32 {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "invalid vrf_pubkey (expected 32 Ed25519 bytes, hex-encoded)")
		}
	}
	var miner = types.Miner{
		Creator:       msg.Creator,
		MinerId:       msg.MinerId,
		Operator:      msg.Operator,
		Region:        msg.Region,
		Stake:         msg.Stake,
		EncPubkey:     msg.EncPubkey,
		VrfPubkey:     msg.VrfPubkey,
		PayoutAddress: msg.PayoutAddress,
		Served:        served,
	}
	if err := k.Miner.Set(ctx, miner.MinerId, miner); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// Date the registration. Without this date, "never committed" cannot be told apart from
	// "just arrived": the benefit of the doubt then covers registered and sterile identities, the
	// population the vitality guard targets, while the guard only catches miners that produced and
	// then stopped, the honest ones.
	//
	// There is deliberately no `h > 0` guard here. `MinerRegisteredHeight` is compared
	// with `JobPoolFreezeHeight`, which `OpenJob` writes unconditionally. Two anchors that are compared
	// but written under different conditions diverge: at height 0 the job got its anchor and the
	// miner did not, so the miner was excluded from every draw (empty committee, "no primary
	// assigned", settlement impossible). Six end-to-end tests (`CreateMiner`, then `OpenJob`, then
	// `SettleSemantic`) failed on that. Two anchors that are compared must be written by the same
	// code, in the same block, with no asymmetric condition. `uint64(0)` is a valid height
	// ("registered at block 0"), not an absence, and absence keeps its own meaning because no path
	// produces it.
	if err := k.MinerRegisteredHeight.Set(ctx, miner.MinerId, uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// Epoch 16: the registration time says how long the miner is a newcomer, and the stake opens its
	// low-water mark here, so GPU presence pays it nothing for the window it registered in.
	if err := k.MinerRegisteredTime.Set(ctx, miner.MinerId, now); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if err := k.noteStakeChange(ctx, miner.MinerId, 0, miner.Stake); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgCreateMinerResponse{}, nil
}

func (k msgServer) UpdateMiner(ctx context.Context, msg *types.MsgUpdateMiner) (*types.MsgUpdateMinerResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid signer address: %s", err))
	}
	val, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "index not set")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Creator != val.Creator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "incorrect owner")
	}
	// The bond does not change through update, and the handler says so.
	// Since epoch 16 the bond moves through MsgAddStake and MsgUnbondStake (msg_server_stake.go);
	// this handler moves no coins. Discarding `msg.Stake` silently answered an
	// operator asking to reduce its bond with a success and an unchanged escrow. Refusing costs one
	// comparison and tells them where the real path is.
	// The comparison is against an explicit value, not against the field being present. proto3
	// omits a zero, so a client updating only `region` sends `stake` unset, which cannot be told apart
	// from `stake = 0`. Refusing on `msg.Stake != val.Stake` would reject every partial update, the
	// normal case. Zero here means "not asking", and asking for zero is `delete`.
	if msg.Stake != 0 && msg.Stake != val.Stake {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"update-miner cannot change the bond: the escrow is real, and this handler moves no coins. "+
				"To change it, send add-stake or unbond-stake. "+
				"Leave `stake` unset (or equal to the current one) to update the other fields.")
	}
	// Keep accounting, anchored keys and future fields when updating the supplied strings. An empty string
	// keeps the field: proto3 cannot tell an unset field from an empty one.
	miner := val
	if msg.Operator != "" {
		if err := k.payeeAccount("operator", msg.Operator); err != nil { // the payee without a payout address
			return nil, err
		}
		miner.Operator = msg.Operator
	}
	if msg.Region != "" {
		miner.Region = msg.Region
	}
	// Only the Creator reaches this line (the owner check above), so a stolen operator key cannot move the pay.
	if msg.PayoutAddress != "" {
		if err := k.payoutAccount(msg.PayoutAddress); err != nil {
			return nil, err
		}
		miner.PayoutAddress = msg.PayoutAddress
	}
	if err := k.Miner.Set(ctx, miner.MinerId, miner); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "failed to update miner")
	}
	return &types.MsgUpdateMinerResponse{}, nil
}

func (k msgServer) DeleteMiner(ctx context.Context, msg *types.MsgDeleteMiner) (*types.MsgDeleteMinerResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid signer address: %s", err))
	}
	val, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "index not set")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Creator != val.Creator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "incorrect owner")
	}
	// Voluntary exit goes through the same guard as eviction. Without it, DeleteMiner is a back
	// door out of the slash: a disputed primary leaves before the verdict with 100 % of its stake
	// (the evasion hasOpenObligation closes at prune time, reopened through a permissionless path),
	// and a summoned juror can desert its seat. Enough deserters and the seat quorum becomes
	// unreachable forever: the retention and the dispute bond stay escrowed indefinitely, and the
	// griefing is free because exit refunds everything.
	// Fail closed on a store error, like prune: in doubt, nothing is released.
	// The way out is to honour the obligation (vote the verdict, let the audit resolve).
	if obligated, oErr := k.hasOpenObligation(ctx, msg.MinerId); oErr != nil || obligated {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"exit refused: open obligations (retained fee owed, unresolved audit-committee seat, or a job under dispute) — exit becomes possible again once the instance is closed")
	}
	// The remaining bond (after any slash) enters the unbonding queue for the creator, and is paid
	// after stake.unbonding_seconds. An exit is a withdrawal like any other: refunding at once would be a
	// way out of the delay the queue imposes. The exit entry is not bound by max_unbonding_entries, so
	// leaving stays possible whatever the miner queued before.
	// Whatever was already slashed is not refunded: it stayed in the module, in the treasury.
	if val.Stake > 0 {
		params, pErr := k.Params.Get(ctx)
		if pErr != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "params unreadable: the unbonding delay cannot be read")
		}
		if _, err := k.enqueueUnbonding(ctx, msg.MinerId, val.Creator, val.Stake, 0, params.StakeOrZero()); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "queue bond: "+err.Error())
		}
	}
	if err := k.Miner.Remove(ctx, msg.MinerId); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "failed to remove miner")
	}
	// A voluntary exit has to forget what eviction already forgets.
	// `pruneInactiveMiners` removes `MinerLastCommitHeight` when it evicts (miner_vitality.go), while
	// this path removed only the miner record. The id is derived from the signer address,
	// so a miner that leaves and comes back gets the same id and inherits its own stale last-commit
	// height. `eligibleAsJurorInWindow` reads that entry first and, when present, decides alone, so
	// the returning miner is judged on a commit it made before leaving and is drawn for nothing: not
	// work (committee.go), not the jury (audit_committee.go), and it does not count towards the
	// OpenJob floor (pool_freeze.go). Measured on the shipped msg servers: after DeleteMiner then
	// CreateMiner, reg=400000 while lastCommit=100, and the real work draw returns the control miner
	// alone. Eviction eventually clears the entry, but the dead band is the whole pruning window,
	// and a returning operator has no way to see why nothing comes.
	// The error is deliberately ignored: the bond is already queued, and failing here
	// would undo the exit over a bookkeeping entry.
	_ = k.MinerLastCommitHeight.Remove(ctx, msg.MinerId)
	// The other half of what registration wrote: `CreateMiner` writes two per-miner dates, and
	// leaving one behind makes the next reader guess which of them a departed id still carries.
	// It changes no decision today (both readers of `MinerRegisteredHeight` reach it through a live
	// miner, `Miner.Walk` or an id taken from the miner record, and the map is not exported at
	// genesis), so this is residue rather than a wrong answer. Residue in a store that no export
	// prunes is still an entry someone will read one day as a fact about a miner that is gone.
	// Error ignored for the same reason as above: the bond is already queued.
	_ = k.MinerRegisteredHeight.Remove(ctx, msg.MinerId)
	_ = k.MinerLastPresentEpoch.Remove(ctx, msg.MinerId) // a re-registered id starts as a newcomer
	k.clearJudgeState(ctx, msg.MinerId)                  // exit clears the four judge entries
	k.clearStakeState(ctx, msg.MinerId)                  // and the stake mark and registration time
	return &types.MsgDeleteMinerResponse{}, nil
}

// canonicalAccount refuses a string that is not an account address of this chain in its canonical spelling.
// The keeper compares addresses as strings (msg.Creator != miner.Operator), so an upper-case spelling of the
// right account would pass the decode and then match nothing.
func (k Keeper) canonicalAccount(field, addr string) error {
	bz, err := k.addressCodec.StringToBytes(addr)
	if err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("%s %q is not an account address of this chain: %s", field, addr, err))
	}
	again, err := k.addressCodec.BytesToString(bz)
	if err != nil || again != addr {
		return errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("%s %q is not written in its canonical form %q", field, addr, again))
	}
	return nil
}

// payoutAccount refuses a payout address that is not a canonical account of this chain, that is not the 20
// bytes of a key or the 32 of a derived account, or that is a module account (types.ChainModuleAccounts says
// why). InitGenesis applies it too.
func (k Keeper) payoutAccount(addr string) error {
	if err := k.payeeAccount("payout_address", addr); err != nil {
		return err
	}
	bz, _ := k.addressCodec.StringToBytes(addr)
	if len(bz) != 20 && len(bz) != 32 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("payout_address %q holds %d bytes, and an account holds 20 or 32", addr, len(bz)))
	}
	return nil
}

// payeeAccount is the check of every account PayeeOf can name, the payout address and the operator, and so of
// every recipient of held pay (held_pay.go): a canonical account of this chain that is no module account. A
// module that refuses the transfer, as x/bank refuses a blocked one (fee_collector, distribution, the staking
// pools), would leave the pay unpaid, and pay sent to another module would sit beside its funds
// (types.ChainModuleAccounts). The payout address is further held to 20 or 32 bytes (payoutAccount); the
// operator keeps every length the codec accepts, as types.ValidateMinerAccounts does. InitGenesis applies it to
// the held entries it imports.
func (k Keeper) payeeAccount(field, addr string) error {
	if err := k.canonicalAccount(field, addr); err != nil {
		return err
	}
	bz, _ := k.addressCodec.StringToBytes(addr)
	if name, isModule := types.ModuleAccountAt(bz); isModule {
		return errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("%s %q is the account of module %s", field, addr, name))
	}
	return nil
}

// RotateMinerKeys lets the operator replace the anchored pubkeys (X25519 encryption, Ed25519 VRF)
// without a Delete+Create, which would reset Demand to 0 and break the subsidy gate. An empty field
// leaves that key unchanged.
func (k msgServer) RotateMinerKeys(ctx context.Context, msg *types.MsgRotateMinerKeys) (*types.MsgRotateMinerKeysResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid signer address: %s", err))
	}
	val, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "unknown miner")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Creator != val.Operator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only the miner's operator may rotate its keys")
	}
	if msg.NewEncPubkey != "" {
		if !types.ValidEncPubkey(msg.NewEncPubkey) {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "invalid new_enc_pubkey (32 bytes, hex-encoded)")
		}
		val.EncPubkey = msg.NewEncPubkey
	}
	if msg.NewVrfPubkey != "" {
		if b, derr := hex.DecodeString(msg.NewVrfPubkey); derr != nil || len(b) != 32 {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "invalid new_vrf_pubkey (32 bytes, hex-encoded)")
		}
		val.VrfPubkey = msg.NewVrfPubkey
	}
	// Demand, Stake, Operator and Region are kept: only the pubkeys move.
	if err := k.Miner.Set(ctx, msg.MinerId, val); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "failed to rotate miner keys")
	}
	return &types.MsgRotateMinerKeysResponse{}, nil
}
