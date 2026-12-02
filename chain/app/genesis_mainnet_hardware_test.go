package app

import (
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// The models of the mainnet genesis are held to the cards and the machines the kit seats (R114, follow-up s10 of
// G8; genesis_mainnet_models.go::checkMainnetModelMemory). The thresholds are written here from the decision, not
// from the code that applies them: the card classes of R225 (an id text-8gb is a card of 8 GB, 8 192 MB) and the
// judge's floor on the CPU, 26 000 MB (the default of MOE_CPU_MIN_RAM_MB in deploy/hw_probe.sh).

// withMinMem sets the min_mem_mb of a model of the test table, as a table file writes it.
func withMinMem(m any, mb uint64) map[string]any {
	mm := m.(map[string]any)
	mm["min_mem_mb"] = fmt.Sprint(mb)
	return mm
}

// smallTextModel is a text model outside the decided table at 8 192 MB, in force from height 1: the work model the
// smallest card can serve, for the cases that judge another rule.
func smallTextModel(t *testing.T) map[string]any {
	return withMinMem(pricedModel(t, "text-small", 9, "1000", "500000", "125000"), 8_192)
}

// Rule (1): at least one work model in force at the initial height asks at most the smallest card class of the
// decided table, 8 192 MB (text-8gb). Text or image, under a decided id or not; a model announced for later does not
// count, the smallest card must be able to serve a job from the first block.
func TestMainnetGenesisKeepsAWorkModelForTheSmallestCard(t *testing.T) {
	const refused = "model registry: no work model active at the initial height 1 asks at most 8192 MB (min_mem_mb)"
	image := func(m map[string]any) map[string]any { m["kind"] = "MODEL_KIND_IMAGE"; return m }
	for _, tc := range []struct {
		name string
		edit func(ms []any) []any
		want string // empty: accepted
	}{
		{"the only work model at 8192", func(ms []any) []any { withMinMem(ms[0], 8_192); return ms }, ""},
		{"the only work model at 9000", func(ms []any) []any { withMinMem(ms[0], 9_000); return ms }, refused},
		{"the only work model at 8193", func(ms []any) []any { withMinMem(ms[0], 8_193); return ms }, refused},
		{"a text model at 9000 beside one at 8192", func(ms []any) []any {
			withMinMem(ms[0], 9_000)
			return append(ms, smallTextModel(t))
		}, ""},
		{"a text model at 9000 beside an image model at 8192", func(ms []any) []any {
			withMinMem(ms[0], 9_000)
			return append(ms, image(withMinMem(pricedModel(t, "image-small", 8, "2000", "2000000", "500000"), 8_192)))
		}, ""},
		{"the small model announced, not active", func(ms []any) []any {
			withMinMem(ms[0], 9_000)
			small := smallTextModel(t)
			small["activate_height"] = "100"
			return append(ms, small)
		}, refused},
		{"a judge and an embedder at 8192, no work model under it", func(ms []any) []any {
			withMinMem(ms[0], 9_000)
			withMinMem(ms[1], 8_192)
			withMinMem(ms[2], 8_192)
			return ms
		}, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.table["modelregistry_models"] = tc.edit(mainnetTestModels())
			_, err := f.build(t)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "text-8gb")
		})
	}
}

// Rule (2): a work model under a decided id asks at most the memory of the card class its id names, text or image,
// whether it is in force or not. Each class at its bound is accepted, one megabyte above is refused and named.
func TestMainnetGenesisHoldsEachDecidedIdToItsClass(t *testing.T) {
	class := map[string]uint64{
		"text-8gb":  8_192,
		"text-12gb": 12_288,
		"text-24gb": 24_576,
		"text-32gb": 32_768,
		"text-48gb": 49_152,
	}
	ids := make([]string, 0, len(class))
	for id := range class {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for i, id := range ids {
		p, ok := decidedModelPrices[id]
		require.True(t, ok, "%s is a decided id", id)
		for _, kind := range []string{"MODEL_KIND_TEXT", "MODEL_KIND_IMAGE"} {
			for _, mb := range []uint64{class[id], class[id] + 1} {
				t.Run(fmt.Sprintf("%s %s at %d", kind, id, mb), func(t *testing.T) {
					m := withMinMem(pricedModel(t, id, i, fmt.Sprint(p.MinJobFeeUdndr), fmt.Sprint(p.PriceOutPerMtokUdndr),
						fmt.Sprint(p.PriceInPerMtokUdndr)), mb)
					m["kind"] = kind
					ms := mainnetTestModels()
					f := newMainnetFixture(t)
					f.table["modelregistry_models"] = []any{smallTextModel(t), m, ms[1], ms[2]}
					_, err := f.build(t)
					if mb == class[id] {
						require.NoError(t, err)
						return
					}
					require.ErrorContains(t, err, fmt.Sprintf(`model registry: work model %q asks min_mem_mb %d, above the %d MB of the card class its id names`,
						id, mb, class[id]))
				})
			}
		}
	}
}

// Rule (3): every judge model of the genesis asks at most the judge's default floor on the CPU, 26 000 MB, the RAM
// the kit asks by default of a judge machine without a card: the judge in force, and one announced for later.
func TestMainnetGenesisHoldsTheJudgeToTheProbeFloor(t *testing.T) {
	const judge = "qwen3:30b-a3b-instruct-2507-q4_K_M"
	for _, tc := range []struct {
		name string
		edit func(ms []any) []any
		want string // empty: accepted
	}{
		{"the judge at 26000", func(ms []any) []any { withMinMem(ms[1], 26_000); return ms }, ""},
		{"the judge at 24000", func(ms []any) []any { withMinMem(ms[1], 24_000); return ms }, ""},
		{"the judge at 26001", func(ms []any) []any { withMinMem(ms[1], 26_001); return ms },
			`model registry: judge model "` + judge + `" asks min_mem_mb 26001, above the 26000 MB of the judge's floor on the CPU`},
		{"a judge announced for later at 26001", func(ms []any) []any {
			later := withMinMem(pricedModel(t, "judge-later", 7, "", "", ""), 26_001)
			for _, k := range []string{"min_job_fee_udndr", "price_out_per_mtok_udndr", "price_in_per_mtok_udndr"} {
				delete(later, k)
			}
			later["kind"], later["activate_height"] = "MODEL_KIND_JUDGE", "100"
			return append(ms, later)
		}, `model registry: judge model "judge-later" asks min_mem_mb 26001, above the 26000 MB of the judge's floor on the CPU`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.table["modelregistry_models"] = tc.edit(mainnetTestModels())
			_, err := f.build(t)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "MOE_CPU_MIN_RAM_MB")
		})
	}
}
