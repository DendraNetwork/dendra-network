package fit

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The registry of these benches is a fake chain that answers the two reads of models.ReadRegistry with JSON in
// the shape `query modelregistry models --output json` prints: enums by name, a uint64 as a string of digits,
// a uint32 as a number.

// fakeChain answers the two reads of a registry reading and the jobs parameters (models.ReadArmed). It answers
// no other query and never a transaction: the catalog only reads, and a call of either fails the bench.
type fakeChain struct {
	t                       *testing.T
	current, models, params string // JSON answers; "" fails the read
	reads                   int
}

const (
	notEnforced = `{"params":{"enforce_model_registry":false}}`
	enforced    = `{"params":{"enforce_model_registry":true}}`
)

func (f *fakeChain) Read(args ...string) (wire.Object, error) {
	f.reads++
	var answer string
	switch strings.Join(args, " ") {
	case "query modelregistry current-models 0 --output json":
		answer = f.current
	case "query modelregistry models --output json":
		answer = f.models
	default:
		f.t.Fatalf("unexpected read %q", args)
	}
	if answer == "" {
		return nil, errors.New("node unreachable")
	}
	return wire.Parse([]byte(answer))
}

func (f *fakeChain) Query(sub string, pos ...string) (wire.Object, error) {
	if sub != "params" || len(pos) != 0 {
		f.t.Fatalf("the catalog queried %q %q", sub, pos)
	}
	if f.params == "" {
		return nil, errors.New("node unreachable")
	}
	return wire.Parse([]byte(f.params))
}

func (f *fakeChain) Tx(sub string, pos, flags []string) (string, error) {
	f.t.Fatalf("the catalog signed %q", sub)
	return "", nil
}

func (f *fakeChain) Fate(string) (uint64, bool) { return 0, false }

type record = map[string]any

// text is a text model of the registry, active since height 10, served by ollama with one slot and a 4096
// token context.
func text(id string, memMB uint64) record {
	return record{
		"id": id, "kind": "MODEL_KIND_TEXT", "min_mem_mb": strconv.FormatUint(memMB, 10), "activate_height": "10",
		"engines": []any{"ollama-0.34.4"},
		"compute": record{"engine": "ollama-0.34.4", "kv_cache_type": "f16", "parallel_slots": 1, "context_tokens": 4096},
	}
}

// with returns a copy of r with one field set, or removed when the value is nil.
func with(r record, field string, v any) record {
	out := record{}
	for k, x := range r {
		out[k] = x
	}
	if v == nil {
		delete(out, field)
	} else {
		out[field] = v
	}
	return out
}

// withCompute returns a copy of r whose compute configuration holds the given slots and context.
func withCompute(r record, slots, context int) record {
	c := record{"engine": "ollama-0.34.4", "kv_cache_type": "f16", "parallel_slots": slots, "context_tokens": context}
	return with(r, "compute", c)
}

// registryAt is a registry read at the given height, on a chain that does not enforce it.
func registryAt(t *testing.T, height int64, recs ...record) *fakeChain {
	t.Helper()
	b, err := json.Marshal(record{"models": recs})
	if err != nil {
		t.Fatal(err)
	}
	return &fakeChain{t: t, current: fmt.Sprintf(`{"height":"%d"}`, height), models: string(b), params: notEnforced}
}

// ladderIDs are the registry's text models of the benches, one per range of the hardware page: the card class each
// declares (min_mem_mb, as the genesis registry does: 8192, 12288, 24576, 32768 and 49152 MB for the five decided
// models, a 16384 MB class for the made-up 12B model at Q8) and the size of its weights artifact, in bytes. The
// sizes of the decided models are those of the pinned files (deploy/hw_probe.sh::MODEL_BUDGET); the 12B model at Q8
// is a made-up size. The ids stand for the models of the real registry.
var ladderIDs = []struct {
	id           string
	classMB      uint64
	weightsBytes uint64
}{
	{"m-e4b-q4", 8192, 5302272352}, {"m-12b-q4", 12288, 7381382240}, {"m-12b-q8", 16384, 12700000000},
	{"m-27b-q4", 24576, 16810714400}, {"m-27b-q6", 32768, 22430999840}, {"m-27b-q8", 49152, 29047084320},
}

