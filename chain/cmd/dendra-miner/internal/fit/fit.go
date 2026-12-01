// Package fit sets the kit to the machine it runs on (G128, minimal): it reads the cards, the memory each has
// and the memory other uses already hold, picks by default the largest model of the registry whose
// min_mem_mb fits, and starts from the one setting that serves without a memory error.
//
// It chooses among models; it never tunes one. What changes an answer (the weights, the quantisation, the
// engine, the compute configuration) is pinned by the registry (G8) and is no setting here: Settings holds
// only what the registry does not pin, and a test lists its fields. Short benches of speed on the machine
// and a setting measured and redone belong to G140, not to this package.
//
// The registry is behind Catalog: RegistryCatalog reads the chain's records (min_mem_mb and the compute
// configuration per model); a Table, read from a file, serves the benches that run off the chain. The choice
// does not know which one it reads.
package fit

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

// BudgetPercent is the share of a card's memory a model may take, the rest being the engine's own headroom
// (the KV cache and the context, and the embedder the engine loads beside the model). It is the probe's
// (deploy/hw_probe.sh, the GPU branch of BUDGET_MB), copied into sites/miner/hardware/tiers.json as
// gpu_budget_percent, and a test compares the two.
//
// The probe and this package answer two questions. The probe judges the class of a card, on its total, so
// that a machine that will run headless is not downgraded because the probe ran from a desktop; its answer
// does not move with what the card holds at that moment. This package picks for the moment: it reads the
// memory the driver reports free and keeps the headroom (Margin) off it, so the two agree on a card nothing
// else uses and part ways, on purpose, on a card that is in use. A test pins both.
const BudgetPercent = 85

// ContextTokens is the context length of the safe setting: fixed, so that it is the same on every machine,
// and small enough that its KV cache fits the headroom (Margin) of the smallest card of the ranges. The
// registry pins the value a model is served with (G8, compute.context_tokens), and a pick of a model whose
// record pins one starts from it; the value here is the kit's fallback for an entry that pins none.
const ContextTokens = 4096

// kvCeilingBytesPerToken is an upper bound on the KV cache of one token, f16, for the largest model of the
// registry (a dense 27B model: 64 layers, 8 KV heads, 128 wide, K and V, 2 bytes). It is an assumption
// written down, not a reading of a model; the bench of the headroom uses it, and the registry's own figure
// replaces it when the record carries one.
const kvCeilingBytesPerToken = 2 * 64 * 8 * 128 * 2

// maxCardMB bounds a reading that can be a card: above it the figure is a misread, not a card.
const maxCardMB = 1 << 24

// Entry is what the choice reads of one registered model.
type Entry struct {
	ID string
	// MinMemMB is the registry's min_mem_mb: the card memory the model needs at its pinned configuration,
	// with one request in flight.
	MinMemMB uint64
	// Settings are the settings the registry pins for the model (its compute configuration: context_tokens and
	// parallel_slots); nil when the record pins none, and the pick then starts from Safe.
	Settings *Settings
}

// Catalog is the models a miner may be set to. RegistryCatalog fills it from the chain's registry; it lists the
// models a miner can serve now, never a judge or an embedder, and never a revoked model.
type Catalog interface {
	Entries() ([]Entry, error)
}

// Table is a fixed catalog: a catalog read from a file (ReadTable), for the benches that run off the chain. Its
// entries pin no settings.
type Table []Entry

// Entries is the table.
func (t Table) Entries() ([]Entry, error) { return slices.Clone(t), nil }

// Card is one card as the choice reads it, in MB.
type Card struct {
	Fingerprint string
	Name        string
	TotalMB     uint64
	// FreeMB is the memory the driver reports free (memory.free). It is not TotalMB - UsedMB: the driver
	// keeps a share for itself that no reading of the memory in use shows.
	FreeMB uint64
	// UsedMB is the memory in use now: a desktop session, other programs, and the miner's own engine if it
	// holds its model. It decides nothing by itself (FreeMB does); it says how much of the card is taken, and
	// gives the card as it would be empty (Empty).
	UsedMB uint64
}

// Margin is the headroom kept off what is free, whatever else runs: the share of the card the budget leaves
// out, in absolute MB. A desktop that takes memory does not shrink the KV cache the model needs.
func Margin(c Card) uint64 { return c.TotalMB * (100 - BudgetPercent) / 100 }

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

// FromHW turns the cards of the hardware reading into the cards the choice reads; free holds the memory the
// driver reports free by card fingerprint (ReadFree). A card whose total, memory in use or free memory is
// unread is left out, never read as zero in use: these figures keep the pick from an out-of-memory failure,
// and an unread figure decides nothing.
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

// ReadFree reads the memory the driver reports free on each card, by card fingerprint: one nvidia-smi query
// of memory.free. A card, or the whole query, that cannot be read is absent from the answer, and FromHW then
// leaves the card out.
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

