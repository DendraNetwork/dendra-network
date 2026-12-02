package keeper_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// heldPayParityDigests are the digests heldPayParityRun computes on the trunk this branch started
// from (commit a97d9dc), one per seed. R272 (3) and R273 a changed three files of this module
// (keeper/presence.go, keeper/judge_pay.go, types/expected_keepers.go) so that a held seat pay goes through
// JudgePaySource.PayJudgeSeat; with open_phase.held_pay_bps at 0 no seat is held
// (x/jobs/keeper/judges_without_stake_test.go::TestJudgesWithoutStakeNoSeatIsHeldWithoutHeldPayBps), and every
// presence epoch must then write the same bytes and emit the same events as the trunk, to the udndr.
//
// To recompute them on a trunk tree, copy this file there with held_pay_parity_seat_test.go replaced by a
// withMiner that does nothing (the trunk's JudgeSeat has no MinerId), and run the test with
// DENDRA_PARITY_PRINT=1: it logs each digest instead of checking it.
var heldPayParityDigests = map[int64]string{
	1:    "726556addf32697b7f902acc215d609be2f2f06e7f17e777f8fc0fbe95432e65",
	7:    "e6108f9dbb1602a770a5081df8b8a8550c54ae70a11396c9e0b742cdb678b922",
	2026: "07fc96692302b17838fbede4454606b377c353c6e56c9bec93f94f5252d2f0d2",
}

// TestHeldPayParityWithTheTrunk runs 200 presence epochs of a random economy (GPU presence, delegators, judges'
// fees and seats, several seats and several judges per payee, refused transfers) and checks that the whole store
// of the module and of the bank double, and every event of every epoch, hash to the digest the trunk computes.
// The seats carry their judge (MinerId) as x/jobs now writes it, none held.
func TestHeldPayParityWithTheTrunk(t *testing.T) {
	for _, seed := range []int64{1, 7, 2026} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			got := heldPayParityRun(t, seed)
			if os.Getenv("DENDRA_PARITY_PRINT") != "" {
				t.Logf("parity seed=%d digest=%s", seed, got)
				return
			}
			require.Equal(t, heldPayParityDigests[seed], got, "seed %d: the presence epochs differ from the trunk's", seed)
		})
	}
}

func heldPayParityRun(t *testing.T, seed int64) string {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	f, src := s5Judges(t, 2_000_000*dndr, 0, 20000, 40*dndr)
	for i := 0; i < 3; i++ {
		f.addValidator(fmt.Sprint("v", i))
	}
	h := sha256.New()
	for e := 0; e < 200; e++ {
		if r.Intn(3) == 0 {
			f.staking.delegate(acct(fmt.Sprint("d", r.Intn(20))), r.Intn(3), uint64(r.Intn(40_000))*dndr)
		}
		f.src.claims = nil
		for i := 0; i < r.Intn(25); i++ {
			f.src.claims = append(f.src.claims, types.GPUPresence{Address: acct(fmt.Sprint("g", r.Intn(30))), OwnStake: uint64(r.Intn(700)) * dndr})
		}
		src.seats = nil
		for i := 0; i < r.Intn(12); i++ {
			// a payee is a GPU claimer or a payee of its own; a judge may pay to the payee of another
			payee := acct(fmt.Sprint("g", r.Intn(30)))
			if r.Intn(2) == 0 {
				payee = acct(fmt.Sprint("p", r.Intn(8)))
			}
			s := types.JudgeSeat{Payee: payee, Shares: uint64(1 + r.Intn(5))}
			withMiner(&s, fmt.Sprint("judge-", r.Intn(15)))
			src.seats = append(src.seats, s)
		}
		f.bank.refuse = map[string]bool{}
		if r.Intn(4) == 0 {
			f.bank.refuse[string(acct(fmt.Sprint("g", r.Intn(30))))] = true
		}
		if r.Intn(6) == 0 {
			f.bank.refuse[string(acct(fmt.Sprint("p", r.Intn(8))))] = true
		}
		if fees := uint64(r.Intn(3_000_000)); fees > 0 {
			f.bank.setBal(f.ctx, f.mod, f.bank.bal(f.ctx, f.mod)+fees)
			require.NoError(t, f.k.AddJudgeFees(f.ctx, fees))
		}
		ev := f.epoch(t)
		keys := make([]string, 0, len(ev))
		for k := range ev {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintf(h, "epoch %d\n", e)
		for _, k := range keys {
			fmt.Fprintf(h, "%s=%s\n", k, ev[k])
		}
		for _, x := range f.ctx.EventManager().Events() {
			fmt.Fprintf(h, "event %s\n", x.Type)
			for _, a := range x.Attributes {
				fmt.Fprintf(h, " %s=%s\n", a.Key, a.Value)
			}
		}
		s5RequireBacked(t, f)
	}
	it := sdk.UnwrapSDKContext(f.ctx).KVStore(f.bank.key).Iterator(nil, nil)
	defer it.Close()
	n := 0
	for ; it.Valid(); it.Next() {
		fmt.Fprintf(h, "%x=%x\n", it.Key(), it.Value())
		n++
	}
	require.Greater(t, n, 50, "the store holds the module's state and the balances")
	paid, err := f.k.JudgePaidTotal.Get(f.ctx)
	require.NoError(t, err)
	require.NotZero(t, paid, "the run pays judges")
	return hex.EncodeToString(h.Sum(nil))
}
