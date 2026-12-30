package fit

// The card budget includes weights, cache and load overhead at the registered settings.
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

// KVMB rounds the cache required for all concurrent slots up to whole MiB.
func KVMB(contextTokens, slots uint, kvType string) uint64 {
	share, known := kvShare[kvType]
	if !known {
		share = kvShare["f16"]
	}
	bytes := uint64(contextTokens) * uint64(slots) * kvCeilingBytesPerToken * share[0]
	return (bytes + share[1]*(1<<20) - 1) / (share[1] * (1 << 20))
}

// BudgetMB includes the weights and cache at the selected settings.
func BudgetMB(weightsMB uint64, s Settings, kvType string) uint64 {
	kv := KVMB(s.ContextTokens, s.NumParallel, kvType)
	base := weightsMB + kv
	surplus := (base*SurplusPercent + 99) / 100
	return base + surplus + EmbedderMB + LoadOverheadMB
}

// ClassPercent allows for the difference between marketed card capacity and reported memory.
const ClassPercent = 98

// ClassMB enforces the registry's minimum card class even when the model would fit a smaller card.
func (e Entry) ClassMB() uint64 {
	if e.MinMemMB > maxCardMB {
		return e.MinMemMB
	}
	return (e.MinMemMB*ClassPercent + 99) / 100
}

// FitsCard checks the card class and available memory.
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

// NeedMB uses the weights and cache budget when known and the registry minimum otherwise.
func (e Entry) NeedMB() uint64 {
	if e.WeightsMB == 0 {
		return e.MinMemMB
	}
	s, _ := settingsOf(e)
	return BudgetMB(e.WeightsMB, s, e.KVCacheType)
}
