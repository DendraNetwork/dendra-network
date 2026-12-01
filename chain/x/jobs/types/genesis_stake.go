package types

import (
	"fmt"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// validAccount reports whether s names an account (bech32, 20 or 32 bytes), whatever the prefix:
// genesis validation may run before the app sets it.
func validAccount(s string) bool {
	_, bz, err := bech32.DecodeAndConvert(s)
	return err == nil && (len(bz) == 20 || len(bz) == 32)
}

// canonicalAccount is validAccount in the canonical spelling of bech32, lower case: the keeper keys the
// card records by that spelling (keeper/card_proof.go), so an upper-case address would be a record no
// reader finds.
func canonicalAccount(s string) bool {
	return validAccount(s) && s == strings.ToLower(s)
}

// ValidateQueueIdentity checks whom a queue entry is owed to. A withdrawal is paid to the creator its miner id
// derives from, so the id must derive from the recipient. A held entry (keeper/held_pay.go) is pay held for
// the miner's payee, its payout address or its operator, which the id does not derive from: its id must
// still have the form of a derived id, so that the entry names a miner CreateMiner could register.
func ValidateQueueIdentity(e UnbondingEntry) error {
	if !e.Held {
		return ValidateMinerIdentity(e.MinerId, e.Recipient)
	}
	hrp, payload, err := bech32.DecodeAndConvert(e.MinerId)
	if err != nil || hrp != MinerIDHRP || len(payload) != MinerIDPayloadLen {
		return fmt.Errorf("held entry of miner %q: not a derived miner id", e.MinerId)
	}
	return nil
}

// validRecipient checks whom a queue entry is paid to. A withdrawal is paid to its creator, a signer, so an
// account of 20 or 32 bytes (validAccount). Held pay is paid to the miner's payee, its payout address or its
// operator, held to what CreateMiner and UpdateMiner accept for them (ValidateMinerAccounts): an account in its
// canonical spelling, of any length the address codec accepts, and never a module account, which a blocked module
// would refuse at maturity (keeper/msg_server_miner.go::payeeAccount).
func validRecipient(e UnbondingEntry) error {
	if !e.Held {
		if !validAccount(e.Recipient) {
			return fmt.Errorf("invalid recipient %q", e.Recipient)
		}
		return nil
	}
	h, bz, err := bech32.DecodeAndConvert(e.Recipient)
	if err != nil {
		return fmt.Errorf("held pay owed to an invalid recipient %q: %w", e.Recipient, err)
	}
	if again, err := bech32.ConvertAndEncode(h, bz); err != nil || again != e.Recipient {
		return fmt.Errorf("held pay owed to %q, not in its canonical spelling", e.Recipient)
	}
	if err := sdk.VerifyAddressFormat(bz); err != nil {
		return fmt.Errorf("held pay owed to %q: %w", e.Recipient, err)
	}
	if name, isModule := ModuleAccountAt(bz); isModule {
		return fmt.Errorf("held pay owed to %q, the account of module %s", e.Recipient, name)
	}
	return nil
}

// validateStake checks the epoch-16 fields of the genesis.
//
// The queue holds coins that belong to creators, and held pay owed to the payee the creator named last for the
// slice of the hold the pay joined (keeper/held_pay.go::queueHeldPay), so an entry the keeper
// could not pay out is refused here rather than imported: an amount of zero, a duplicated sequence, a recipient
// it could not pay (validRecipient), or a recipient it is not owed to (ValidateQueueIdentity). The number of entries per miner is not bounded here:
// MsgUnbondStake holds a miner to stake.max_unbonding_entries, but an exit and an eviction queue past it on
// purpose (an exit is always possible), and a vote can lower the parameter under what a miner already holds.
// A genesis must accept the state the chain it is exported from can reach.
func (gs GenesisState) validateStake(miners map[string]struct{}) error {
	seqs := make(map[uint64]struct{}, len(gs.UnbondingQueue))
	for _, e := range gs.UnbondingQueue {
		if e.Amount == 0 {
			return fmt.Errorf("unbonding_queue: entry %d has amount 0", e.Seq)
		}
		if _, dup := seqs[e.Seq]; dup {
			return fmt.Errorf("unbonding_queue: duplicated sequence %d", e.Seq)
		}
		seqs[e.Seq] = struct{}{}
		if err := validRecipient(e); err != nil {
			return fmt.Errorf("unbonding_queue: entry %d: %w", e.Seq, err)
		}
		if err := ValidateQueueIdentity(e); err != nil {
			return fmt.Errorf("unbonding_queue: entry %d: %w", e.Seq, err)
		}
		if e.CompletionTime <= 0 {
			return fmt.Errorf("unbonding_queue: entry %d has no completion time", e.Seq)
		}
	}

	seen := make(map[string]struct{}, len(gs.AddressCards))
	for _, c := range gs.AddressCards {
		if !canonicalAccount(c.Address) {
			return fmt.Errorf("address_cards: invalid or non-canonical address %q", c.Address)
		}
		if _, dup := seen[c.Address]; dup {
			return fmt.Errorf("address_cards: duplicated address %q", c.Address)
		}
		seen[c.Address] = struct{}{}
		if c.Card == nil || c.Card.Class == CardClass_CARD_CLASS_UNSPECIFIED || c.Card.ExpiresAt <= 0 {
			return fmt.Errorf("address_cards: %q has no class or no expiry", c.Address)
		}
		// As MsgAttestCards: an attestation has an epoch above 0, or its revocation would leave a mark of 0
		// that address_card_epochs refuses, and the chain's own export would no longer import.
		if c.Card.AttestationEpoch == 0 {
			return fmt.Errorf("address_cards: %q has attestation epoch 0", c.Address)
		}
		if _, known := CardClass_name[int32(c.Card.Class)]; !known {
			return fmt.Errorf("address_cards: %q has an unknown class %d", c.Address, c.Card.Class)
		}
	}

	// The highest card epoch each address was seen at, which a revocation and an expiry keep: without it a
	// revoked card would come back with its own attestation replayed (keeper/card_proof.go).
	epochs := make(map[string]struct{}, len(gs.AddressCardEpochs))
	for _, e := range gs.AddressCardEpochs {
		if !canonicalAccount(e.Key) {
			return fmt.Errorf("address_card_epochs: invalid or non-canonical address %q", e.Key)
		}
		if _, dup := epochs[e.Key]; dup {
			return fmt.Errorf("address_card_epochs: duplicated address %q", e.Key)
		}
		epochs[e.Key] = struct{}{}
		if e.Value == 0 {
			return fmt.Errorf("address_card_epochs: %q has epoch 0", e.Key)
		}
	}

	// The weight each juror was seated with, which the tallies read (keeper/stake.go::seatWeight).
	weights := make(map[[2]string]struct{}, len(gs.SeatWeights))
	for _, w := range gs.SeatWeights {
		if w.Committee == "" || w.MinerId == "" {
			return fmt.Errorf("seat_weights: an entry without a committee or a miner")
		}
		k := [2]string{w.Committee, w.MinerId}
		if _, dup := weights[k]; dup {
			return fmt.Errorf("seat_weights: duplicated seat %q of %q", w.MinerId, w.Committee)
		}
		weights[k] = struct{}{}
	}

	// The challenges each miner passed in its presence window (keeper/presence_source.go): a miner of this
	// genesis, once.
	passed := make(map[string]struct{}, len(gs.PresenceChecksPassed))
	for _, pc := range gs.PresenceChecksPassed {
		if _, ok := miners[pc.MinerId]; !ok {
			return fmt.Errorf("presence_checks_passed: %q is not a miner of this genesis", pc.MinerId)
		}
		if _, dup := passed[pc.MinerId]; dup {
			return fmt.Errorf("presence_checks_passed: duplicated miner %q", pc.MinerId)
		}
		passed[pc.MinerId] = struct{}{}
	}

	// The convictions that withdrew a welcome (keeper/stake.go::welcomeRevoked): a miner id, once per job. The
	// miner need not be in this genesis, since an exit does not lift a conviction; the job is empty for a
	// conviction without one. Neither holds the byte 0, the string delimiter of the store key, which
	// InitGenesis would refuse after this validation passed.
	revoked := make(map[[2]string]struct{}, len(gs.WelcomeRevoked))
	for _, r := range gs.WelcomeRevoked {
		if r.MinerId == "" {
			return fmt.Errorf("welcome_revoked: an entry without a miner")
		}
		if strings.IndexByte(r.MinerId, 0) >= 0 || strings.IndexByte(r.JobId, 0) >= 0 {
			return fmt.Errorf("welcome_revoked: the conviction of %q on job %q holds the byte 0", r.MinerId, r.JobId)
		}
		k := [2]string{r.MinerId, r.JobId}
		if _, dup := revoked[k]; dup {
			return fmt.Errorf("welcome_revoked: duplicated conviction of %q on job %q", r.MinerId, r.JobId)
		}
		revoked[k] = struct{}{}
	}

	// The miners that entered the welcome through the registration cap (keeper/stake.go::welcomeAdmitted): a miner
	// id, once. The miner need not be in this genesis: every registration writes or removes its own mark, a place
	// taken or a cap that is off writes it, a stake at min_stake or a valid card removes it
	// (keeper/registration_cap.go::admitRegistration), so a mark without a miner grants nothing: it does not
	// outlive the registration that brings the miner. An id holding the byte 0 is refused here, as for the
	// convictions.
	admitted := make(map[string]struct{}, len(gs.WelcomeAdmitted))
	for _, id := range gs.WelcomeAdmitted {
		if id == "" {
			return fmt.Errorf("welcome_admitted: an entry without a miner")
		}
		if strings.IndexByte(id, 0) >= 0 {
			return fmt.Errorf("welcome_admitted: the miner %q holds the byte 0", id)
		}
		if _, dup := admitted[id]; dup {
			return fmt.Errorf("welcome_admitted: duplicated miner %q", id)
		}
		admitted[id] = struct{}{}
	}

	if w := gs.RegistrationWindow; w != nil && w.StartTime < 0 {
		return fmt.Errorf("registration_window: negative start time")
	}

	times := make(map[string]struct{}, len(gs.MinerRegisteredTime))
	for _, t := range gs.MinerRegisteredTime {
		if _, ok := miners[t.Key]; !ok {
			return fmt.Errorf("miner_registered_time: %q is not a miner of this genesis", t.Key)
		}
		if _, dup := times[t.Key]; dup {
			return fmt.Errorf("miner_registered_time: duplicated miner %q", t.Key)
		}
		times[t.Key] = struct{}{}
		if t.Unix < 0 {
			return fmt.Errorf("miner_registered_time: %q has a negative time", t.Key)
		}
	}
	return nil
}
