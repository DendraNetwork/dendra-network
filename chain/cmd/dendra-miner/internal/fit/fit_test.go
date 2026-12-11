package fit

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

// The cards of the ranges the hardware page names (8, 12, 16, 24, 32 and 48 GB), at the memory nvidia-smi
// reports for a common card of each, in MB. tier is the probe's class (deploy/hw_probe.sh::`LADDER`, one row per
// model of the genesis registry: the 16 GB card sits between two classes and takes the 12 GB one); model is the
// entry fit picks from the registry of the benches (ladder, registry_test.go), which has a 16 GB entry of its own.
var ranges = []struct {
	name    string
	totalMB uint64
	tier    int
	model   string
}{
	{"8 GB", 8188, 2, "m-e4b-q4"},
	{"12 GB", 12288, 3, "m-12b-q4"},
	{"16 GB", 16376, 3, "m-12b-q8"},
	{"24 GB", 24564, 5, "m-27b-q4"},
	{"32 GB", 32607, 6, "m-27b-q6"},
	{"48 GB", 49140, 7, "m-27b-q8"},
}

// card is a card with nothing reserved by the driver: what is not in use is free.
func card(total, used uint64) Card {
	free := uint64(0)
	if used < total {
		free = total - used
	}
	return Card{Fingerprint: "fp", Name: "Fake Card", TotalMB: total, FreeMB: free, UsedMB: used}
}

func mustPick(t *testing.T, cards []Card, entries []Entry, want string) Choice {
	t.Helper()
	c, err := Pick(cards, entries, want)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	return c
}

// repoRoot finds the repository root from the package directory, by the probe the kit ships.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "deploy", "hw_probe.sh")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("deploy/hw_probe.sh not found above the package directory")
		}
		dir = up
	}
}

type tiersFile struct {
	Tiers []struct {
		Tier        int    `json:"tier"`
		MinBudgetMB uint64 `json:"min_budget_mb"`
		MinVRAMMB   uint64 `json:"min_vram_mb"`
	} `json:"tiers"`
}

// readTiers reads sites/miner/hardware/tiers.json, the file generated from the probe. The public mirror
// carries no sites/ directory: there, and only there, the bench says it was not measured.
func readTiers(t *testing.T) tiersFile {
	t.Helper()
	root := repoRoot(t)
	path := filepath.Join(root, "sites", "miner", "hardware", "tiers.json")
	b, err := os.ReadFile(path)
	if err != nil {
		if _, serr := os.Stat(filepath.Join(root, "sites")); serr != nil {
			t.Skip("this tree carries no sites/ directory: the ranges of tiers.json are not measured here")
		}
		t.Fatalf("tiers.json unread: %v", err)
	}
	var f tiersFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("tiers.json is not JSON: %v", err)
	}
	return f
}

// TestModelBudgetsAreTheProbes: the budget of each model is the probe's, read from deploy/hw_probe.sh::MODEL_BUDGET
// and recomputed here by BudgetMB from the weights the table gives, at the safe settings (the 4096 token context,
// one slot, an f16 cache the registry pins for the decided models), and the hardware page's file (tiers.json,
// generated from the probe) carries the same budgets and the same card classes; so the kit and the page cannot
// disagree on what a model asks.
func TestModelBudgetsAreTheProbes(t *testing.T) {
	root := repoRoot(t)
	rows := readModelBudget(t, root)
	if len(rows) == 0 {
		t.Fatal("the probe has no model budget")
	}
	for _, r := range rows {
		if got := BudgetMB(r.weightsMB, Safe(), "f16"); got != r.budgetMB {
			t.Errorf("tier %d: the probe says %d MB, BudgetMB gives %d MB for %d MB of weights", r.tier, r.budgetMB, got, r.weightsMB)
		}
	}
	f := readTiers(t)
	byTier := map[int]uint64{}
	for _, r := range rows {
		byTier[r.tier] = r.budgetMB
	}
	ladder := map[int]uint64{}
	for _, r := range readLadder(t, root) {
		ladder[r.tier] = r.minMB
	}
	for _, row := range f.Tiers {
		if row.MinBudgetMB != byTier[row.Tier] || row.MinVRAMMB != ladder[row.Tier] {
			t.Errorf("tiers.json tier %d: budget %d and card %d, the probe has %d and %d", row.Tier, row.MinBudgetMB, row.MinVRAMMB, byTier[row.Tier], ladder[row.Tier])
		}
	}
}