// textW is a text model of the registry that also carries its weights artifact, so that its budget is its own.
func textW(id string, classMB, weightsBytes uint64) record {
	return with(text(id, classMB), "artifacts", []any{record{
		"role": "ARTIFACT_ROLE_WEIGHTS", "path": id + ".gguf", "size_bytes": strconv.FormatUint(weightsBytes, 10),
		"sha256": strings.Repeat("ab", 32), "merkle_root": strings.Repeat("cd", 32),
	}})
}

// ladder is the catalog of the benches, read through the registry as the kit reads it.
func ladder(t *testing.T) Table {
	t.Helper()
	entries, err := (&RegistryCatalog{Chain: ladderChain(t)}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func ids(es []Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.ID)
	}
	return out
}

// TestRegistryCatalogKeepsOnlyTheModelsTheKitCanPick: a text model that is registered, active now, not revoked
// and not at its sunset is a candidate; every other record is left out and says why. A record that the kit
// cannot pick because it is broken (no figure, an unreadable or invalid compute configuration) is Notable: the
// operator is told, where a judge or an embedder left out is the normal case.
func TestRegistryCatalogKeepsOnlyTheModelsTheKitCanPick(t *testing.T) {
	const height = 100
	for _, c := range []struct {
		name    string
		rec     record
		why     string // what the reason says; "" for a record that is kept
		notable bool
	}{
		{"revoked", with(text("x", 9000), "revoked_height", "50"), "revoked", false},
		{"revoked after the reading", with(text("x", 9000), "revoked_height", "500"), "revoked", false},
		{"judge", with(text("x", 9000), "kind", "MODEL_KIND_JUDGE"), "not a text model", false},
		{"embedding", with(text("x", 9000), "kind", "MODEL_KIND_EMBEDDING"), "not a text model", false},
		{"image", with(text("x", 9000), "kind", "MODEL_KIND_IMAGE"), "not a text model", false},
		{"kind given as a number", with(text("x", 9000), "kind", 3), "not a text model", false},
		{"no kind", with(text("x", 9000), "kind", nil), "no kind", true},
		{"unknown kind", with(text("x", 9000), "kind", "MODEL_KIND_HOLOGRAM"), "unreadable", true},
		{"announced, not active yet", with(text("x", 9000), "activate_height", "500"), "not active", false},
		{"active from the next block", with(text("x", 9000), "activate_height", "101"), "not active", false},
		{"never activated", with(text("x", 9000), "activate_height", nil), "not active", false},
		{"sunset past", with(text("x", 9000), "sunset_height", "90"), "sunset", false},
		{"sunset within the margin", with(text("x", 9000), "sunset_height", "110"), "sunset", false},
		{"no min_mem_mb", with(text("x", 9000), "min_mem_mb", nil), "min_mem_mb", true},
		{"zero min_mem_mb", with(text("x", 9000), "min_mem_mb", "0"), "min_mem_mb", true},
		{"min_mem_mb not a figure", with(text("x", 9000), "min_mem_mb", "lots"), "unreadable", true},
		{"no parallel slots", withCompute(text("x", 9000), 0, 4096), "compute", true},
		{"no context", withCompute(text("x", 9000), 1, 0), "compute", true},
		{"too many slots", withCompute(text("x", 9000), 65, 4096), "compute", true},
		{"speculative", with(text("x", 9000), "compute", record{"engine": "ollama-0.34.4", "kv_cache_type": "f16", "speculative": true, "parallel_slots": 1, "context_tokens": 4096}), "speculative", true},
		{"engine not among the model's", with(text("x", 9000), "engines", []any{"other-engine-1"}), "compute", true},
		// The edges that are kept.
		{"active this very block", with(text("x", 9000), "activate_height", "100"), "", false},
		{"sunset beyond the margin", with(text("x", 9000), "sunset_height", "111"), "", false},
		{"no compute (a record of a chain without that field)", with(text("x", 9000), "compute", nil), "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cat := &RegistryCatalog{Chain: registryAt(t, height, text("ok", 6000), c.rec)}
			got, err := cat.Entries()
			if err != nil {
				t.Fatal(err)
			}
			if c.why == "" {
				if !slices.Equal(ids(got), []string{"ok", "x"}) || len(cat.Left()) != 0 {
					t.Fatalf("kept %v, left out %+v", ids(got), cat.Left())
				}
				return
			}
			if !slices.Equal(ids(got), []string{"ok"}) {
				t.Fatalf("entries %v: the record was kept", ids(got))
			}
			left := cat.Left()
			if len(left) != 1 || left[0].ID != "x" || !strings.Contains(left[0].Why, c.why) || left[0].Notable != c.notable {
				t.Fatalf("left out %+v, want x for %q (notable %v)", left, c.why, c.notable)
			}
		})
	}
}

