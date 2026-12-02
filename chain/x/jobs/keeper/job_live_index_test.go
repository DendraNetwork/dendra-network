package keeper_test

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G99, the live-job index (job_live.go). Three properties:
//   - the index is the live jobs, after any write and after an import (it cannot drift);
//   - each walk over it answers what the walk over every job answered at the base (it hides nothing);
//   - an export and an import carry the jobs and rebuild the index, both ways.

// The markers a job state is built from (job_state.go and the writers of `job.State`).
var stateMarkers = []string{"+paid", "+settled", "+verified", "+finalized", "+optimistic", "+disputed",
	"+expired+refunded", "+resolved", "+clawed", "+quorum", "+adjudicated", "+unwound"}

func randomState(r *rand.Rand) string {
	s := "open"
	for _, m := range stateMarkers {
		if r.Intn(4) == 0 {
			s += m
		}
	}
	return s
}

// The rule itself, on the states each walk is about. The equivalence below is the proof; this names the
// cases.
func TestLiveJobRule(t *testing.T) {
	for state, live := range map[string]bool{
		"open":                           true,  // in flight: (d) and an open fee
		"open+verified":                  true,  // judged, not paid
		"open+finalized":                 true,  // judged, not paid
		"open+paid+optimistic":           false, // paid: only a held fee keeps it, through HeldFee
		"open+settled":                   false,
		"open+expired+refunded":          false, // the escrow went back
		"open+paid+optimistic+disputed":  true,  // (c), the bond, an open fee
		"open+expired+refunded+disputed": true,  // no path writes it, but (c) would name it
		"open+paid+disputed+resolved":    false, // the dispute is over
		"open+resolved":                  false,
	} {
		require.Equal(t, live, keeper.JobIsLiveForTest(state), state)
	}
}

// The index follows every write: a job that becomes live enters it, one that stops being live leaves it,
// and a removed job leaves it, whatever path wrote the job.
func TestLiveJobIndexFollowsEveryWrite(t *testing.T) {
	f := initFixture(t)
	members := func() []string {
		var out []string
		require.NoError(t, f.keeper.LiveJob.Walk(f.ctx, nil, func(id string) (bool, error) {
			out = append(out, id)
			return false, nil
		}))
		return out
	}
	set := func(id, state string) {
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, types.Job{JobId: id, State: state}))
	}
	set("a", "open")
	set("b", "open+paid+optimistic")
	require.Equal(t, []string{"a"}, members())
	set("b", "open+paid+optimistic+disputed")
	set("a", "open+expired+refunded")
	require.Equal(t, []string{"b"}, members())
	set("b", "open+paid+optimistic+disputed+resolved+vindicated+quorum")
	require.Empty(t, members())
	set("c", "open")
	require.NoError(t, f.keeper.Job.Remove(f.ctx, "c"))
	require.Empty(t, members(), "a removed job leaves the index")

	// Then a random sequence of writes and removals over a few ids, checked after each step.
	r := rand.New(rand.NewSource(99))
	for step := 0; step < 2000; step++ {
		id := fmt.Sprintf("r%02d", r.Intn(25))
		if r.Intn(10) == 0 {
			require.NoError(t, f.keeper.Job.Remove(f.ctx, id))
		} else {
			set(id, randomState(r))
		}
		require.NoError(t, f.keeper.CheckLiveJobIndexForTest(f.ctx), "step %d", step)
	}

	// The check sees both drifts, written past the collection: a live job missing from the index, and an
	// entry for a job that is not live.
	set("x", "open")
	require.NoError(t, f.keeper.LiveJob.Remove(f.ctx, "x"))
	require.ErrorContains(t, f.keeper.CheckLiveJobIndexForTest(f.ctx), `live job "x" is missing`)
	set("x", "open+settled")
	require.NoError(t, f.keeper.LiveJob.Set(f.ctx, "x"))
	require.ErrorContains(t, f.keeper.CheckLiveJobIndexForTest(f.ctx), `entry "x" names no live job`)
}