// TestEveryRangeGetsItsModel is the bench of G128 and G131 on the ranges: on each card of 8, 12, 16, 24, 32
// and 48 GB the kit picks the largest entry that fits, and that entry is the range's own, so the 32 and 48
// GB cards get the Q6 and Q8 entries of the 27B model and not the 24 GB one.
func TestEveryRangeGetsItsModel(t *testing.T) {
	for _, r := range ranges {
		t.Run(r.name, func(t *testing.T) {
			c := mustPick(t, []Card{card(r.totalMB, 0)}, ladder(t), "")
			if c.Entry.ID != r.model {
				t.Fatalf("picked %q, want %q", c.Entry.ID, r.model)
			}
			if !c.Fits || c.Operator {
				t.Fatalf("fits=%v operator=%v", c.Fits, c.Operator)
			}
			if c.Entry.NeedMB() > c.UsableMB {
				t.Fatalf("the pick needs %d MB and the card offers %d", c.Entry.NeedMB(), c.UsableMB)
			}
		})
	}
}

// TestEveryTierEdgeOfTheHardwarePage is the same bench on tiers.json itself: a table with one entry per
// tier, whose card class is the file's own minimum card memory and whose budget is the file's own model budget
// (probeTable), is picked from exactly the card memory the file gives for the tier and from one MB less the tier
// below. A tier above 5 (32 and 48 GB) is in the file, or this fails.
func TestEveryTierEdgeOfTheHardwarePage(t *testing.T) {
	f := readTiers(t)
	if len(f.Tiers) == 0 || f.Tiers[0].Tier < 7 {
		t.Fatalf("tiers.json tops out at tier %d: the 32 and 48 GB cards are not in the ladder", f.Tiers[0].Tier)
	}
	table := probeTable(t, repoRoot(t))
	for _, row := range f.Tiers {
		if row.MinBudgetMB > 0 {
			var e *Entry
			for i := range table {
				if table[i].ID == fmt.Sprintf("tier-%d", row.Tier) {
					e = &table[i]
				}
			}
			if e == nil || e.NeedMB() != row.MinBudgetMB || e.ClassMB() != row.MinVRAMMB {
				t.Fatalf("tier %d: the table has %+v, the file has a budget of %d MB and a class of %d MB", row.Tier, e, row.MinBudgetMB, row.MinVRAMMB)
			}
		}
	}
	for i, row := range f.Tiers {
		if row.MinVRAMMB == 0 {
			continue
		}
		at := mustPick(t, []Card{card(row.MinVRAMMB, 0)}, table, "")
		if want := fmt.Sprintf("tier-%d", row.Tier); at.Entry.ID != want {
			t.Fatalf("%d MB: picked %q, want %q", row.MinVRAMMB, at.Entry.ID, want)
		}
		below := f.Tiers[i+1]
		_, err := Pick([]Card{card(row.MinVRAMMB-1, 0)}, table, "")
		if below.MinBudgetMB == 0 {
			if !errors.Is(err, ErrNothingFits) {
				t.Fatalf("%d MB: want ErrNothingFits, got %v", row.MinVRAMMB-1, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%d MB: %v", row.MinVRAMMB-1, err)
		}
		got := mustPick(t, []Card{card(row.MinVRAMMB-1, 0)}, table, "")
		if want := fmt.Sprintf("tier-%d", below.Tier); got.Entry.ID != want {
			t.Fatalf("%d MB: picked %q, want %q", row.MinVRAMMB-1, got.Entry.ID, want)
		}
	}
}

// TestMemoryTakenByOtherUsesLowersThePick: a desktop or another program holding memory is taken off what
// the model may use, and the budget of the model (its weights, its cache, the engine's overhead) stays whatever
// they take: the pick leaves it free.
func TestMemoryTakenByOtherUsesLowersThePick(t *testing.T) {
	empty := mustPick(t, []Card{card(24564, 0)}, ladder(t), "")
	light := mustPick(t, []Card{card(24564, 1000)}, ladder(t), "")
	heavy := mustPick(t, []Card{card(24564, 8000)}, ladder(t), "")
	if empty.Entry.ID != "m-27b-q4" || light.Entry.ID != "m-27b-q4" {
		t.Fatalf("empty %q light %q", empty.Entry.ID, light.Entry.ID)
	}
	if heavy.Entry.ID != "m-12b-q8" {
		t.Fatalf("heavy session: picked %q", heavy.Entry.ID)
	}
	// 24564 MB less 8000 in use leaves 16564 free, which is what the model may take: no share is kept off it,
	// the budgets are in the entries.
	if heavy.UsableMB != 24564-8000 {
		t.Fatalf("usable %d, want what is free", heavy.UsableMB)
	}
	if empty.UsableMB != 24564 {
		t.Fatalf("usable %d on an empty card", empty.UsableMB)
	}
	// A card that is 1 MB short of the budget of the model does not get the model, and the budget is the one
	// of the entry, 18172 MB for 16 032 MB of weights, not a share of the card.
	need := empty.Entry.NeedMB()
	if need != 18172 {
		t.Fatalf("the budget of the 27B Q4 entry is %d MB", need)
	}
	edge := card(24564, 24564-need)
	if c := mustPick(t, []Card{edge}, ladder(t), ""); c.Entry.ID != "m-27b-q4" {
		t.Fatalf("at the edge: %q", c.Entry.ID)
	}
	edge.FreeMB--
	if c := mustPick(t, []Card{edge}, ladder(t), ""); c.Entry.ID == "m-27b-q4" {
		t.Fatal("one MB short of the budget still got the model")
	}
	// More used than the card has is a reading that makes no sense: nothing is usable, never a wrap.
	if _, err := Pick([]Card{card(8000, 9000)}, ladder(t), ""); !errors.Is(err, ErrNothingFits) {
		t.Fatalf("used above total: %v", err)
	}
}

// TestRealCardOfTheReview: figures as nvidia-smi gives them on an 8 GB card with a desktop on it: total 8151,
// the driver's own share 260, in use 1133, free 6759. total - used says 7018 free, which is 259 MB more than
// the card has; the pick reads the free figure, and the 6977 MB entry (5057 MB of weights) does not fit what is
// free (6759 MB). Said so, with the entry the empty card would hold.
func TestRealCardOfTheReview(t *testing.T) {
	real := Card{Fingerprint: "fp", Name: "Bench card 8 GB", TotalMB: 8151, FreeMB: 6759, UsedMB: 1133}
	if got := Usable(real); got != 6759 {
		t.Fatalf("usable %d, want the 6759 MB the driver reports free", got)
	}
	_, err := Pick([]Card{real}, ladder(t), "")
	var nf *NothingFitsError
	if !errors.As(err, &nf) || nf.IfEmpty == nil || nf.IfEmpty.ID != "m-e4b-q4" || nf.UsableMB != 6759 || nf.SmallestMB != 6977 {
		t.Fatalf("%v %+v", err, nf)
	}
	// The same card with the desktop closed: 7891 free (the driver's 260 stay taken), usable 7891.
	closed := Card{Fingerprint: "fp", TotalMB: 8151, FreeMB: 7891, UsedMB: 0}
	if c := mustPick(t, []Card{closed}, ladder(t), ""); c.Entry.ID != "m-e4b-q4" || c.UsableMB != 7891 {
		t.Fatalf("%+v", c)
	}
	// The empty card the used one would be: what is free plus what is in use.
	if e := real.Empty(); e.FreeMB != 7892 || e.UsedMB != 0 {
		t.Fatalf("empty %+v", e)
	}
}

// TestPickNeverExceedsWhatTheCardOffers is the property, judged against the card and not against Usable: a
// default pick needs no more than the card has free, on a card that reaches its class; and no larger entry would
// have done the same. Half the entries carry weights (their budget is their own, written out here as the sum of
// its parts), half only a min_mem_mb (which is then their need).
func TestPickNeverExceedsWhatTheCardOffers(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 5000; i++ {
		var table Table
		for n := rng.Intn(6); n >= 0; n-- {
			e := Entry{ID: fmt.Sprintf("m%d", n), MinMemMB: uint64(1 + rng.Intn(60000))}
			if rng.Intn(2) == 0 {
				e.WeightsMB = uint64(1 + rng.Intn(50000))
			}
			table = append(table, e)
		}
		var cards []Card
		for n := 1 + rng.Intn(3); n > 0; n-- {
			total := uint64(1 + rng.Intn(100000))
			used := uint64(rng.Intn(int(total) + 2000))
			c := card(total, used)
			// The driver keeps a share of its own: free is less than total less used.
			if reserve := uint64(rng.Intn(600)); c.FreeMB > reserve {
				c.FreeMB -= reserve
			}
			cards = append(cards, c)
		}
		// fits is the card's own arithmetic, written here and not taken from the package.
		need := func(e Entry) uint64 {
			if e.WeightsMB == 0 {
				return e.MinMemMB
			}
			base := e.WeightsMB + 1024 // the 4096 token context of the safe settings, f16, at 262144 bytes a token
			return base + (base*2+99)/100 + 262 + 512
		}
		fits := func(c Card, e Entry) bool {
			return c.TotalMB*100 >= e.MinMemMB*98 && c.FreeMB >= need(e)
		}
		best := uint64(0)
		for _, cd := range cards {
			for _, e := range table {
				if fits(cd, e) && need(e) > best {
					best = need(e)
				}
			}
		}
		c, err := Pick(cards, table, "")
		if best == 0 {
			if !errors.Is(err, ErrNothingFits) {
				t.Fatalf("nothing fits and got %v %v", c, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("something fits and got %v", err)
		}
		if !fits(c.Card, c.Entry) || need(c.Entry) != best {
			t.Fatalf("picked %d MB on %+v, the largest that fits a card is %d", need(c.Entry), c.Card, best)
		}
	}
}

func TestSeveralCardsUseTheBestOne(t *testing.T) {
	small, big := card(8188, 0), card(24564, 0)
	small.Fingerprint, big.Fingerprint = "small", "big"
	c := mustPick(t, []Card{small, big}, ladder(t), "")
	if c.Card.Fingerprint != "big" || c.Entry.ID != "m-27b-q4" {
		t.Fatalf("picked %q on %q", c.Entry.ID, c.Card.Fingerprint)
	}
	// Two 8 GB cards do not make a 16 GB one: one engine loads one model on one card.
	a, b := card(8188, 0), card(8188, 0)
	if c := mustPick(t, []Card{a, b}, ladder(t), ""); c.Entry.ID != "m-e4b-q4" {
		t.Fatalf("two small cards picked %q", c.Entry.ID)
	}
	if len(c.Cards) != 2 || c.Cards[0].Entry == nil || c.Cards[0].Entry.ID != "m-e4b-q4" {
		t.Fatalf("the report must name the best entry of each card: %+v", c.Cards)
	}
}

func TestNoCardIsAnError(t *testing.T) {
	if _, err := Pick(nil, ladder(t), ""); !errors.Is(err, ErrNoCard) {
		t.Fatalf("no card: %v", err)
	}
	if _, err := Pick([]Card{card(0, 0)}, ladder(t), ""); !errors.Is(err, ErrNoCard) {
		t.Fatalf("a card with no memory: %v", err)
	}
}

func TestNothingFitsSaysWhatIsShort(t *testing.T) {
	_, err := Pick([]Card{card(2000, 0)}, ladder(t), "")
	var nf *NothingFitsError
	if !errors.Is(err, ErrNothingFits) || !errors.As(err, &nf) {
		t.Fatalf("got %v", err)
	}
	if nf.SmallestMB != 6977 || nf.UsableMB != 2000 || nf.IfEmpty != nil {
		t.Fatalf("a card too small even when empty must not blame what is in use: %+v", nf)
	}
}

// TestOperatorChoice: the operator may name another registered model; it is honoured, and the choice says
// whether it fits so the caller can warn. A model the registry does not hold is refused, never guessed.
func TestOperatorChoice(t *testing.T) {
	cards := []Card{card(24564, 0)}
	c := mustPick(t, cards, ladder(t), "m-e4b-q4")
	if !c.Operator || !c.Fits || c.Entry.ID != "m-e4b-q4" {
		t.Fatalf("%+v", c)
	}
	c = mustPick(t, cards, ladder(t), "m-27b-q8")
	// The Q8 model is declared for the 48 GB class (49152 MB, reached at 48169 MB of card): a 24 GB card is short
	// of the class by 23605 MB, and of the budget (30075 MB) by 5511 MB; the larger is reported.
	if !c.Operator || c.Fits || c.ShortMB != 48169-24564 {
		t.Fatalf("a model that does not fit must say so: %+v", c)
	}
	// A card that reaches the class but has its memory taken is short of the budget alone.
	c = mustPick(t, []Card{card(49140, 40000)}, ladder(t), "m-27b-q8")
	if c.Fits || c.ShortMB != 30075-9140 || !c.FitsIfEmpty {
		t.Fatalf("a card in use must be short of the budget, and fit when empty: %+v", c)
	}
	if _, err := Pick(cards, ladder(t), "m-nothing"); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("unknown model: %v", err)
	}
}

// TestEntriesThatCannotBeTrusted: an entry with no memory figure would fit every card, so it is never
// picked and is reported; a repeated id is a registry that is not one.
func TestEntriesThatCannotBeTrusted(t *testing.T) {
	table := Table{{ID: "no-figure"}, {ID: ""}, {ID: "ok", MinMemMB: 5000}}
	c := mustPick(t, []Card{card(24564, 0)}, table, "")
	if c.Entry.ID != "ok" || len(c.Skipped) != 2 {
		t.Fatalf("%+v", c)
	}
	if _, err := Pick([]Card{card(24564, 0)}, table, "no-figure"); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("an entry with no figure named by the operator: %v", err)
	}
	if _, err := Pick([]Card{card(24564, 0)}, Table{{ID: "a", MinMemMB: 1}, {ID: "a", MinMemMB: 2}}, ""); !errors.Is(err, ErrBadCatalog) {
		t.Fatalf("a repeated id: %v", err)
	}
}

// TestSafeSettings: the default setting is one request at a time, the one that holds the memory the entry's
// minimum counts, with a fixed context; it sets nothing else the registry pins: the fields of Settings are
// exactly the ones named here, so a new field has to be argued for in this list.
func TestSafeSettings(t *testing.T) {
	s := Safe()
	if s.NumParallel != 1 || s.ContextTokens != 4096 {
		t.Fatalf("%+v", s)
	}
	if got := s.Env(); !slices.Equal(got, []string{"OLLAMA_NUM_PARALLEL=1", "OLLAMA_CONTEXT_LENGTH=4096"}) {
		t.Fatalf("Env %v", got)
	}
	var fields []string
	for i := 0; i < reflect.TypeOf(s).NumField(); i++ {
		fields = append(fields, reflect.TypeOf(s).Field(i).Name)
	}
	if !slices.Equal(fields, []string{"NumParallel", "ContextTokens"}) {
		t.Fatalf("Settings has %v: a setting of the weights, the quantisation, the cache type or the engine changes the answer and is the registry's; the context is here because left to the engine it follows the card", fields)
	}
	c := mustPick(t, []Card{card(24564, 0)}, ladder(t), "")
	if c.Settings != Safe() {
		t.Fatalf("the pick starts from %+v", c.Settings)
	}
}

func i64(n int64) *int64 { return &n }

func hwCard(fp string, total, used *int64) hw.Card {
	name := "NVIDIA GeForce RTX 4090"
	return hw.Card{Fingerprint: fp, Text: map[string]*string{"name": &name},
		Numbers: map[string]*int64{"memory_total_mb": total, "memory_used_mb": used}}
}

func TestCardsFromHardwareReading(t *testing.T) {
	free := map[string]uint64{"a": 23000, "b": 1, "d": 1, "e": 1, "f": 30000, "h": 1, "i": 1, "j": 1}
	cards, unread := FromHW([]hw.Card{
		hwCard("a", i64(24564), i64(1200)),
		hwCard("b", nil, i64(1)),
		hwCard("c", i64(24564), i64(1)), // no free memory read for it
		hwCard("d", i64(0), i64(0)),
		hwCard("e", i64(1<<40), i64(0)),
		hwCard("f", i64(24564), i64(0)), // more free than the card has
		hwCard("g", i64(24564), nil),
		hwCard("h", i64(-24564), i64(0)),    // a negative total is not a card's
		hwCard("i", i64(24564), i64(-1)),    // a negative use would turn into a huge one once unsigned
		hwCard("j", i64(24564), i64(24565)), // more in use than the card has
	}, free)
	if len(cards) != 1 || cards[0].TotalMB != 24564 || cards[0].UsedMB != 1200 || cards[0].FreeMB != 23000 || cards[0].Name != "NVIDIA GeForce RTX 4090" {
		t.Fatalf("cards %+v", cards)
	}
	// A figure that could not be read is not zero: the card is left out and says why.
	var got []string
	for _, u := range unread {
		if u.Why == "" {
			t.Fatalf("a card left out without a reason: %+v", u)
		}
		got = append(got, u.Fingerprint)
	}
	if !slices.Equal(got, []string{"b", "c", "d", "e", "f", "g", "h", "i", "j"}) {
		t.Fatalf("unread %v", got)
	}
}

// TestReadFree: the free memory by card, read from one nvidia-smi query; a line that is not a figure is not
// a card with 0 free, it is absent.
func TestReadFree(t *testing.T) {
	const u = "GPU-1f2e3d4c-5b6a-7980-a1b2-c3d4e5f60718"
	run := func(out string, rc int) hw.Run {
		return func([]string, time.Duration) (int, string, string, error) { return rc, out, "", nil }
	}
	got, err := ReadFree(run(u+", 6759\nGPU-a0a0a0a0-5b6a-7980-a1b2-c3d4e5f60718, [N/A]\n", 0))
	if err != nil || len(got) != 1 || got[hw.Fingerprint(u)] != 6759 {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := ReadFree(run("", 2)); err == nil {
		t.Fatal("a refused query was read")
	}
}

// TestReadDisplay: only "Enabled" and "Disabled" are read; any other answer, a refused query or a failed run
// leave the card unknown, never "no display" (rule of zero).
func TestReadDisplay(t *testing.T) {
	const u, v, w = "GPU-1f2e3d4c-5b6a-7980-a1b2-c3d4e5f60718", "GPU-a0a0a0a0-5b6a-7980-a1b2-c3d4e5f60718", "GPU-b0b0b0b0-5b6a-7980-a1b2-c3d4e5f60718"
	run := func(out string, rc int, err error) hw.Run {
		return func(argv []string, _ time.Duration) (int, string, string, error) {
			if argv[1] != "--query-gpu=uuid,display_active" {
				t.Fatalf("query %q", argv)
			}
			return rc, out, "", err
		}
	}
	got := ReadDisplay(run(u+", Enabled\n"+v+", Disabled\n"+w+", [N/A]\n", 0, nil))
	if len(got) != 2 || !got[hw.Fingerprint(u)] || got[hw.Fingerprint(v)] {
		t.Fatalf("%v", got)
	}
	if _, known := got[hw.Fingerprint(w)]; known {
		t.Fatal("an answer that is neither Enabled nor Disabled was read")
	}
	if got := ReadDisplay(run(u+", Enabled\n", 2, nil)); len(got) != 0 {
		t.Fatalf("a refused query was read: %v", got)
	}
	if got := ReadDisplay(run("", 0, errors.New("timeout"))); len(got) != 0 {
		t.Fatalf("a failed run was read: %v", got)
	}
}

// TestSafeContextIsInTheBudget: the KV cache of the safe setting, at the most the largest model of the registry
// asks per token, is part of every model's budget, the smallest included (the entry of the 8 GB class still fits
// its card with it), and a context that does not fit is refused by the arithmetic here: a 32768-token context
// takes 8192 MB, which the 8 GB class cannot hold.
func TestSafeContextIsInTheBudget(t *testing.T) {
	kv := Safe().KVCeilingMB()
	if kv != 1024 {
		t.Fatalf("the cache of the safe setting is %d MB", kv)
	}
	e4b := Entry{ID: "e4b", MinMemMB: 8192, WeightsMB: 5057}
	if !e4b.FitsCard(card(8188, 0)) {
		t.Fatal("the smallest model no longer fits its own class at the safe setting")
	}
	big := Settings{NumParallel: 1, ContextTokens: 32768}
	if got := BudgetMB(5057, big, "f16") - BudgetMB(5057, Safe(), "f16"); got < 8192-1024 {
		t.Fatalf("a 32768-token context raises the budget by %d MB, want at least %d", got, 8192-1024)
	}
	e4b.Settings = &big
	if e4b.FitsCard(card(8188, 0)) {
		t.Fatal("a 32768-token context fits an 8 GB card: the bench no longer tells")
	}
}

// TestReadTable: a catalog file holds the registry's own field names, and a uint64 as the chain prints it (a
// string of digits) or as a number; anything else is refused whole, never read as a smaller table.
func TestReadTable(t *testing.T) {
	good := `[{"id":"a","min_mem_mb":"6000"},{"id":"b","min_mem_mb":9200,"weights_mb":"7040"}]`
	tab, err := ReadTable([]byte(good))
	if err != nil || len(tab) != 2 || tab[0].MinMemMB != 6000 || tab[1].MinMemMB != 9200 || tab[1].ID != "b" || tab[0].WeightsMB != 0 || tab[1].WeightsMB != 7040 {
		t.Fatalf("%v %+v", err, tab)
	}
	if tab[0].NeedMB() != 6000 || tab[1].NeedMB() != 9000 {
		t.Fatalf("an entry with no weights needs its min_mem_mb and one with weights its budget: %d %d", tab[0].NeedMB(), tab[1].NeedMB())
	}
	for name, bad := range map[string]string{
		"negative":      `[{"id":"a","min_mem_mb":"-3"}]`,
		"fraction":      `[{"id":"a","min_mem_mb":1.5}]`,
		"text":          `[{"id":"a","min_mem_mb":"lots"}]`,
		"empty list":    `[]`,
		"not a list":    `{"id":"a"}`,
		"unknown field": `[{"id":"a","min_mem_mb":1,"price":2}]`,
		"no figure":     `[{"id":"a"}]`,
		"trailing data": `[{"id":"a","min_mem_mb":1}] x`,
		"too large":     `[{"id":"a","min_mem_mb":"99999999999999999999"}]`,
	} {
		if _, err := ReadTable([]byte(bad)); err == nil {
			t.Fatalf("%s was read", name)
		}
	}
}
