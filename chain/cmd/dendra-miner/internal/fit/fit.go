// Package fit selects the largest registered model that fits the free memory of a card.
package fit

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

// Card class uses total memory. A model must also fit the free memory after other workloads.

// Keep the safe context length fixed across machines.
const ContextTokens = 4096

// The fallback covers two f16 values per head dimension across 64 layers, 8 heads and 128 dimensions.
const kvCeilingBytesPerToken = 2 * 64 * 8 * 128 * 2

const maxCardMB = 1 << 24

// Entry is what the choice reads of one registered model.
type Entry struct {
	ID string
	// MinMemMB is the registry's min_mem_mb: the card memory the model needs at its pinned configuration,
	// with one request in flight.
	MinMemMB uint64
	// WeightsMB is the size of the weights rounded up to whole MiB.
	WeightsMB uint64
	// KVCacheType is the cache type the record pins (compute.kv_cache_type); "" when it pins none, read as f16.
	KVCacheType string
	// Settings are the settings the registry pins for the model (its compute configuration: context_tokens and
	// parallel_slots); nil when the record pins none, and the pick then starts from Safe.
	Settings *Settings
}

// Card is one card as the choice reads it, in MB.
type Card struct {
	Fingerprint string
	Name        string
	TotalMB     uint64
	// Use the free reading directly. Total minus used includes memory reserved by the driver.
	FreeMB uint64
	// UsedMB includes memory held by other workloads.
	UsedMB uint64
}

// Empty is the card as it would be with nothing else on it: what the driver reports free plus what is in
// use, never more than the card.
func (c Card) Empty() Card {
	c.FreeMB = min(c.TotalMB, c.FreeMB+c.UsedMB)
	c.UsedMB = 0
	return c
}

// Unread is a card the choice leaves out, and why.
type Unread struct {
	Fingerprint string
	Why         string
}

// FromHW matches free memory to the card fingerprint and reports incomplete readings.
func FromHW(cards []hw.Card, free map[string]uint64) ([]Card, []Unread) {
	var out []Card
	var left []Unread
	for _, c := range cards {
		total, used := c.Numbers["memory_total_mb"], c.Numbers["memory_used_mb"]
		if total == nil {
			left = append(left, Unread{c.Fingerprint, "the card's memory is unread"})
			continue
		}
		totalMB, ok := megabytes(*total, maxCardMB)
		if !ok || totalMB == 0 {
			left = append(left, Unread{c.Fingerprint, fmt.Sprintf("the card's memory is not a card's: %d MB", *total)})
			continue
		}
		if used == nil {
			left = append(left, Unread{c.Fingerprint, "the memory in use is unread"})
			continue
		}
		// The bound is the card's own total, so a negative use, which would turn into a huge one once
		// unsigned, and a use above the card are both left out.
		usedMB, ok := megabytes(*used, *total)
		if !ok {
			left = append(left, Unread{c.Fingerprint, fmt.Sprintf("the memory in use is not the card's: %d of %d MB", *used, *total)})
			continue
		}
		f, haveFree := free[c.Fingerprint]
		switch {
		case !haveFree:
			left = append(left, Unread{c.Fingerprint, "the free memory is unread"})
		case f > totalMB:
			left = append(left, Unread{c.Fingerprint, fmt.Sprintf("the free memory is above the card's: %d of %d MB", f, totalMB)})
		default:
			card := Card{Fingerprint: c.Fingerprint, TotalMB: totalMB, FreeMB: f, UsedMB: usedMB}
			if n := c.Text["name"]; n != nil {
				card.Name = *n
			}
			out = append(out, card)
		}
	}
	return out, left
}

// megabytes is a figure of the hardware reading as an unsigned count of MB, ok only from 0 to limit: the
// sign is checked before the conversion, so a negative figure never turns into a huge one.
func megabytes(v, limit int64) (uint64, bool) {
	if v < 0 || v > limit {
		return 0, false
	}
	return uint64(v), true
}

// ReadFree uses the driver's free reading because total minus used can include reserved memory.
func ReadFree(run hw.Run) (map[string]uint64, error) {
	rc, out, errText, err := run([]string{"nvidia-smi", "--query-gpu=uuid,memory.free", "--format=csv,noheader,nounits"}, hw.SMITimeout)
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return nil, fmt.Errorf("nvidia-smi refused the free memory query: %s", strings.TrimSpace(errText+out))
	}
	free := map[string]uint64{}
	for _, line := range strings.Split(out, "\n") {
		uuid, mem, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok {
			continue
		}
		n, perr := strconv.ParseUint(strings.TrimSpace(mem), 10, 64)
		if perr != nil {
			continue
		}
		free[hw.Fingerprint(strings.TrimSpace(uuid))] = n
	}
	return free, nil
}