// randomChain writes a random module state over the collections the four walks read: jobs in every
// state, work committees in every shape (absent, empty, drawn empty, members, a stranger), commits, held
// fees (some for no job), audit seats and freeze heights. Some fees are near the top of uint64 so the
// saturation of openJobFees is reached.
func randomChain(t *testing.T, f *fixture, r *rand.Rand, miners []string) []string {
	t.Helper()
	pick := func() string { return miners[r.Intn(len(miners))] }
	var ids []string
	// The density varies with the seed, so that some chains leave a miner free and others bind them all.
	n, sparse := 4+r.Intn(60), 2+r.Intn(8)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("j%03d", i)
		ids = append(ids, id)
		job := types.Job{JobId: id, MinerId: pick(), State: randomState(r), Fee: uint64(r.Intn(1000))}
		switch r.Intn(10) {
		case 0:
			job.MinerId = ""
		case 1:
			job.Fee = 1<<63 + uint64(r.Intn(1000))
		}
		if r.Intn(3) == 0 {
			job.DisputeBond = uint64(1 + r.Intn(100))
		}
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
		var committee []string
		switch r.Intn(6) {
		case 0: // no anchor
		case 1:
			require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, ""))
		case 2:
			require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, "-"))
		default:
			seen := map[string]bool{}
			for n := 1 + r.Intn(3); n > 0; n-- {
				if m := pick(); !seen[m] {
					seen[m] = true
					committee = append(committee, m)
				}
			}
			require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, strings.Join(committee, ",")))
		}
		for _, m := range append(committee, job.MinerId) {
			if m != "" && r.Intn(sparse) == 0 {
				require.NoError(t, f.keeper.Commit.Set(f.ctx, id+"__"+m, types.Commit{JobId: id, ResultCommit: "r"}))
			}
		}
		if r.Intn(2*sparse) == 0 {
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, id, uint64(1+r.Intn(500))))
		}
		if r.Intn(5) != 0 {
			require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, uint64(1+r.Intn(50))))
		}
		if r.Intn(6) == 0 {
			require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, id, pick()+","+pick()))
		}
	}
	for i := 0; i < 3; i++ {
		require.NoError(t, f.keeper.HeldFee.Set(f.ctx, fmt.Sprintf("gone%d", i), 9))
	}
	return ids
}

// The equivalence. Each walk over the live jobs is compared with the base walk over every job, on random
// states: the same answer, or the same failure. Every comparison has three outcomes, agree, differ, or
// one side failing, and only the first is accepted; the counts are printed and the cases that make the
// comparison worth something (an obligation and none, a floor, a fee, a saturated fee, a bond, the
// exception of openJobFees) must each occur, or the bench proves nothing.
func TestLiveJobsWalksAnswerAsTheFullWalk(t *testing.T) {
	agree, differ, failed := 0, 0, 0
	compare := func(same bool, errA, errB error) {
		switch {
		case errA != nil || errB != nil:
			failed++
		case same:
			agree++
		default:
			differ++
		}
	}
	seenOpen, seenClear, seenFloor, seenFee, seenSaturated, seenBond := 0, 0, 0, 0, 0, 0
	for seed := int64(1); seed <= 60; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := initFixture(t)
		at(f, 60, 1_000_000)
		var miners []string
		for s := 0; s < 4; s++ {
			m, _ := stakeMiner(t, f, byte(s*40+1), 1000)
			miners = append(miners, m.MinerId)
		}
		ids := randomChain(t, f, r, append(append([]string{}, miners...), "ghost"))
		require.NoError(t, f.keeper.CheckLiveJobIndexForTest(f.ctx))
		// An entry whose job is gone, which no write through the collection leaves: the walks skip it,
		// as the walk over every job never met it.
		require.NoError(t, f.keeper.LiveJob.Set(f.ctx, "gone-live"))
		// And an entry for a finished job whose fee is still held, which openJobFees also reaches through
		// HeldFee: it must be counted once.
		require.NoError(t, f.keeper.Job.Set(f.ctx, "stray-paid", types.Job{JobId: "stray-paid", Fee: 5, State: "open+paid+optimistic"}))
		require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "stray-paid", miners[0]))
		require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "stray-paid", 5))
		require.NoError(t, f.keeper.LiveJob.Set(f.ctx, "stray-paid"))
		ctx := f.ctx

		for _, m := range append(append([]string{}, miners...), "ghost", "") {
			got, errA := f.keeper.HasOpenObligationForTest(ctx, m)
			want, errB := f.keeper.RefHasOpenObligationForTest(ctx, m)
			compare(got == want, errA, errB)
			if want {
				seenOpen++
			} else {
				seenClear++
			}
		}

		all := map[string]bool{"ghost": true}
		for _, m := range miners {
			all[m] = true
		}
		got, errA := f.keeper.ObligationFreezeFloorForTest(ctx, all)
		want, errB := f.keeper.RefObligationFreezeFloorForTest(ctx, all)
		compare(fmt.Sprint(got) == fmt.Sprint(want), errA, errB)
		seenFloor += len(want)

		for _, except := range []string{"", ids[r.Intn(len(ids))]} {
			got, errA := f.keeper.OpenJobFeesForTest(ctx, except)
			want, errB := f.keeper.RefOpenJobFeesForTest(ctx, except)
			compare(fmt.Sprint(got) == fmt.Sprint(want), errA, errB)
			for _, v := range want {
				if v > 0 {
					seenFee++
				}
				if v == ^uint64(0) {
					seenSaturated++
				}
			}
		}

		resp, errA := keeper.NewQueryServerImpl(f.keeper).HeldSummary(ctx, &types.QueryHeldSummaryRequest{})
		total, count, errB := f.keeper.RefBondEscrowedForTest(ctx)
		compare(errA == nil && resp.BondEscrowedTotal == total && resp.BondEscrowedCount == count, errA, errB)
		seenBond += int(count)
	}
	t.Logf("comparisons: %d agree, %d differ, %d failed; cases: %d obligations, %d clear, %d floors, %d fees, %d saturated, %d bonds",
		agree, differ, failed, seenOpen, seenClear, seenFloor, seenFee, seenSaturated, seenBond)
	require.Zero(t, differ, "a walk over the live jobs answered otherwise than the walk over every job")
	require.Zero(t, failed, "a walk failed")
	require.Equal(t, 60*(6+1+2+1), agree)
	for name, n := range map[string]int{"obligation": seenOpen, "clear": seenClear, "floor": seenFloor,
		"fee": seenFee, "saturated fee": seenSaturated, "bond": seenBond} {
		require.Positive(t, n, "the random states never produced a case %q: the comparison would prove nothing on it", name)
	}
}

