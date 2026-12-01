package keeper_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/emission/module"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The epoch 16 code keeps the epoch 15 model as the zero value of its model switch, and the testnet
// runs that model until its last block. This bench replays the same scripted scenarios through the
// public keeper API and compares every observable output (counters, presence of each key, events,
// coins moved, errors, and a digest of every byte of the module store) with a record made by the
// epoch 15 code at commit 82ea290, before any epoch 16 change.
//
// What it does not compare: the bootstrap of a new chain (InitGenesis without a state), which now
// records the initial supply as last_supply where epoch 15 wrote 0. That change is deliberate, so
// the first epoch of a new chain measures demand since genesis, and
// genesis_last_supply_test.go::TestGenesisBootstrapRecordsTheInitialSupply pins it. The record lives in testdata/epoch15_equivalence.jsonl and is written only when
// EMISSION_EQUIV_RECORD names an output file, which is how it was produced on a copy of 82ea290.
//
// Each scenario answers agree, disagree or unknown. A scenario the record does not hold, or holds in a
// form that does not parse, is unknown: it fails the bench like a disagreement and is never folded
// into agree.
//
// Scenarios start either from InitGenesis with a full state (last_supply set, the form a running chain
// exports) or from counters written directly, which reaches the RunEpoch branches no genesis can
// produce any more (absent Reserve, absent or zero last_supply, absent params).

const equivScenarios = 64
const equivSteps = 14

type equivBank struct {
	balance uint64
	supply  uint64
	fail    bool
	toFee   uint64
	toAcc   uint64
}

func (b *equivBank) SpendableCoins(context.Context, sdk.AccAddress) sdk.Coins {
	if b.balance == 0 {
		return nil
	}
	return sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(b.balance)))
}

func (b *equivBank) GetSupply(_ context.Context, denom string) sdk.Coin {
	return sdk.NewCoin(denom, math.NewIntFromUint64(b.supply))
}

func (b *equivBank) SendCoinsFromModuleToModule(_ context.Context, _, _ string, amt sdk.Coins) error {
	n := amt.AmountOf("udndr").Uint64()
	if b.fail || n > b.balance {
		return errors.New("bank refused the transfer")
	}
	b.balance -= n
	b.toFee += n
	return nil
}

func (b *equivBank) SendCoinsFromModuleToAccount(_ context.Context, _ string, _ sdk.AccAddress, amt sdk.Coins) error {
	n := amt.AmountOf("udndr").Uint64()
	if n > b.balance {
		return errors.New("bank refused the payment")
	}
	b.balance -= n
	b.toAcc += n
	return nil
}

type equivStep struct {
	Height  int64             `json:"h"`
	Err     string            `json:"err"`
	Items   map[string]string `json:"items"`
	Events  []string          `json:"events"`
	ToFee   uint64            `json:"to_fee"`
	ToAcc   uint64            `json:"to_acc"`
	Balance uint64            `json:"balance"`
	PaidW   uint64            `json:"paid_w"`
	PaidA   uint64            `json:"paid_a"`
	Store   string            `json:"store"` // SHA-256 of every key and value of the module store
}

type equivRecord struct {
	Scenario int         `json:"scenario"`
	Steps    []equivStep `json:"steps"`
}

func equivItem(ctx context.Context, it collections.Item[uint64]) string {
	v, err := it.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return "absent"
	}
	if err != nil {
		return "error"
	}
	return fmt.Sprint(v)
}

// equivStoreDigest hashes the module store in key order: a field that changes how state is encoded,
// even with the same values, changes the digest.
func equivStoreDigest(ctx sdk.Context, key *storetypes.KVStoreKey) string {
	h := sha256.New()
	it := ctx.KVStore(key).Iterator(nil, nil)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		fmt.Fprintf(h, "%x=%x;", it.Key(), it.Value())
	}
	return hex.EncodeToString(h.Sum(nil))
}

func equivParams(r *rand.Rand) types.Params {
	work := uint64(r.Intn(10001))
	avail := uint64(r.Intn(int(10001 - work)))
	return types.Params{
		ReserveReleaseBps: []uint64{0, 1, 2, 50, 2200, 10000}[r.Intn(6)],
		WorkSplitBps:      work,
		AvailSplitBps:     avail,
		WorkGateBps:       []uint64{0, 10000, 15000, 100000}[r.Intn(4)],
		EpochBlocks:       []uint64{1, 5, 17, 100}[r.Intn(4)],
	}
}