// ReadDisplay distinguishes an unknown display state from a card with no active display.
func ReadDisplay(run hw.Run) map[string]bool {
	display := map[string]bool{}
	rc, out, _, err := run([]string{"nvidia-smi", "--query-gpu=uuid,display_active", "--format=csv,noheader,nounits"}, hw.SMITimeout)
	if err != nil || rc != 0 {
		return display
	}
	for _, line := range strings.Split(out, "\n") {
		uuid, state, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok {
			continue
		}
		switch strings.TrimSpace(state) {
		case "Enabled":
			display[hw.Fingerprint(strings.TrimSpace(uuid))] = true
		case "Disabled":
			display[hw.Fingerprint(strings.TrimSpace(uuid))] = false
		}
	}
	return display
}

// Usable checks the driver's free memory. The model budget already includes overhead.
func Usable(c Card) uint64 {
	if c.TotalMB == 0 || c.TotalMB > maxCardMB || c.FreeMB > c.TotalMB {
		return 0
	}
	return c.FreeMB
}

// Settings are the settings the kit starts from. Only what the registry does not pin is here.
type Settings struct {
	// NumParallel is the requests the engine serves at once; each holds its own KV cache, so more than one
	// takes memory the entry's minimum does not count.
	NumParallel uint
	// ContextTokens sets the context the engine opens for this model.
	ContextTokens uint
}

// Safe supplies a single slot and bounded context when the registry leaves compute settings open.
func Safe() Settings { return Settings{NumParallel: 1, ContextTokens: ContextTokens} }

func (s Settings) Env() []string {
	return []string{fmt.Sprintf("OLLAMA_NUM_PARALLEL=%d", s.NumParallel), fmt.Sprintf("OLLAMA_CONTEXT_LENGTH=%d", s.ContextTokens)}
}

var (
	// ErrNoCard: no card could be read, so no pick is made.
	ErrNoCard = errors.New("no card could be read")
	// ErrNothingFits: no entry of the catalog fits any card; see NothingFitsError.
	ErrNothingFits = errors.New("no registered model fits this machine")
	// ErrUnknownModel: the operator named a model the catalog does not hold.
	ErrUnknownModel = errors.New("the model is not in the registry")
	// ErrBadCatalog: the catalog is not one a pick can be made from.
	ErrBadCatalog = errors.New("the catalog is not usable")
)

// NothingFitsError says how far the machine is from the smallest model.
type NothingFitsError struct {
	// SmallestMB is the smallest need among the entries (NeedMB), UsableMB the most any card offers now.
	SmallestMB, UsableMB uint64
	// IfEmpty helps distinguish a busy card from one that cannot serve a registered model.
	IfEmpty     *Entry
	IfEmptyCard Card
}

func (e *NothingFitsError) Error() string {
	return fmt.Sprintf("%v: the smallest needs %d MB and the best card offers %d MB", ErrNothingFits, e.SmallestMB, e.UsableMB)
}

func (e *NothingFitsError) Is(target error) bool { return target == ErrNothingFits }

// CardFit is what one card could serve.
type CardFit struct {
	Card     Card
	UsableMB uint64
	// Entry is the largest entry that fits this card, nil when none does.
	Entry *Entry
	// EmptyEntry is the largest entry that would fit it with nothing else on it (Card.Empty).
	EmptyEntry *Entry
}

type Choice struct {
	Entry    Entry
	Card     Card
	UsableMB uint64
	// Operator is true when the operator named the model; Fits is false then when the card cannot hold it,
	// by ShortMB, and the caller warns. A default pick always fits.
	Operator bool
	Fits     bool
	ShortMB  uint64
	// FitsIfEmpty is true when an operator's model that does not fit now would fit with nothing else on the card.
	FitsIfEmpty bool
	Settings    Settings
	// Pinned is true when Settings are the entry's own (the registry's compute configuration), false when the
	// entry pins none and Settings is the kit's fallback, Safe.
	Pinned bool
	// Cards is every card read, with what each could serve; Skipped the entries left out of the pick.
	Cards   []CardFit
	Skipped []Skip
	// EmptyEntry is the largest entry any card would hold with nothing else on it. When it is larger than
	// Entry, what is in use on the card cost the pick a model: a desktop, or the miner's own engine.
	EmptyEntry *Entry
}

// largest is the entry of es with the largest need that fits the card (Entry.FitsCard), nil when none; ties go to
// the smaller id, so the answer does not depend on the order of the catalog.
func largest(es []Entry, c Card) *Entry {
	var best *Entry
	for i := range es {
		e := es[i]
		if !e.FitsCard(c) {
			continue
		}
		if best == nil || e.NeedMB() > best.NeedMB() || (e.NeedMB() == best.NeedMB() && e.ID < best.ID) {
			best = &e
		}
	}
	return best
}