// Symmetry. An export carries the jobs and not the index; an import rebuilds the index from the jobs and
// checks it; a second export from the imported chain equals the first. Both ways, on random states.
func TestLiveJobIndexSurvivesExportAndImport(t *testing.T) {
	for seed := int64(1); seed <= 20; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := initFixture(t)
		randomChain(t, f, r, []string{"m1", "m2", "m3", ""})
		f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(10)
		first, err := f.keeper.ExportGenesis(f.ctx)
		require.NoError(t, err)

		g := initFixture(t)
		g.ctx = sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(5000)
		require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *first))
		require.NoError(t, g.keeper.CheckLiveJobIndexForTest(g.ctx))

		live, want := 0, 0
		for _, j := range first.JobMap {
			if keeper.JobIsLiveForTest(j.State) {
				want++
				has, err := g.keeper.LiveJob.Has(g.ctx, j.JobId)
				require.NoError(t, err)
				require.True(t, has, "seed %d: live job %q not indexed after the import", seed, j.JobId)
			}
		}
		require.NoError(t, g.keeper.LiveJob.Walk(g.ctx, nil, func(string) (bool, error) { live++; return false, nil }))
		require.Equal(t, want, live, "seed %d: the imported index holds exactly the live jobs", seed)
		require.Positive(t, want, "seed %d: no live job, the case proves nothing", seed)
		require.Less(t, want, len(first.JobMap), "seed %d: no finished job, the case proves nothing", seed)

		second, err := g.keeper.ExportGenesis(g.ctx)
		require.NoError(t, err)
		require.Equal(t, first.JobMap, second.JobMap, "seed %d: the jobs come back as they left", seed)
	}
}

// An import into a store whose index already holds entries: an entry for an imported job is rewritten by
// that job's own write, and an entry that names no imported job is refused. The check runs on the store,
// not on the genesis file, so it sees what the walks will read.
func TestGenesisRefusesAStrayLiveJobEntry(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "done", types.Job{JobId: "done", State: "open+paid+optimistic"}))
	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)

	g := initFixture(t)
	require.NoError(t, g.keeper.LiveJob.Set(g.ctx, "done"))
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *exported), "the imported job's write takes its stale entry out")
	has, err := g.keeper.LiveJob.Has(g.ctx, "done")
	require.NoError(t, err)
	require.False(t, has)

	h := initFixture(t)
	require.NoError(t, h.keeper.LiveJob.Set(h.ctx, "nobody"))
	require.ErrorContains(t, h.keeper.InitGenesis(h.ctx, *exported), `live-job index entry "nobody" names no live job`)
}
