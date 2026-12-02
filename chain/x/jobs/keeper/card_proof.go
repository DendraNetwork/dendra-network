package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// One identity per proven card (G57, R164, R165).
//
// The hardware registry proves a card (a sealed control task, a fingerprint, then the network
// challenge) and keeps the rule of one card per live identity itself; its fingerprints never leave it.
// The chain reads only what the registry's attestor signs: an address, a class, an expiry and an
// attestation epoch. It lives here, in x/jobs, because every reader is here: the work draw, GPU
// presence, the juries and the registration cap.
//
// Limits, written because nothing on chain can lift them:
//   - the chain trusts the attestor fully. It verifies neither the proof nor the uniqueness of a card,
//     so a stolen attestor key or a faulty registry attests farms, and since no card token is published
//     nothing can be recomputed afterwards;
//   - a card rented for the time of the proof passes;
//   - the attestor key lives on the registry host, holds only this power, and changes by proposal
//     (card_proof.attestor).

// validCard says whether the address holds an attestation that has not expired at this block time.
// An expired or revoked attestation reads as no card; an unreadable one too (rule of zero).
func (k Keeper) validCard(ctx context.Context, address string, now int64) bool {
	c, err := k.AddressCard.Get(ctx, address)
	return err == nil && c.ExpiresAt > now
}

// cardAllows is what each reader asks: true when the reader does not require a card, else whether
// the address holds a valid one.
func (k Keeper) cardAllows(ctx context.Context, address string, required bool, now int64) bool {
	return !required || k.validCard(ctx, address, now)
}

// checkAttestor reads the params and refuses the signer unless it is card_proof.attestor.
func (k Keeper) checkAttestor(ctx context.Context, signer string) (types.Params, error) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return p, errorsmod.Wrap(sdkerrors.ErrLogic, "params unreadable: the attestor cannot be checked")
	}
	att := p.CardProofOrZero().Attestor
	if att == "" || signer != att {
		return p, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only card_proof.attestor may attest or revoke cards")
	}
	return p, nil
}

// canonicalAddress decodes an account address and spells it again the one way the keeper keys cards by:
// the bech32 decoder also accepts the upper-case form, which no reader of m.Creator would look up.
func (k Keeper) canonicalAddress(address string) (string, error) {
	bz, err := k.addressCodec.StringToBytes(address)
	if err != nil {
		return "", err
	}
	return k.addressCodec.BytesToString(bz)
}

// cardEpochMark is the highest attestation epoch seen for the address: the larger of the kept mark and
// the epoch of the card it holds (a card imported without a mark). 0 when neither exists.
func (k Keeper) cardEpochMark(ctx context.Context, address string) (uint64, error) {
	mark, err := k.AddressCardEpoch.Get(ctx, address)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return 0, err
	}
	c, cErr := k.AddressCard.Get(ctx, address)
	if cErr == nil {
		mark = max(mark, c.AttestationEpoch)
	} else if !errors.Is(cErr, collections.ErrNotFound) {
		return 0, cErr
	}
	return mark, nil
}

// removeCard deletes an attestation and its expiry index entry, and keeps its epoch as the address's
// mark: a revoked or expired card stays below every attestation it was not superseded by.
func (k Keeper) removeCard(ctx context.Context, address string, c types.AddressCard) error {
	mark, err := k.cardEpochMark(ctx, address)
	if err != nil {
		return err
	}
	if err := k.keepCardMark(ctx, address, max(mark, c.AttestationEpoch)); err != nil {
		return err
	}
	if err := k.AddressCardByExpiry.Remove(ctx, collections.Join(c.ExpiresAt, address)); err != nil {
		return err
	}
	return k.AddressCard.Remove(ctx, address)
}

// keepCardMark writes the address's mark. A mark of 0 is no mark (every attestation has an epoch above 0)
// and is not written, as address_card_epochs refuses it at genesis.
func (k Keeper) keepCardMark(ctx context.Context, address string, epoch uint64) error {
	if epoch == 0 {
		return nil
	}
	return k.AddressCardEpoch.Set(ctx, address, epoch)
}