// Exclude incomplete records and reject duplicate identifiers before choosing a model.
func usableEntries(entries []Entry) ([]Entry, []Skip, error) {
	var out []Entry
	var skipped []Skip
	seen := map[string]bool{}
	for _, e := range entries {
		switch {
		case strings.TrimSpace(e.ID) == "":
			skipped = append(skipped, Skip{"", "an entry has no id"})
			continue
		case seen[e.ID]:
			return nil, nil, fmt.Errorf("%w: the id %q is listed twice", ErrBadCatalog, e.ID)
		}
		seen[e.ID] = true
		if e.MinMemMB == 0 {
			skipped = append(skipped, Skip{e.ID, "the entry has no min_mem_mb"})
			continue
		}
		if e.Settings != nil && (e.Settings.NumParallel == 0 || e.Settings.ContextTokens == 0) {
			skipped = append(skipped, Skip{e.ID, "the entry's settings name no context or no parallel slot"})
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("%w: no entry has an id and a min_mem_mb (%d left out)", ErrBadCatalog, len(skipped))
	}
	return out, skipped, nil
}

// settingsOf is the settings a pick of e starts from, and whether they are the entry's own: the registry's
// compute configuration when the entry pins one, Safe otherwise.
func settingsOf(e Entry) (Settings, bool) {
	if e.Settings != nil {
		return *e.Settings, true
	}
	return Safe(), false
}

// Pick honors the requested model or chooses the largest eligible model that fits.
func Pick(cards []Card, entries []Entry, want string) (Choice, error) {
	if len(cards) == 0 {
		return Choice{}, ErrNoCard
	}
	var readable []Card
	for _, c := range cards {
		if c.TotalMB > 0 {
			readable = append(readable, c)
		}
	}
	if len(readable) == 0 {
		return Choice{}, ErrNoCard
	}
	entries, skipped, err := usableEntries(entries)
	if err != nil {
		return Choice{}, err
	}
	ch := Choice{Skipped: skipped}
	var best *CardFit
	var emptyCard Card
	var smallest, mostUsable uint64
	for _, e := range entries {
		if smallest == 0 || e.NeedMB() < smallest {
			smallest = e.NeedMB()
		}
	}
	for _, c := range readable {
		cf := CardFit{Card: c, UsableMB: Usable(c)}
		mostUsable = max(mostUsable, cf.UsableMB)
		cf.Entry = largest(entries, c)
		cf.EmptyEntry = largest(entries, c.Empty())
		if cf.EmptyEntry != nil && (ch.EmptyEntry == nil || cf.EmptyEntry.NeedMB() > ch.EmptyEntry.NeedMB()) {
			ch.EmptyEntry, emptyCard = cf.EmptyEntry, c
		}
		ch.Cards = append(ch.Cards, cf)
	}
	if want != "" {
		i := slices.IndexFunc(entries, func(e Entry) bool { return e.ID == want })
		if i < 0 {
			return Choice{}, fmt.Errorf("%w: %q", ErrUnknownModel, want)
		}
		// The operator's model goes to the card with the most to spare.
		for k := range ch.Cards {
			if best == nil || ch.Cards[k].UsableMB > best.UsableMB {
				best = &ch.Cards[k]
			}
		}
		ch.Entry, ch.Card, ch.UsableMB, ch.Operator = entries[i], best.Card, best.UsableMB, true
		ch.Settings, ch.Pinned = settingsOf(ch.Entry)
		ch.Fits = ch.Entry.FitsCard(best.Card)
		if !ch.Fits {
			ch.ShortMB = ch.Entry.ShortOn(best.Card)
			ch.FitsIfEmpty = ch.Entry.FitsCard(best.Card.Empty())
		}
		return ch, nil
	}
	for k := range ch.Cards {
		cf := &ch.Cards[k]
		if cf.Entry == nil {
			continue
		}
		if best == nil || cf.Entry.NeedMB() > best.Entry.NeedMB() ||
			(cf.Entry.NeedMB() == best.Entry.NeedMB() && cf.UsableMB > best.UsableMB) {
			best = cf
		}
	}
	if best == nil {
		return Choice{}, &NothingFitsError{SmallestMB: smallest, UsableMB: mostUsable, IfEmpty: ch.EmptyEntry, IfEmptyCard: emptyCard}
	}
	ch.Entry, ch.Card, ch.UsableMB, ch.Fits = *best.Entry, best.Card, best.UsableMB, true
	ch.Settings, ch.Pinned = settingsOf(ch.Entry)
	return ch, nil
}

func PickFrom(cards []Card, cat *RegistryCatalog, want string) (Choice, error) {
	entries, err := cat.Entries()
	if err != nil {
		return Choice{}, fmt.Errorf("%w: %w", ErrBadCatalog, err)
	}
	return Pick(cards, entries, want)
}

// Skip is an entry the pick leaves out, and why.
type Skip struct {
	ID  string
	Why string
}