func runEquivScenario(t *testing.T, n int) equivRecord {
	t.Helper()
	r := rand.New(rand.NewSource(int64(1000 + n)))
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	base := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey(fmt.Sprintf("equiv%d", n))).Ctx
	supply := uint64(10_000_000_000_000)
	reserve := []uint64{0, 1, 999, 3_000_000_000_000, keeper.GenesisReserveU}[r.Intn(5)]
	work := uint64(r.Intn(5_000_000))
	avail := uint64(r.Intn(5_000_000))
	b := &equivBank{balance: reserve + work + avail, supply: supply}
	addr := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, addr, authtypes.NewModuleAddress(types.GovModuleName), b)
	ctx := base.WithBlockHeight(1).WithEventManager(sdk.NewEventManager())

	rec := equivRecord{Scenario: n}
	setupErr := ""
	if n%2 == 0 {
		// The form a running chain exports: every field written, last_supply set.
		gs := types.GenesisState{Params: equivParams(r), State: &types.EmissionState{
			Reserve: reserve, WorkPool: work, AvailPool: avail,
			SecurityDistributedTotal: uint64(r.Intn(1000)),
			LastEpoch:                uint64(r.Intn(3)),
			LastSupply:               supply + uint64(r.Intn(2_000_000)),
			WorkPaidTotal:            uint64(r.Intn(1000)), AvailPaidTotal: uint64(r.Intn(1000)),
		}}
		if err := k.InitGenesis(ctx, gs); err != nil {
			setupErr = err.Error()
		}
	} else {
		// Counters written directly: some keys absent on purpose.
		if r.Intn(4) != 0 {
			if err := k.Params.Set(ctx, equivParams(r)); err != nil {
				t.Fatal(err)
			}
		}
		if r.Intn(4) != 0 {
			_ = k.Reserve.Set(ctx, reserve)
		} else {
			b.balance = keeper.GenesisReserveU + work + avail
		}
		if r.Intn(3) != 0 {
			_ = k.WorkPool.Set(ctx, work)
		}
		if r.Intn(3) != 0 {
			_ = k.AvailPool.Set(ctx, avail)
		}
		switch r.Intn(3) {
		case 0:
			_ = k.LastSupply.Set(ctx, 0)
		case 1:
			_ = k.LastSupply.Set(ctx, supply+uint64(r.Intn(2_000_000)))
		}
		if r.Intn(2) == 0 {
			_ = k.LastEpoch.Set(ctx, uint64(r.Intn(40)))
		}
	}
	if setupErr != "" {
		rec.Steps = append(rec.Steps, equivStep{Height: 0, Err: "setup: " + setupErr})
		return rec
	}

	h := int64(1)
	for s := 0; s < equivSteps; s++ {
		h += int64([]int{1, 3, 5, 17, 100, 250}[r.Intn(6)])
		if r.Intn(5) == 0 && h > 20 {
			h -= int64(r.Intn(20)) // a height below last_epoch now and then
		}
		if burn := uint64(r.Intn(3)); burn > 0 {
			drop := uint64(r.Intn(3_000_000))
			if drop < b.supply {
				b.supply -= drop
			}
		}
		b.fail = r.Intn(9) == 0
		if r.Intn(7) == 0 {
			b.balance /= 2 // an unbacked module account now and then
		}
		ctx = base.WithBlockHeight(h).WithEventManager(sdk.NewEventManager())
		step := equivStep{Height: h}
		if err := k.RunEpoch(ctx); err != nil {
			step.Err = err.Error()
		}
		if r.Intn(3) == 0 {
			to := sdk.AccAddress([]byte("equiv_recipient_____"))
			step.PaidW, _ = k.PayWork(ctx, to, uint64(r.Intn(4_000_000)))
			step.PaidA, _ = k.PayAvail(ctx, to, uint64(r.Intn(4_000_000)))
		}
		step.Items = map[string]string{
			"reserve": equivItem(ctx, k.Reserve), "work": equivItem(ctx, k.WorkPool),
			"avail": equivItem(ctx, k.AvailPool), "security": equivItem(ctx, k.SecurityDistributedTotal),
			"last_epoch": equivItem(ctx, k.LastEpoch), "last_supply": equivItem(ctx, k.LastSupply),
			"work_paid": equivItem(ctx, k.WorkPaidTotal), "avail_paid": equivItem(ctx, k.AvailPaidTotal),
		}
		for _, ev := range ctx.EventManager().Events() {
			line := ev.Type
			for _, a := range ev.Attributes {
				line += " " + a.Key + "=" + a.Value
			}
			step.Events = append(step.Events, line)
		}
		step.ToFee, step.ToAcc, step.Balance = b.toFee, b.toAcc, b.balance
		step.Store = equivStoreDigest(ctx, key)
		rec.Steps = append(rec.Steps, step)
	}
	return rec
}

func TestEpoch15ComputesAsAt82ea290(t *testing.T) {
	got := make([]equivRecord, equivScenarios)
	for n := 0; n < equivScenarios; n++ {
		got[n] = runEquivScenario(t, n)
	}

	if out := os.Getenv("EMISSION_EQUIV_RECORD"); out != "" {
		f, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		w := bufio.NewWriter(f)
		for _, rec := range got {
			line, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(w, string(line))
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded %d scenarios to %s", len(got), out)
		return
	}

	want := map[int]string{}
	unparsable := 0
	f, err := os.Open(filepath.Join("testdata", "epoch15_equivalence.jsonl"))
	if err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var rec equivRecord
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				unparsable++
				continue
			}
			norm, _ := json.Marshal(rec)
			want[rec.Scenario] = string(norm)
		}
		f.Close()
	}

	agree, disagree, unknown := 0, 0, 0
	for _, rec := range got {
		line, err := json.Marshal(rec)
		require := string(line)
		w, ok := want[rec.Scenario]
		switch {
		case err != nil || !ok:
			unknown++
			t.Errorf("scenario %d: unknown (no record of the epoch 15 code to compare with)", rec.Scenario)
		case w == require:
			agree++
		default:
			disagree++
			t.Errorf("scenario %d: disagree\n epoch 15: %s\n now:      %s", rec.Scenario, w, require)
		}
	}
	t.Logf("epoch 15 equivalence: agree=%d disagree=%d unknown=%d (record lines that do not parse: %d)", agree, disagree, unknown, unparsable)
	if agree != equivScenarios || unparsable != 0 {
		t.Fatalf("epoch 15 equivalence not shown: agree=%d of %d", agree, equivScenarios)
	}
}