// putCard writes an attestation and its expiry index entry, replacing the previous one.
func (k Keeper) putCard(ctx context.Context, address string, c types.AddressCard) error {
	if prev, err := k.AddressCard.Get(ctx, address); err == nil {
		if err := k.AddressCardByExpiry.Remove(ctx, collections.Join(prev.ExpiresAt, address)); err != nil {
			return err
		}
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.AddressCard.Set(ctx, address, c); err != nil {
		return err
	}
	return k.AddressCardByExpiry.Set(ctx, collections.Join(c.ExpiresAt, address))
}

// AttestCards records the registry's attestations. An attestation is recorded only when its epoch is
// above every epoch seen for the address, the revoked and expired ones included (cardEpochMark), so a
// replayed, reordered or late message changes nothing.
func (k msgServer) AttestCards(ctx context.Context, msg *types.MsgAttestCards) (*types.MsgAttestCardsResponse, error) {
	p, err := k.checkAttestor(ctx, msg.Attestor)
	if err != nil {
		return nil, err
	}
	now := blockUnix(ctx)
	maxValidity := p.CardProofOrZero().MaxValiditySeconds
	var recorded uint64
	for i, a := range msg.Attestations {
		addr, aErr := k.canonicalAddress(a.Address)
		if aErr != nil {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "attestation %d: invalid address", i)
		}
		if _, known := types.CardClass_name[int32(a.Class)]; !known || a.Class == types.CardClass_CARD_CLASS_UNSPECIFIED {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "attestation %d: unknown card class %d", i, a.Class)
		}
		// 0 < expires_at - now <= max_validity_seconds: an attestation is a bounded statement.
		if a.ExpiresAt <= now || uint64(a.ExpiresAt-now) > maxValidity {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
				"attestation %d: expires_at %d must be after the block time %d and at most card_proof.max_validity_seconds (%d) later", i, a.ExpiresAt, now, maxValidity)
		}
		if a.AttestationEpoch == 0 {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "attestation %d: epoch 0", i)
		}
		mark, mErr := k.cardEpochMark(ctx, addr)
		if mErr != nil {
			return nil, mErr
		}
		if a.AttestationEpoch <= mark {
			continue // a replay, an older statement or one a revocation ended: the newer one stands
		}
		if err := k.putCard(ctx, addr, types.AddressCard{Class: a.Class, ExpiresAt: a.ExpiresAt, AttestationEpoch: a.AttestationEpoch}); err != nil {
			return nil, err
		}
		if err := k.AddressCardEpoch.Set(ctx, addr, a.AttestationEpoch); err != nil {
			return nil, err
		}
		recorded++
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("cards_attested",
		sdk.NewAttribute("recorded", fmt.Sprint(recorded))))
	return &types.MsgAttestCardsResponse{Recorded: recorded}, nil
}

// RevokeCards removes the attestation of each address at once. The registry revokes the old identity
// of a card (or lets it expire) before it attests the new one: a rule the chain cannot check.
func (k msgServer) RevokeCards(ctx context.Context, msg *types.MsgRevokeCards) (*types.MsgRevokeCardsResponse, error) {
	if _, err := k.checkAttestor(ctx, msg.Attestor); err != nil {
		return nil, err
	}
	var revoked uint64
	for i, raw := range msg.Addresses {
		// The same spelling the attestation was keyed by; an address that does not decode is refused,
		// never answered "revoked=0" as if there were nothing to revoke.
		a, aErr := k.canonicalAddress(raw)
		if aErr != nil {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "address %d: invalid address", i)
		}
		c, err := k.AddressCard.Get(ctx, a)
		if errors.Is(err, collections.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := k.removeCard(ctx, a, c); err != nil {
			return nil, err
		}
		revoked++
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("cards_revoked",
		sdk.NewAttribute("revoked", fmt.Sprint(revoked))))
	return &types.MsgRevokeCardsResponse{Revoked: revoked}, nil
}

// purgeExpiredCards removes the attestations that expired at or before this block time. Reading
// already treats them as no card; the purge only keeps the store from growing.
func (k Keeper) purgeExpiredCards(ctx context.Context, now int64) error {
	var due []collections.Pair[int64, string]
	rng := new(collections.Range[collections.Pair[int64, string]]).EndInclusive(collections.Join(now, "\xff"))
	if err := k.AddressCardByExpiry.Walk(ctx, rng, func(key collections.Pair[int64, string]) (bool, error) {
		due = append(due, key)
		return false, nil
	}); err != nil {
		return err
	}
	for _, key := range due {
		if err := k.AddressCardByExpiry.Remove(ctx, key); err != nil {
			return err
		}
		if c, err := k.AddressCard.Get(ctx, key.K2()); err == nil && c.ExpiresAt == key.K1() {
			// The epoch stays as the address's mark: an expired attestation replayed must not come back.
			mark, mErr := k.cardEpochMark(ctx, key.K2())
			if mErr != nil {
				return mErr
			}
			if err := k.keepCardMark(ctx, key.K2(), max(mark, c.AttestationEpoch)); err != nil {
				return err
			}
			if err := k.AddressCard.Remove(ctx, key.K2()); err != nil {
				return err
			}
		}
	}
	return nil
}
