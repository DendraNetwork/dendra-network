package fit

// The budget of a model (G150) is the card memory it asks to be served at the configuration its record pins: its
// weights, the embedder the engine loads beside it, the engine's own load overhead, the KV cache of the pinned
// context and slots, and a light surplus. It replaces the flat share of the card (85 percent) the kit kept for
// every model: a share that was too tight for a small model on a small card and too loose for a large one on a
// large card, because the headroom a model needs does not grow with the card.
//
// Every figure below is an assumption written down, not a reading of an engine: the weights are the registry's
// own (the size of the weights artifact of the record), the other figures are bounds. The measures that replace
// them (the load overhead and the KV cache of each model on a real card) are a follow-up of the chantier, and the
// protocol that takes them is docs/chantiers/reglages-kit/measurement-protocol.md.
const (
	// EmbedderMB is the embedder the engine loads beside the work model: the 274 290 656 bytes of its file, rounded
	// up (nomic-embed-text, the genesis record; its own context is inside LoadOverheadMB).
	EmbedderMB = 262
	// LoadOverheadMB is what the engine takes on top of the files: the driver's context on the card and the compute
	// buffers of one batch. A bound, to be measured.
	LoadOverheadMB = 512
	// SurplusPercent is the light surplus kept over the sum of the weights and the KV cache, so that a model that
	// fits to the megabyte does not fail on the first long prompt.
	SurplusPercent = 2
)

// kvShare is the part of the f16 KV cache of a token that a cache of this type takes, as a fraction. A type this
// table does not hold is read as f16, the largest: an unknown type never lowers the budget.
var kvShare = map[string][2]uint64{
	"f16":  {1, 1},
	"q8_0": {1, 2},
	"q4_0": {1, 4},
}

// KVMB is the KV cache, in MB and rounded up, of slots requests of context tokens each, for a cache of type
// kvType, bounded by kvCeilingBytesPerToken (f16) for the largest model of the registry. A model with a smaller
// cache per token takes less; no record carries that figure, so the bound is the budget's.
func KVMB(contextTokens, slots uint, kvType string) uint64 {
	share, known := kvShare[kvType]
	if !known {
		share = kvShare["f16"]
	}
	bytes := uint64(contextTokens) * uint64(slots) * kvCeilingBytesPerToken * share[0]
	return (bytes + share[1]*(1<<20) - 1) / (share[1] * (1 << 20))
}

// BudgetMB is the card memory a model of weightsMB asks at the settings s with a KV cache of type kvType: the sum of
// the weights, EmbedderMB, LoadOverheadMB and the KV cache, plus SurplusPercent of the weights and the cache,
// rounded up. It is the one formula: the probe's table (deploy/hw_probe.sh::MODEL_BUDGET) is held to it by a
// test.
func BudgetMB(weightsMB uint64, s Settings, kvType string) uint64 {
	kv := KVMB(s.ContextTokens, s.NumParallel, kvType)
	base := weightsMB + kv
	surplus := (base*SurplusPercent + 99) / 100
	return base + surplus + EmbedderMB + LoadOverheadMB
}

// ClassPercent is the share of a card class a card of that class reaches it at: a card of 8 GB reports a little less
// than 8192 MB (8188), so a card reaches the class of a model at 98 percent of the memory its record declares. It is
// the probe's class threshold (the ladder of deploy/hw_probe.sh, ceil(class x 0.98)); the two differ by at most 1 MB, where
// the probe rounds twice (a test holds the gap).
const ClassPercent = 98

// ClassMB is the card class the registry declares for the entry (min_mem_mb, the card memory the model is made for)
// at ClassPercent: the least card total the entry is picked on. It is no budget: whether the model fits what the
// card has free is NeedMB's. The class keeps a model made for a larger card off a smaller one that happens to have
// the room (a Q6 model, of the 32 GB class, on a 24 GB card), which the network's classes and prices do not
// serve. A figure above any card is kept as it is, so that it fits none.
func (e Entry) ClassMB() uint64 {
	if e.MinMemMB > maxCardMB {
		return e.MinMemMB
	}
	return (e.MinMemMB*ClassPercent + 99) / 100
}

// FitsCard reports whether the entry can be served on the card now: the card reaches the entry's class on its total,
// and the memory the driver reports free holds the entry's budget.
func (e Entry) FitsCard(c Card) bool {
	return c.TotalMB >= e.ClassMB() && e.NeedMB() <= Usable(c)
}

// ShortOn is how many MB the card lacks to serve the entry: the larger of what its total lacks of the class and what
// its free memory lacks of the budget; 0 when the entry fits.
func (e Entry) ShortOn(c Card) uint64 {
	var short uint64
	if class := e.ClassMB(); c.TotalMB < class {
		short = class - c.TotalMB
	}
	if need, free := e.NeedMB(), Usable(c); need > free {
		short = max(short, need-free)
	}
	return short
}

// NeedMB is the card memory the entry asks. With the weights known (WeightsMB, from the registry's artifact) it is
// the budget of the model at the settings a pick of it starts from (settingsOf: the record's own, else Safe). An
// entry without them, a table of a bench or a record with no weights artifact, has only the registry's min_mem_mb,
// which is the figure the record declares for the card memory the model needs, and that is the need.
func (e Entry) NeedMB() uint64 {
	if e.WeightsMB == 0 {
		return e.MinMemMB
	}
	s, _ := settingsOf(e)
	return BudgetMB(e.WeightsMB, s, e.KVCacheType)
}