// TestRegistryCatalogReadsTheFigureAndTheSettingsOfTheRecord: an entry carries the registry's min_mem_mb and
// the settings its compute configuration pins, in the order of the ids so that the answer does not depend on
// the order of the registry.
func TestRegistryCatalogReadsTheFigureAndTheSettingsOfTheRecord(t *testing.T) {
	cat := &RegistryCatalog{Chain: registryAt(t, 100, withCompute(text("b", 9200), 2, 8192), text("a", 6000))}
	got, err := cat.Entries()
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %+v", err, got)
	}
	if got[0].ID != "a" || got[0].MinMemMB != 6000 || got[0].Settings == nil || *got[0].Settings != (Settings{NumParallel: 1, ContextTokens: 4096}) {
		t.Fatalf("a: %+v", got[0])
	}
	if got[1].ID != "b" || got[1].MinMemMB != 9200 || got[1].Settings == nil || *got[1].Settings != (Settings{NumParallel: 2, ContextTokens: 8192}) {
		t.Fatalf("b: %+v", got[1])
	}
}

// TestRegistryCatalogReadsTheChainOnce: one Entries call reads the registry once (two reads: the models in force
// and the records), whatever the number of records.
func TestRegistryCatalogReadsTheChainOnce(t *testing.T) {
	f := registryAt(t, 100, text("a", 6000), text("b", 9200))
	if _, err := (&RegistryCatalog{Chain: f}).Entries(); err != nil || f.reads != 2 {
		t.Fatalf("%v, %d reads", err, f.reads)
	}
}

