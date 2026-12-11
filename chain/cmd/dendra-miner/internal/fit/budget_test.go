package fit

import (
	"testing"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
)

// modelsFicheWith is a registry record read whole that carries one weights artifact of each size given.
func modelsFicheWith(sizes ...uint64) models.Fiche {
	var f models.Fiche
	for _, s := range sizes {
		f.Artifacts = append(f.Artifacts, models.Artifact{Role: modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, SizeBytes: s})
	}
	return f
}

// The five models of the genesis registry, by the size of their weights file in bytes (read from the Hugging Face
// file listing of the pinned revisions, 2026-12-10), and the budget each asks at the safe settings.
var decidedBudgets = []struct {
	name         string
	classMB      uint64
	weightsBytes uint64
	weightsMB    uint64
	budgetMB     uint64
}{
	{"text-8gb", 8192, 5302272352, 5057, 6977},
	{"text-12gb", 12288, 7381382240, 7040, 9000},
	{"text-24gb", 24576, 16810714400, 16032, 18172},
	{"text-32gb", 32768, 22430999840, 21392, 23639},
	{"text-48gb", 49152, 29047084320, 27702, 30075},
}

// TestBudgetOfTheDecidedModels pins the formula to figures written out by hand: weights, plus the 4096 token f16 cache
// (1024 MB), plus 2 percent of both rounded up, plus the embedder (262 MB) and the engine's overhead (512 MB).
func TestBudgetOfTheDecidedModels(t *testing.T) {
	for _, m := range decidedBudgets {
		if got := BudgetMB(m.weightsMB, Safe(), "f16"); got != m.budgetMB {
			t.Errorf("%s: %d MB of weights ask %d MB, want %d", m.name, m.weightsMB, got, m.budgetMB)
		}
	}
	// One MB of weights adds at least one MB, and the parts are all in: no part can vanish without a figure moving.
	base := BudgetMB(1000, Safe(), "f16")
	if base != 1000+1024+(2024*2+99)/100+262+512 {
		t.Errorf("the budget of 1000 MB of weights is %d MB", base)
	}
	if BudgetMB(1001, Safe(), "f16") <= base {
		t.Error("a heavier model does not ask more")
	}
	if BudgetMB(1000, Settings{NumParallel: 2, ContextTokens: 4096}, "f16") <= base {
		t.Error("a second slot does not ask more: each holds its own cache")
	}
	if BudgetMB(1000, Settings{NumParallel: 1, ContextTokens: 8192}, "f16") <= base {
		t.Error("a longer context does not ask more")
	}
}

// TestKVCacheTypeScalesTheCache: a quantised cache takes its share of the f16 one, rounded up; a type the table does
// not hold is read as f16, never as a smaller one.
func TestKVCacheTypeScalesTheCache(t *testing.T) {
	for _, c := range []struct {
		kv   string
		want uint64
	}{{"f16", 1024}, {"q8_0", 512}, {"q4_0", 256}, {"", 1024}, {"q2_k", 1024}, {"Q8_0", 1024}} {
		if got := KVMB(4096, 1, c.kv); got != c.want {
			t.Errorf("cache %q: %d MB, want %d", c.kv, got, c.want)
		}
	}
	// Rounded up: a 1-token context at q4_0 still takes a megabyte.
	if got := KVMB(1, 1, "q4_0"); got != 1 {
		t.Errorf("one token at q4_0: %d MB", got)
	}
	if BudgetMB(1000, Safe(), "q8_0") >= BudgetMB(1000, Safe(), "f16") {
		t.Error("a q8_0 cache does not lower the budget")
	}
}

// TestEveryDecidedModelFitsItsOwnClassCard: the model of each class fits the smallest card of its class, the
// threshold the probe uses, with room to spare, and does not reach the class below's card with the room it needs: the
// budget of no decided model is above its class.
func TestEveryDecidedModelFitsItsOwnClassCard(t *testing.T) {
	for i, m := range decidedBudgets {
		e := Entry{ID: m.name, MinMemMB: m.classMB, WeightsMB: m.weightsMB}
		th := e.ClassMB()
		if !e.FitsCard(card(th, 0)) {
			t.Errorf("%s does not fit the smallest card of its class (%d MB): it asks %d MB", m.name, th, e.NeedMB())
		}
		if e.FitsCard(card(th-1, 0)) {
			t.Errorf("%s fits a card one MB under its class", m.name)
		}
		if e.NeedMB() > th {
			t.Errorf("%s asks %d MB, above its class card of %d MB", m.name, e.NeedMB(), th)
		}
		if i > 0 && e.NeedMB() <= decidedBudgets[i-1].budgetMB {
			t.Errorf("%s does not ask more than the class below", m.name)
		}
	}
}

