package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The registration cap (G57, R164): at most registration_cap.cap_per_window identities register per
// window of block time, so a farm of identities costs time and not only coins.
//
// Two registrations are not counted and take no place: one from an address that already holds a valid
// card attestation, and one staked at min_stake or more (G125, R209). The cap counts the identities that
// register under min_stake, which the open phase welcomes and a farm gets for the price of gas; a miner
// staked at min_stake has paid the stake the welcome waives. A farm that fills each window first no longer
// keeps out a newcomer that stakes min_stake or holds a card. It still keeps out one that has neither, until
// a window it did not fill: that limit is written, not solved.
//
// A staked registration out of the cap would buy the welcome without a place if its stake could then go
// under min_stake: during the open phase such a withdrawal takes a place in the window, or is refused when
// the window is full (msg_server_stake.go::UnbondStake). Out of the phase min_stake is the required stake
// (stake.go::requiredStake), so with min_stake above 0 every registration is staked at min_stake and the
// cap counts none.
//
// Other ways lead under min_stake without any message of the miner: a slash that is not a cheating
// conviction, a raise of min_stake, a phase extended or reopened (G125). None can be gated, so
// the welcome itself asks for the entry: admitRegistration marks every identity it admits under min_stake
// (WelcomeAdmitted), and while the cap is on the welcome grants a miner below min_stake nothing beyond its
// own stake without that mark or a valid card of its creator (stake.go::welcomeAdmitted). The mark is written whether the cap is on or off,
// so arming the cap later takes nothing from a miner that entered while it was off.

// stakedOutOfCap says whether a stake keeps an identity out of the registration cap: at min_stake or
// more, with min_stake above 0. A min_stake of 0 exempts nobody: every stake would reach it, and the cap
// would count nothing without anyone having chosen that.
func stakedOutOfCap(p types.Params, stake uint64) bool {
	return p.MinStake > 0 && stake >= p.MinStake
}

// admitRegistration counts in the current window the identity minerID that enters without a stake, or refuses
// it past the cap, and marks it admitted into the welcome (WelcomeAdmitted). CreateMiner calls it with the stake
// of the registration, before any coin moves; UnbondStake calls it with a stake of 0 for a withdrawal under
// min_stake during the open phase, before anything is queued, and only for an id without a readable mark
// (welcomeAdmissionRecorded). A stake at min_stake (stakedOutOfCap) is not counted and removes any mark the id
// carried. A cap that is off counts nothing and marks the identity. A valid card counts nothing and removes any
// mark the id carried too: the card admits while it is valid, as the welcome reads it at each grant
// (stake.go::welcomeAdmitted), so an identity that entered by its card keeps the welcome's privileges while the
// card is valid and no longer. A mark would outlive the card, and one card moved from address to address would
// admit identities without bound; a mark left on the id from before, such as one a genesis imported for an id
// without a miner, would outlive it as well. Every branch that admits writes or removes the mark, so the mark of
// an identity is always the one its last registration wrote; a mark that cannot be removed refuses the
// registration.
func (k Keeper) admitRegistration(ctx context.Context, p types.Params, creator, minerID string, stake uint64, now int64) error {
	if stakedOutOfCap(p, stake) {
		return k.WelcomeAdmitted.Remove(ctx, minerID)
	}
	r := p.RegistrationCapOrZero()
	if !r.Enabled {
		return k.WelcomeAdmitted.Set(ctx, minerID)
	}
	if k.validCard(ctx, creator, now) {
		return k.WelcomeAdmitted.Remove(ctx, minerID)
	}
	w, err := k.registrationWindowAt(ctx, r, now)
	if err != nil {
		return err // unreadable: refuse, never count from zero
	}
	if w.Count >= r.CapPerWindow {
		return fmt.Errorf("registration cap reached: %d identities registered in the window that started at %d; the next window opens at %d (unix seconds, block time)",
			w.Count, w.StartTime, w.StartTime+int64(r.WindowSeconds))
	}
	w.Count++
	if err := k.RegistrationWindow.Set(ctx, w); err != nil {
		return err
	}
	return k.WelcomeAdmitted.Set(ctx, minerID)
}

// registrationWindowAt is the window a registration at block time now counts in: the stored one, or a new one
// starting at now. A window that has passed restarts at this block: windows are anchored on the first
// registration after the previous one ended. Like any fixed-window counter, two windows back to back can admit
// twice the cap within less than one window length; over a long time the rate stays at most one cap per window.
func (k Keeper) registrationWindowAt(ctx context.Context, r types.RegistrationCapParams, now int64) (types.RegistrationWindow, error) {
	w, err := k.RegistrationWindow.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return types.RegistrationWindow{StartTime: now}, nil
	} else if err != nil {
		return types.RegistrationWindow{}, err
	}
	if now < w.StartTime || uint64(now-w.StartTime) >= r.WindowSeconds {
		w = types.RegistrationWindow{StartTime: now}
	}
	return w, nil
}

// registrationHasRoom says, without writing, whether admitRegistration would admit a registration of creator
// with this stake at block time now: out of the cap (stakedOutOfCap, a cap that is off, a valid card) or with
// room in the window. The fee exemption of a registration reads it (free_work.go::freeWorkMiner), so a
// registration that the cap refuses pays. A window that cannot be read returns its error, which grants nothing.
func (k Keeper) registrationHasRoom(ctx context.Context, p types.Params, creator string, stake uint64, now int64) (bool, error) {
	r := p.RegistrationCapOrZero()
	if stakedOutOfCap(p, stake) || !r.Enabled || k.validCard(ctx, creator, now) {
		return true, nil
	}
	w, err := k.registrationWindowAt(ctx, r, now)
	if err != nil {
		return false, err
	}
	return w.Count < r.CapPerWindow, nil
}