// TestRegistryThatCannotBeReadChoosesNothing: a registry the kit cannot read whole is never an empty table or
// an older one: the pick refuses with a reason the verb turns into "not decided", and no choice is made, for the
// default pick and for the operator's model alike.
func TestRegistryThatCannotBeReadChoosesNothing(t *testing.T) {
	for name, spoil := range map[string]func(*fakeChain){
		"current models unread": func(f *fakeChain) { f.current = "" },
		"records unread":        func(f *fakeChain) { f.models = "" },
		"records not a list":    func(f *fakeChain) { f.models = `{"models":"x"}` },
		"a record without id":   func(f *fakeChain) { f.models = `{"models":[{"kind":"MODEL_KIND_TEXT"}]}` },
		"height zero":           func(f *fakeChain) { f.current = `{"height":"0"}` },
		"height unreadable":     func(f *fakeChain) { f.current = `{"height":"soon"}` },
		"a model in force the records lack": func(f *fakeChain) {
			f.current = `{"height":"100","work":[{"model":{"id":"vanished"}}]}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := ladderChain(t)
			spoil(f)
			if _, err := (&RegistryCatalog{Chain: f}).Entries(); !errors.Is(err, ErrRegistryUnread) {
				t.Fatalf("Entries: %v", err)
			}
			for _, want := range []string{"", "m-e4b-q4"} {
				ch, err := PickFrom([]Card{card(24564, 0)}, &RegistryCatalog{Chain: f}, want)
				if !errors.Is(err, ErrRegistryUnread) || !errors.Is(err, ErrBadCatalog) || ch.Entry.ID != "" {
					t.Fatalf("PickFrom(%q): %v, chose %+v", want, err, ch.Entry)
				}
			}
		})
	}
}

func ladderChain(t *testing.T) *fakeChain {
	t.Helper()
	var recs []record
	for _, m := range ladderIDs {
		recs = append(recs, textW(m.id, m.classMB, m.weightsBytes))
	}
	return registryAt(t, 100, recs...)
}

// TestRegistryWithNoCandidateChoosesNothing: a registry that reads and holds no model the kit can pick is not
// a machine too small for every model: it is a registry to look at, so no choice and no verdict on the card.
func TestRegistryWithNoCandidateChoosesNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		f    *fakeChain
		left int // the records left out, each with its reason
	}{
		{"only a judge and an embedder", registryAt(t, 100, with(text("j", 9000), "kind", "MODEL_KIND_JUDGE"), with(text("e", 500), "kind", "MODEL_KIND_EMBEDDING")), 2},
		{"only a revoked model", registryAt(t, 100, with(text("r", 9000), "revoked_height", "5")), 1},
		{"only a model with no figure", registryAt(t, 100, with(text("n", 9000), "min_mem_mb", nil)), 1},
		{"no model", registryAt(t, 100), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			cat := &RegistryCatalog{Chain: c.f}
			if _, err := cat.Entries(); !errors.Is(err, ErrRegistryEmpty) {
				t.Fatalf("Entries: %v", err)
			}
			_, err := PickFrom([]Card{card(24564, 0)}, cat, "")
			if !errors.Is(err, ErrRegistryEmpty) || !errors.Is(err, ErrBadCatalog) || errors.Is(err, ErrNothingFits) {
				t.Fatalf("PickFrom: %v", err)
			}
			// What was left out stays readable, to tell the operator why the registry gave nothing.
			if got := cat.Left(); len(got) != c.left {
				t.Fatalf("left out %+v, want %d records", got, c.left)
			}
		})
	}
}

// TestPickRefusesATableWithNoUsableEntry: whatever the catalog, a pick whose entries are all unusable (no id, no
// figure) is a catalog that is not one, never a "nothing fits" verdict on a smallest figure of zero.
func TestPickRefusesATableWithNoUsableEntry(t *testing.T) {
	for name, table := range map[string]Table{
		"no figure":                {{ID: "a"}},
		"no id":                    {{MinMemMB: 5000}},
		"empty":                    {},
		"settings name none":       {{ID: "a", MinMemMB: 5000, Settings: &Settings{}}},
		"settings name no context": {{ID: "a", MinMemMB: 5000, Settings: &Settings{NumParallel: 1}}},
	} {
		_, err := Pick([]Card{card(24564, 0)}, table, "")
		if !errors.Is(err, ErrBadCatalog) || errors.Is(err, ErrNothingFits) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// TestSettingsComeFromTheRecordOfThePickedModel: the context and the parallelism the pick announces are the
// registry's compute configuration of the model it picks, so two models that pin another context give another
// answer, and the operator's model gets its own.
func TestSettingsComeFromTheRecordOfThePickedModel(t *testing.T) {
	cat := &RegistryCatalog{Chain: registryAt(t, 100, withCompute(text("small", 6000), 1, 2048), withCompute(text("large", 9200), 2, 8192))}
	small := mustPickFrom(t, []Card{card(8188, 0)}, cat, "")
	if small.Entry.ID != "small" || !small.Pinned || small.Settings != (Settings{NumParallel: 1, ContextTokens: 2048}) {
		t.Fatalf("8 GB: %+v %+v", small.Entry, small.Settings)
	}
	large := mustPickFrom(t, []Card{card(12288, 0)}, cat, "")
	if large.Entry.ID != "large" || !large.Pinned || large.Settings != (Settings{NumParallel: 2, ContextTokens: 8192}) {
		t.Fatalf("12 GB: %+v %+v", large.Entry, large.Settings)
	}
	if got := large.Settings.Env(); !slices.Equal(got, []string{"OLLAMA_NUM_PARALLEL=2", "OLLAMA_CONTEXT_LENGTH=8192"}) {
		t.Fatalf("Env %v", got)
	}
	// The operator names the small model on the large card: its settings, not the largest model's.
	op := mustPickFrom(t, []Card{card(12288, 0)}, cat, "small")
	if !op.Operator || op.Settings != (Settings{NumParallel: 1, ContextTokens: 2048}) {
		t.Fatalf("operator: %+v", op.Settings)
	}
}

// TestRecordWithNoComputeStartsFromTheSafeFallback: a record without a compute configuration pins no settings;
// the pick starts from Safe and says it is a fallback (Pinned false), which the verb tells the operator.
func TestRecordWithNoComputeStartsFromTheSafeFallback(t *testing.T) {
	cat := &RegistryCatalog{Chain: registryAt(t, 100, with(text("old", 6000), "compute", nil))}
	c := mustPickFrom(t, []Card{card(24564, 0)}, cat, "")
	if c.Entry.ID != "old" || c.Pinned || c.Settings != Safe() {
		t.Fatalf("%+v pinned %v settings %+v", c.Entry, c.Pinned, c.Settings)
	}
	// An entry without compute settings uses the safe configuration.
	if c := mustPick(t, []Card{card(24564, 0)}, Table{{ID: "a", MinMemMB: 5000}}, ""); c.Pinned || c.Settings != Safe() {
		t.Fatalf("table: pinned %v settings %+v", c.Pinned, c.Settings)
	}
}

func mustPickFrom(t *testing.T, cards []Card, cat *RegistryCatalog, want string) Choice {
	t.Helper()
	c, err := PickFrom(cards, cat, want)
	if err != nil {
		t.Fatalf("PickFrom: %v", err)
	}
	return c
}

// TestRecordWithNoComputeFollowsTheServeGate: a record with no compute configuration is a candidate only while
// the chain does not enforce its registry (the serve gate then serves it with a warning). Once it enforces it,
// and when the parameter cannot be read (models.ReadArmed reads that as enforced), the record is left out with
// its reason, as Notable, and the choice is made among the records that have one; with none left the registry
// gives nothing.
func TestRecordWithNoComputeFollowsTheServeGate(t *testing.T) {
	old := with(text("old", 30000), "compute", nil)
	for _, c := range []struct {
		name   string
		params string
		kept   bool
	}{
		{"not enforced", notEnforced, true},
		{"parameter absent", `{"params":{}}`, true},
		{"enforced", enforced, false},
		{"parameter unread", "", false},
		{"no params object", `{"other":1}`, false},
		{"parameter not a boolean", `{"params":{"enforce_model_registry":"yes"}}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := registryAt(t, 100, text("ok", 6000), old)
			f.params = c.params
			cat := &RegistryCatalog{Chain: f}
			got, err := cat.Entries()
			if err != nil {
				t.Fatal(err)
			}
			if c.kept {
				if !slices.Equal(ids(got), []string{"ok", "old"}) || len(cat.Left()) != 0 || got[1].Settings != nil {
					t.Fatalf("kept %v, left out %+v", ids(got), cat.Left())
				}
				return
			}
			left := cat.Left()
			if !slices.Equal(ids(got), []string{"ok"}) || len(left) != 1 || left[0].ID != "old" || !left[0].Notable ||
				!strings.Contains(left[0].Why, "no compute configuration") || !strings.Contains(left[0].Why, "would not serve") {
				t.Fatalf("entries %v, left out %+v", ids(got), left)
			}
			// Alone, it leaves the registry with nothing to choose from.
			only := registryAt(t, 100, old)
			only.params = c.params
			if _, err := (&RegistryCatalog{Chain: only}).Entries(); !errors.Is(err, ErrRegistryEmpty) {
				t.Fatalf("alone: %v", err)
			}
		})
	}
}