// TestProposedModelsFitTheirCards is the bench of G150's table: the 27B model at IQ3_XXS on a 12 GB card, at IQ4_XS
// on 16 GB, at Q6 on 24 GB and at Q8 on 32 GB, none of which the flat 85 percent share of the card held (it gave
// 10444, 13919, 20879 and 27716 MB), fit their card by their own budget, and none fits the card below. The sizes of
// the two small quantisations are estimates from their bits per weight (3.06 and 4.25 for 27.3 billion
// parameters), to be replaced by the file sizes when the records exist.
func TestProposedModelsFitTheirCards(t *testing.T) {
	for _, c := range []struct {
		name         string
		classMB      uint64
		weightsBytes uint64
		card, below  uint64
		flat85       uint64
	}{
		{"27B IQ3_XXS on 12 GB", 12288, 10_460_000_000, 12288, 8188, 12288 * 85 / 100},
		{"27B IQ4_XS on 16 GB", 16384, 14_520_000_000, 16376, 12288, 16376 * 85 / 100},
		{"27B Q6 on 24 GB", 24576, 22430999840, 24564, 16376, 24564 * 85 / 100},
		{"27B Q8 on 32 GB", 32768, 29047084320, 32607, 24564, 32607 * 85 / 100},
	} {
		e := Entry{ID: c.name, MinMemMB: c.classMB, WeightsMB: (c.weightsBytes + (1 << 20) - 1) >> 20}
		if !e.FitsCard(card(c.card, 0)) {
			t.Errorf("%s: asks %d MB on a card of %d MB", c.name, e.NeedMB(), c.card)
		}
		if e.NeedMB() <= c.flat85 {
			t.Errorf("%s: asks %d MB, which the flat share (%d MB) would have held: the bench no longer shows the gain", c.name, e.NeedMB(), c.flat85)
		}
		if e.FitsCard(card(c.below, 0)) {
			t.Errorf("%s: fits a card of %d MB", c.name, c.below)
		}
		// A program that takes the card's room down to one MB under the budget leaves the model out: the pick says
		// so, and never loads what would fail; with exactly the budget free it fits.
		if e.FitsCard(card(c.card, c.card-e.NeedMB()+1)) {
			t.Errorf("%s: fits a card with one MB less than its budget free", c.name)
		}
		if !e.FitsCard(card(c.card, c.card-e.NeedMB())) {
			t.Errorf("%s: does not fit a card with exactly its budget free", c.name)
		}
	}
}

// TestCatalogCarriesTheWeightsAndTheCacheType: an entry read through the registry has the size of the weights
// artifact and the cache type the record pins; a record with no weights artifact has neither, and then asks its
// min_mem_mb.
func TestCatalogCarriesTheWeightsAndTheCacheType(t *testing.T) {
	q8 := textW("with-weights", 8192, 5302272352)
	q8["compute"] = record{"engine": "ollama-0.34.4", "kv_cache_type": "q8_0", "parallel_slots": 1, "context_tokens": 4096}
	entries, err := (&RegistryCatalog{Chain: registryAt(t, 100, q8, text("no-weights", 6000))}).Entries()
	if err != nil || len(entries) != 2 {
		t.Fatalf("%v %v", err, entries)
	}
	byID := map[string]Entry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	if w := byID["with-weights"]; w.WeightsMB != 5057 || w.KVCacheType != "q8_0" || w.NeedMB() != BudgetMB(5057, Safe(), "q8_0") {
		t.Fatalf("%+v need %d", w, w.NeedMB())
	}
	if n := byID["no-weights"]; n.WeightsMB != 0 || n.NeedMB() != 6000 {
		t.Fatalf("%+v need %d", n, n.NeedMB())
	}
	// A weights artifact with a size that would wrap, or two that add past the largest figure, is no size.
	// The wrapped sum is 5 MiB, not 0, so a sum that does not catch the wrap reads a small model.
	if got := payloadMB(modelsFicheWith(1<<63, 1<<63+5<<20)); got != 0 {
		t.Fatalf("a sum that wraps read as %d MB", got)
	}
	// An artifact with no size is no size: the sum of the others is not the model's, and a budget below the truth
	// would load a model the card cannot hold.
	if got := payloadMB(modelsFicheWith(100<<20, 0)); got != 0 {
		t.Fatalf("a missing size read as %d MB", got)
	}
	if got := payloadMB(modelsFicheWith(100<<20, 3<<20+1)); got != 104 {
		t.Fatalf("two artifacts of 100 MiB and a megabyte over 3 read as %d MB, want 104", got)
	}
}