// ReadDisplay reads, by card fingerprint, whether the card drives a display (nvidia-smi display_active). A
// display holds part of the card's memory as long as it is on, so an 8 GB card that drives the screen serves
// no model (R227). Only "Enabled" and "Disabled" are read; a card with any other answer, or every card when
// the query fails, is absent: unknown, never "no display".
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

// Usable is the memory a model may take on the card now: the budget share of its total, and no more than what
// the driver reports free once the headroom (Margin) is kept. The headroom is taken after other uses, so it
// does not vanish when they are heavy. A card with less free than the headroom offers nothing.
func Usable(c Card) uint64 {
	if c.TotalMB == 0 || c.TotalMB > maxCardMB || c.FreeMB > c.TotalMB {
		return 0
	}
	budget := c.TotalMB * BudgetPercent / 100
	if c.FreeMB <= Margin(c) {
		return 0
	}
	return min(budget, c.FreeMB-Margin(c))
}

// Settings are the settings the kit starts from. Only what the registry does not pin is here.
type Settings struct {
	// NumParallel is the requests the engine serves at once; each holds its own KV cache, so more than one
	// takes memory the entry's minimum does not count.
	NumParallel uint
	// ContextTokens is the context length the engine opens the model with. Left to the engine it follows the
	// card (the engine's default grows with the memory), so the cache would be the card's choice and not the
	// kit's.
	ContextTokens uint
}

// Safe is the setting that serves without a memory error: one request at a time, the case min_mem_mb counts,
// and a context whose KV cache fits the headroom kept off every card. It is the fallback of an entry whose
// record pins no compute configuration (Entry.Settings nil); a model the registry configures starts from its
// own (Choice.Pinned).
func Safe() Settings { return Settings{NumParallel: 1, ContextTokens: ContextTokens} }

// KVCeilingMB is the KV cache, in MB, the setting can ask at most of any model of the registry (see
// kvCeilingBytesPerToken); Margin of a card must hold it.
func (s Settings) KVCeilingMB() uint64 {
	return uint64(s.ContextTokens) * uint64(s.NumParallel) * kvCeilingBytesPerToken / (1 << 20)
}

// Env is the settings as the engine reads them.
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
	// SmallestMB is the smallest min_mem_mb among the entries, UsableMB the most any card offers now.
	SmallestMB, UsableMB uint64
	// IfEmpty is the largest entry the best card would hold with nothing else on it, nil when the card is
	// too small for every entry even then. Set, the verdict is not about the card: something else holds
	// its memory, and may be the miner's own engine.
	IfEmpty *Entry
	// IfEmptyCard is the card IfEmpty would fit, set with it.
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

// Choice is the model, the card and the settings the kit starts from.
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

// largest is the entry of es with the most memory that fits within usable, nil when none; ties go to the
// smaller id, so the answer does not depend on the order of the catalog.
func largest(es []Entry, usable uint64) *Entry {
	var best *Entry
	for i := range es {
		e := es[i]
		if e.MinMemMB > usable {
			continue
		}
		if best == nil || e.MinMemMB > best.MinMemMB || (e.MinMemMB == best.MinMemMB && e.ID < best.ID) {
			best = &e
		}
	}
	return best
}

// usableEntries drops the entries a pick cannot trust: no id, no memory figure, which would fit every card, or
// settings that name no context or no slot, which the engine would read as its own default. A repeated id is a
// catalog that is not one, and so is one with no usable entry.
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

// Pick chooses what the kit serves. With want empty it takes, among all the cards, the largest entry whose
// min_mem_mb fits what the card may use (Usable); on a tie of entries the card with more to spare, then the
// first card. One engine loads one model on one card, so cards are never added together. With want set it
// takes that entry, wherever it fits, and reports whether it does.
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
		if smallest == 0 || e.MinMemMB < smallest {
			smallest = e.MinMemMB
		}
	}
	for _, c := range readable {
		cf := CardFit{Card: c, UsableMB: Usable(c)}
		mostUsable = max(mostUsable, cf.UsableMB)
		cf.Entry = largest(entries, cf.UsableMB)
		cf.EmptyEntry = largest(entries, Usable(c.Empty()))
		if cf.EmptyEntry != nil && (ch.EmptyEntry == nil || cf.EmptyEntry.MinMemMB > ch.EmptyEntry.MinMemMB) {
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
		ch.Fits = ch.Entry.MinMemMB <= ch.UsableMB
		if !ch.Fits {
			ch.ShortMB = ch.Entry.MinMemMB - ch.UsableMB
			ch.FitsIfEmpty = ch.Entry.MinMemMB <= Usable(best.Card.Empty())
		}
		return ch, nil
	}
	for k := range ch.Cards {
		cf := &ch.Cards[k]
		if cf.Entry == nil {
			continue
		}
		if best == nil || cf.Entry.MinMemMB > best.Entry.MinMemMB ||
			(cf.Entry.MinMemMB == best.Entry.MinMemMB && cf.UsableMB > best.UsableMB) {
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

// PickFrom reads the catalog and picks from it.
func PickFrom(cards []Card, cat Catalog, want string) (Choice, error) {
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
