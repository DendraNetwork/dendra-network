package keeper_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G18, the deletion of finished jobs (job_prune.go). The properties:
//   - every passage from live to finished is dated, whatever job_retention_blocks is, and 0 deletes nothing;
//   - a job is deleted only once it finished more than job_retention_blocks blocks ago, with what only
//     settled it, and its id is never opened again;
//   - every obligation keeps the job, a store the pass cannot read keeps it, and the kept job's retention
//     starts again;
//   - the pass is bounded per block and takes the oldest first;
//   - the deletion moves no coin and changes no consensus walk, on the shipped paths and on random states;
//   - an export and an import carry the dates and the deleted ids, and an upgraded state deletes nothing the
//     old binary kept.

// g18Ret is the retention the unit benches post, with job_expiry_blocks at the same value (g18Arm).
const g18Ret = 100

// g18Arm posts job_retention_blocks. The premise is Params.Validate: when the effective expiry is above the
// retention, job_expiry_blocks is brought down to it, so no bench runs on a value the chain would refuse.
func g18Arm(t *testing.T, f *fixture, ctx context.Context, retention uint64) {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.JobRetentionBlocks = retention
	if retention > 0 && uint64(keeper.EffectiveJobExpiryForTest(p)) > retention {
		p.JobExpiryBlocks = retention
	}
	keeper.RequireValidButForTheMode(t, p, "premise: a value the chain accepts")
	require.NoError(t, f.keeper.Params.Set(ctx, p))
}

// g18At is the context of block h, with an event manager of its own.
func g18At(ctx context.Context, h int64) sdk.Context {
	return sdk.UnwrapSDKContext(ctx).WithBlockHeight(h).WithEventManager(sdk.NewEventManager())
}

// g18Finish writes job `id` live at height `open`, then in the finished `state` at height `at`, through the
// collection, as the handlers do.
func g18Finish(t *testing.T, f *fixture, id string, open, at int64, state string) {
	t.Helper()
	require.False(t, keeper.JobIsLiveForTest(state), "premise: %q is a finished state", state)
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, open), id, types.Job{JobId: id, State: "open", Fee: 500}))
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, at), id, types.Job{JobId: id, State: state, Fee: 500}))
}

// g18Roles are the four commit roles of a job (types/commit_key.go), each written by g18Settled.
var g18Roles = []string{"__m1", "__verdict__m2", "__redo__m3", "__redo__verdict__m4"}

// g18Settled writes what only serves to settle job `id`: a landed beacon, a work committee, a pool freeze
// height, an answer anchor, a booked declaration and one commit of each role.
func g18Settled(t *testing.T, f *fixture, ctx context.Context, id string) {
	t.Helper()
	require.NoError(t, f.keeper.Beacon.Set(ctx, id, types.Beacon{JobId: id, Seed: "landed"}))
	require.NoError(t, f.keeper.WorkCommittee.Set(ctx, id, "m1,m2,m3"))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, id, 5))
	require.NoError(t, f.keeper.JobAnswerAnchor.Set(ctx, id, 11))
	require.NoError(t, f.keeper.PendingDeclaration.Set(ctx, id))
	for _, role := range g18Roles {
		require.NoError(t, f.keeper.Commit.Set(ctx, id+role, types.Commit{JobId: id + role, ResultCommit: "r"}))
	}
}

// g18SettleStores says which of the stores g18Settled writes still hold job `id`.
func g18SettleStores(t *testing.T, f *fixture, ctx context.Context, id string) map[string]bool {
	t.Helper()
	has := func(ok bool, err error) bool {
		require.NoError(t, err)
		return ok
	}
	m := map[string]bool{
		"beacon":             has(f.keeper.Beacon.Has(ctx, id)),
		"work committee":     has(f.keeper.WorkCommittee.Has(ctx, id)),
		"pool freeze height": has(f.keeper.JobPoolFreezeHeight.Has(ctx, id)),
		"answer anchor":      has(f.keeper.JobAnswerAnchor.Has(ctx, id)),
		"declaration":        has(f.keeper.PendingDeclaration.Has(ctx, id)),
	}
	for _, role := range g18Roles {
		m["commit "+role] = has(f.keeper.Commit.Has(ctx, id+role))
	}
	return m
}

// g18Without is `list` without `name`. An end blocker that does not delete a finished job still consumes its
// booked declaration: judgeDeclarations (job_expiry.go) refuses it once the job is no longer open.
func g18Without(list []string, name string) []string {
	var out []string
	for _, s := range list {
		if s != name {
			out = append(out, s)
		}
	}
	return out
}

// g18Coins is what a deletion must not change: the balances the mock bank holds, and the liabilities
// accounting_invariant_test.go::jobsSurplus counts, read against a balance far above any state of a bench so
// that an unfunded random state can be compared too.
func g18Coins(t *testing.T, f *fixture, ctx context.Context) string {
	t.Helper()
	over, err := jobsSurplus(ctx, f.keeper, sdkmath.NewInt(1<<62))
	require.NoError(t, err)
	return fmt.Sprintf("balances %v, module %v, burned %v, surplus over 2^62 %s", f.bank.bal, f.bank.mod, f.bank.burned, over)
}

// g18Present lists the stores of g18SettleStores that still hold job `id`, sorted.
func g18Present(t *testing.T, f *fixture, ctx context.Context, id string) []string {
	t.Helper()
	var out []string
	for name, ok := range g18SettleStores(t, f, ctx, id) {
		if ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// g18Dates reads the finish dates, and checks that the queue the pass walks is their exact twin.
func g18Dates(t *testing.T, f *fixture, ctx context.Context) map[string]int64 {
	t.Helper()
	dates, queue := map[string]int64{}, map[string]int64{}
	require.NoError(t, f.keeper.JobFinishHeight.Walk(ctx, nil, func(id string, h int64) (bool, error) {
		dates[id] = h
		return false, nil
	}))
	require.NoError(t, f.keeper.JobFinished.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		_, dup := queue[key.K2()]
		require.False(t, dup, "job %q is queued twice", key.K2())
		queue[key.K2()] = key.K1()
		return false, nil
	}))
	require.Equal(t, dates, queue, "the queue is the exact twin of the dates")
	return dates
}

func g18Stored(t *testing.T, f *fixture, ctx context.Context, id string) bool {
	t.Helper()
	ok, err := f.keeper.Job.Has(ctx, id)
	require.NoError(t, err)
	return ok
}

func g18Dead(t *testing.T, f *fixture, ctx context.Context, id string) bool {
	t.Helper()
	ok, err := f.keeper.JobTombstone.Has(ctx, id)
	require.NoError(t, err)
	return ok
}

// g18Commits counts the commits ParseCommitKey assigns to job `id`.
func g18Commits(t *testing.T, f *fixture, ctx context.Context, id string) int {
	t.Helper()
	n := 0
	require.NoError(t, f.keeper.Commit.Walk(ctx, new(collections.Range[string]).Prefix(id+"__"),
		func(key string, _ types.Commit) (bool, error) {
			if p, ok := types.ParseCommitKey(key); ok && p.JobScoped() && p.JobId == id {
				n++
			}
			return false, nil
		}))
	return n
}

// g18DeletedEvents returns the `job_deleted` events of a context, in their order, as attribute maps.
func g18DeletedEvents(c sdk.Context) []map[string]string {
	var out []map[string]string
	for _, e := range c.EventManager().Events() {
		if e.Type != "job_deleted" {
			continue
		}
		attrs := map[string]string{}
		for _, a := range e.Attributes {
			attrs[a.Key] = a.Value
		}
		out = append(out, attrs)
	}
	return out
}

func g18Prune(t *testing.T, f *fixture, h int64) (keeper.PruneReportForTest, sdk.Context) {
	t.Helper()
	c := g18At(f.ctx, h)
	return f.keeper.PruneFinishedJobsForTest(c, h), c
}

// g18SetPrefix is the store prefix of a key set.
func g18SetPrefix[K any](s collections.KeySet[K]) []byte {
	return collections.Map[K, collections.NoValue](s).GetPrefix()
}

// g18Obligation is one clause of job_prune.go::jobObligation: how to give a job that obligation and how to
// take it away.
type g18Obligation struct {
	name       string // as jobObligation names it
	set, clear func(k keeper.Keeper, ctx context.Context, id string) error
}

func g18HeldRow(name string, m func(keeper.Keeper) collections.Map[string, uint64]) g18Obligation {
	return g18Obligation{name,
		func(k keeper.Keeper, ctx context.Context, id string) error { return m(k).Set(ctx, id, 7) },
		func(k keeper.Keeper, ctx context.Context, id string) error { return m(k).Remove(ctx, id) }}
}

func g18MarkRow(name string, s func(keeper.Keeper) collections.KeySet[string]) g18Obligation {
	return g18Obligation{name,
		func(k keeper.Keeper, ctx context.Context, id string) error { return s(k).Set(ctx, id) },
		func(k keeper.Keeper, ctx context.Context, id string) error { return s(k).Remove(ctx, id) }}
}

func g18CommitteeRow(name string, key func(string) string) g18Obligation {
	return g18Obligation{name,
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.AuditCommittee.Set(ctx, key(id), "m1,m2")
		},
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.AuditCommittee.Remove(ctx, key(id))
		}}
}

func g18SinceRow(name string, key func(string) string) g18Obligation {
	return g18Obligation{name,
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.CommitteeSince.Set(ctx, key(id), 5)
		},
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.CommitteeSince.Remove(ctx, key(id))
		}}
}

func g18RoundRow(name string, key func(string) string) g18Obligation {
	return g18Obligation{name,
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.VerdictRounds.Set(ctx, key(id), types.VerdictRound{JuryKey: key(id), Round: 1})
		},
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.VerdictRounds.Remove(ctx, key(id))
		}}
}

func g18Same(id string) string { return id }

// g18SetBond writes the dispute bond recorded on job `id`.
func g18SetBond(k keeper.Keeper, ctx context.Context, id string, bond uint64) error {
	job, err := k.Job.Get(ctx, id)
	if err != nil {
		return err
	}
	job.DisputeBond = bond
	return k.Job.Set(ctx, id, job)
}

// g18Obligations is every clause of jobObligation, in its order, but the first: the escrow its state leaves
// open, which no store holds (TestG18_EachObligationKeepsTheJobAndItsRetentionRestarts takes it apart). The
// bond is the least one: a single unit still owed keeps the job.
var g18Obligations = []g18Obligation{
	{"dispute bond unpaid",
		func(k keeper.Keeper, ctx context.Context, id string) error { return g18SetBond(k, ctx, id, 1) },
		func(k keeper.Keeper, ctx context.Context, id string) error { return g18SetBond(k, ctx, id, 0) }},
	{"audit lottery pending",
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.PendingAudit.Set(ctx, collections.Join(int64(5), id))
		},
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.PendingAudit.Remove(ctx, collections.Join(int64(5), id))
		}},
	g18HeldRow("held fee", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldFee }),
	g18HeldRow("held burn", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldBurn }),
	g18HeldRow("held validator share", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldValidatorShare }),
	g18HeldRow("held team share", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldTeamShare }),
	g18HeldRow("held treasury share", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldTreasuryShare }),
	g18HeldRow("held demand", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldDemand }),
	g18HeldRow("held judge share", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldJudgeShare }),
	g18HeldRow("held since", func(k keeper.Keeper) collections.Map[string, uint64] { return k.HeldSince }),
	g18MarkRow("held release due", func(k keeper.Keeper) collections.KeySet[string] { return k.PendingHeldRelease }),
	g18MarkRow("audit selected", func(k keeper.Keeper) collections.KeySet[string] { return k.AuditSelected }),
	g18CommitteeRow("audit committee", g18Same),
	g18CommitteeRow("redo committee", keeper.RedoAnchorKeyForTest),
	g18CommitteeRow("human dispute", keeper.HumanDisputeKeyForTest),
	g18SinceRow("committee date", g18Same),
	g18SinceRow("redo committee date", keeper.RedoAnchorKeyForTest),
	g18RoundRow("verdict round", g18Same),
	g18RoundRow("redo verdict round", keeper.RedoAnchorKeyForTest),
	{"reveal pending",
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.Beacon.Set(ctx, id, types.Beacon{JobId: id})
		},
		func(k keeper.Keeper, ctx context.Context, id string) error {
			return k.Beacon.Set(ctx, id, types.Beacon{JobId: id, Seed: "landed"})
		}},
}

// g18Fault makes the reads under the prefixes it holds fail: Get, Has and the iterators, which is how a
// collection reads (Map.Get, Map.Has, Walk). With `once`, only the first such read fails, and the next ones
// succeed: a caller that goes on after a failed read is then seen acting on what it did not read.
type g18Fault struct {
	prefixes [][]byte
	once     bool
}

var errG18Read = errors.New("injected failure of a read")

func (f *g18Fault) hit(key []byte) bool {
	for _, p := range f.prefixes {
		if bytes.HasPrefix(key, p) {
			if f.once {
				f.prefixes = nil
			}
			return true
		}
	}
	return false
}

type g18FaultyService struct {
	corestore.KVStoreService
	fault *g18Fault
}

func (s g18FaultyService) OpenKVStore(ctx context.Context) corestore.KVStore {
	return g18FaultyStore{KVStore: s.KVStoreService.OpenKVStore(ctx), fault: s.fault}
}

type g18FaultyStore struct {
	corestore.KVStore
	fault *g18Fault
}

func (s g18FaultyStore) Get(key []byte) ([]byte, error) {
	if s.fault.hit(key) {
		return nil, errG18Read
	}
	return s.KVStore.Get(key)
}

func (s g18FaultyStore) Has(key []byte) (bool, error) {
	if s.fault.hit(key) {
		return false, errG18Read
	}
	return s.KVStore.Has(key)
}

func (s g18FaultyStore) Iterator(start, end []byte) (corestore.Iterator, error) {
	if s.fault.hit(start) {
		return nil, errG18Read
	}
	return s.KVStore.Iterator(start, end)
}

func (s g18FaultyStore) ReverseIterator(start, end []byte) (corestore.Iterator, error) {
	if s.fault.hit(start) {
		return nil, errG18Read
	}
	return s.KVStore.ReverseIterator(start, end)
}

// g18ReadFaultFixture is initFixture over a store whose reads can be made to fail by prefix.
func g18ReadFaultFixture(t *testing.T) (*fixture, *g18Fault) {
	t.Helper()
	fault := &g18Fault{}
	f := initFixtureWithStore(t, func(svc corestore.KVStoreService) corestore.KVStoreService {
		return g18FaultyService{KVStoreService: svc, fault: fault}
	}, nil)
	return f, fault
}

// g18FaultRegistry is g8Fixture over that store, the registry off.
func g18FaultRegistry(t *testing.T) (*fixture, sdk.Context, types.MsgServer, string, *g18Fault) {
	t.Helper()
	f, fault := g18ReadFaultFixture(t)
	seedJurorPool(t, f, 5)
	for i, name := range []string{"g8-operator-a", "g8-operator-b", "g8-operator-c"} {
		m := registeredMiner(t, byte(0x51+0x10*i), 1_000_000)
		m.Operator = ssAddr20(t, f, name)
		require.NoError(t, gvSetMiner(f, f.ctx, m.MinerId, m))
	}
	ctx, srv, client := armedRegistry(t, f)
	g8Armed(t, f, ctx, false)
	return f, ctx, srv, client, fault
}

// g18Walks is what the consensus walks answer on a state: the exit guard of each miner, the freeze floors,
// the open fees and the held summary.
func g18Walks(t *testing.T, f *fixture, ctx sdk.Context, miners []string) string {
	t.Helper()
	var b strings.Builder
	all := map[string]bool{}
	for _, m := range miners {
		all[m] = true
		open, err := f.keeper.HasOpenObligationForTest(ctx, m)
		require.NoError(t, err)
		fmt.Fprintf(&b, "open %s %v; ", m, open)
	}
	floor, err := f.keeper.ObligationFreezeFloorForTest(ctx, all)
	require.NoError(t, err)
	fees, err := f.keeper.OpenJobFeesForTest(ctx, "")
	require.NoError(t, err)
	held, err := keeper.NewQueryServerImpl(f.keeper).HeldSummary(ctx, &types.QueryHeldSummaryRequest{})
	require.NoError(t, err)
	fmt.Fprintf(&b, "floor %v; fees %v; held %v", floor, fees, held)
	return b.String()
}

// (1) Every passage from live to finished is dated by the write that makes it, through the Job collection,
// armed or not: a later arming reaches the jobs that finished while it was 0. A job already finished keeps
// its date, a dispute takes it away, the resolution dates it again, a job written finished with no record
// gets none, a removed job loses it. Then a random sequence of writes and removals is checked against the
// rule after each step. At 0 the end blocker deletes nothing, however old the dates.
func TestG18_TheFinishHeightIsRecordedAtEveryFinishArmedOrNot(t *testing.T) {
	for _, retention := range []uint64{0, g18Ret} {
		t.Run(fmt.Sprintf("job_retention_blocks %d", retention), func(t *testing.T) {
			f := initFixture(t)
			g18Arm(t, f, f.ctx, retention)
			set := func(h int64, id, state string) {
				require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, h), id, types.Job{JobId: id, State: state}))
			}
			set(10, "a", "open")
			require.Empty(t, g18Dates(t, f, f.ctx), "a live job has no date")
			set(20, "a", "open+paid+optimistic")
			require.Equal(t, map[string]int64{"a": 20}, g18Dates(t, f, f.ctx), "dated by the write that finishes it")
			set(30, "a", "open+paid+optimistic+settled")
			require.Equal(t, map[string]int64{"a": 20}, g18Dates(t, f, f.ctx), "a job already finished keeps its date")
			set(40, "a", "open+paid+optimistic+disputed")
			require.Empty(t, g18Dates(t, f, f.ctx), "a dispute makes it live again")
			set(50, "a", "open+paid+optimistic+disputed+resolved")
			require.Equal(t, map[string]int64{"a": 50}, g18Dates(t, f, f.ctx), "finished again, dated again")
			set(60, "b", "open+expired+refunded")
			require.Equal(t, map[string]int64{"a": 50}, g18Dates(t, f, f.ctx), "written finished with no record: no date")
			set(60, "c", "open")
			set(70, "c", "open+expired+refunded")
			require.Equal(t, map[string]int64{"a": 50, "c": 70}, g18Dates(t, f, f.ctx))
			require.NoError(t, f.keeper.Job.Remove(g18At(f.ctx, 80), "c"))
			require.Equal(t, map[string]int64{"a": 50}, g18Dates(t, f, f.ctx), "a removed job loses its date")

			if retention == 0 {
				for _, h := range []int64{1_000, 1_000_000} {
					c := g18At(f.ctx, h)
					require.NoError(t, f.keeper.EndBlock(c))
					require.Empty(t, g18DeletedEvents(c))
				}
				require.True(t, g18Stored(t, f, f.ctx, "a"), "dormant: nothing is deleted")
				require.True(t, g18Stored(t, f, f.ctx, "b"))
				require.Equal(t, map[string]int64{"a": 50}, g18Dates(t, f, f.ctx), "dormant: the dates stay")
				r, _ := g18Prune(t, f, 1_000_000)
				require.Equal(t, keeper.PruneReportForTest{}, r)
			}
		})
	}

	f := initFixture(t)
	r := rand.New(rand.NewSource(18))
	model, states := map[string]int64{}, map[string]string{}
	dated, kept, forgotten, removed := 0, 0, 0, 0
	h := int64(100)
	for step := 0; step < 3000; step++ {
		h += int64(r.Intn(3))
		id := fmt.Sprintf("r%02d", r.Intn(20))
		c := g18At(f.ctx, h)
		_, wasDated := model[id]
		if r.Intn(10) == 0 {
			require.NoError(t, f.keeper.Job.Remove(c, id))
			if wasDated {
				removed++
			}
			delete(model, id)
			delete(states, id)
		} else {
			state := randomState(r)
			old, had := states[id]
			require.NoError(t, f.keeper.Job.Set(c, id, types.Job{JobId: id, State: state}))
			switch {
			case keeper.JobIsLiveForTest(state):
				if wasDated {
					forgotten++
				}
				delete(model, id)
			case had && keeper.JobIsLiveForTest(old):
				model[id] = h
				dated++
			case wasDated:
				kept++
			}
			states[id] = state
		}
		require.Equal(t, model, g18Dates(t, f, f.ctx), "step %d", step)
	}
	t.Logf("random writes: %d datings, %d dates kept by a finished write, %d taken away by a live write, %d by a removal",
		dated, kept, forgotten, removed)
	for name, n := range map[string]int{"dating": dated, "kept date": kept, "live write": forgotten, "removal": removed} {
		require.Positive(t, n, "the random writes never produced a case %q", name)
	}
}

// (1b) A write the index cannot date fails (job_prune.go::finishedJobIndex): with the previous record or the
// date unreadable, the write of a job returns the read error rather than leave a finished job undated, a live
// one dated, or a queue entry without its date; the transaction that made it is then refused. The readable
// twin of each write succeeds and dates as (1) says.
func TestG18_AWriteTheIndexCannotDateFails(t *testing.T) {
	live := types.Job{JobId: "w", State: "open", Fee: 500}
	done := types.Job{JobId: "w", State: "open+settled", Fee: 500}
	disputed := types.Job{JobId: "w", State: "open+settled+disputed", Fee: 500}
	require.True(t, keeper.JobIsLiveForTest(disputed.State), "premise: a dispute makes the job live again")
	setLive := func(t *testing.T, f *fixture) {
		require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 10), "w", live))
	}
	setDone := func(t *testing.T, f *fixture) {
		setLive(t, f)
		require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 20), "w", done))
		require.Equal(t, map[string]int64{"w": 20}, g18Dates(t, f, f.ctx), "premise: dated")
	}
	jobPrefix := func(*fixture) []byte { return types.JobKey.Bytes() }
	datePrefix := func(f *fixture) []byte { return f.keeper.JobFinishHeight.GetPrefix() }
	for _, c := range []struct {
		name   string
		before func(t *testing.T, f *fixture)
		prefix func(f *fixture) []byte
		write  func(f *fixture) error
		dates  map[string]int64
	}{
		{"finished, the previous record unreadable", setLive, jobPrefix,
			func(f *fixture) error { return f.keeper.Job.Set(g18At(f.ctx, 30), "w", done) }, map[string]int64{"w": 30}},
		{"finished, the date unreadable", setLive, datePrefix,
			func(f *fixture) error { return f.keeper.Job.Set(g18At(f.ctx, 30), "w", done) }, map[string]int64{"w": 30}},
		{"live again, the date unreadable", setDone, datePrefix,
			func(f *fixture) error { return f.keeper.Job.Set(g18At(f.ctx, 30), "w", disputed) }, map[string]int64{}},
		{"removed, the date unreadable", setDone, datePrefix,
			func(f *fixture) error { return f.keeper.Job.Remove(g18At(f.ctx, 30), "w") }, map[string]int64{}},
	} {
		for _, readable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, readable %v", c.name, readable), func(t *testing.T) {
				f, fault := g18ReadFaultFixture(t)
				c.before(t, f)
				if !readable {
					fault.prefixes = [][]byte{c.prefix(f)}
				}
				err := c.write(f)
				fault.prefixes = nil
				if !readable {
					require.ErrorIs(t, err, errG18Read)
					return
				}
				require.NoError(t, err)
				require.Equal(t, c.dates, g18Dates(t, f, f.ctx))
			})
		}
	}
}

// (2) A job is deleted by the end blocker once it finished more than job_retention_blocks blocks ago, not
// at exactly that age, with every store that only settled it; its id is tombstoned and its date leaves the
// queue, with a `job_deleted` event. Its neighbours are untouched: job "d_", whose commits sit under "d___"
// and which is still live; job "d2", finished later; the epoch markers of an id shaped like an epoch.
func TestG18_DeletesAJobOnlyPastItsRetention(t *testing.T) {
	f := initFixture(t)
	g18Arm(t, f, f.ctx, g18Ret)
	g18Finish(t, f, "d", 10, 20, "open+paid+optimistic")
	g18Settled(t, f, f.ctx, "d")
	g18Finish(t, f, "e5", 10, 20, "open+expired+refunded")
	g18Settled(t, f, f.ctx, "e5")
	g18Finish(t, f, "d2", 10, 25, "open+settled")
	g18Settled(t, f, f.ctx, "d2")
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 10), "d_", types.Job{JobId: "d_", State: "open", Fee: 500}))
	// "d__x__y" is under the prefix of d, but ParseCommitKey names it a commit of "d__x", an id no job can have.
	neighbours := []string{"d___m1", "d___verdict__m2", "d___redo__m3", "e5__reveals__m1", "e5__reveals__m2", "d__x__y"}
	for _, key := range neighbours {
		require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
	}
	all := g18Present(t, f, f.ctx, "d")
	require.Len(t, all, 9, "premise: every settlement store holds the job")

	at := g18At(f.ctx, 20+g18Ret)
	require.NoError(t, f.keeper.EndBlock(at))
	require.Empty(t, g18DeletedEvents(at), "exactly job_retention_blocks after its finish: kept")
	require.True(t, g18Stored(t, f, f.ctx, "d"))
	kept := g18Without(all, "declaration")
	require.Equal(t, kept, g18Present(t, f, f.ctx, "d"))

	past := g18At(f.ctx, 21+g18Ret)
	require.NoError(t, f.keeper.EndBlock(past))
	for _, id := range []string{"d", "e5"} {
		require.False(t, g18Stored(t, f, f.ctx, id), "%s: deleted one block past its retention", id)
		require.Empty(t, g18Present(t, f, f.ctx, id), "%s: with every store that only settled it", id)
		require.True(t, g18Dead(t, f, f.ctx, id), "%s: its id is tombstoned", id)
	}
	require.Equal(t, map[string]int64{"d2": 25}, g18Dates(t, f, f.ctx), "the dates of the deleted jobs leave the queue")
	events := g18DeletedEvents(past)
	require.Len(t, events, 2)
	require.Equal(t, map[string]string{"job_id": "d", "finish_height": "20", "height": fmt.Sprint(21 + g18Ret)}, events[0])
	require.Equal(t, "e5", events[1]["job_id"])

	require.True(t, g18Stored(t, f, f.ctx, "d_"), "the live job d_ is untouched")
	require.True(t, g18Stored(t, f, f.ctx, "d2"), "d2 finished later: not yet due")
	require.Equal(t, kept, g18Present(t, f, f.ctx, "d2"))
	for _, key := range neighbours {
		has, err := f.keeper.Commit.Has(f.ctx, key)
		require.NoError(t, err)
		require.True(t, has, "%s belongs to no deleted job", key)
	}
	for _, id := range []string{"d_", "d2"} {
		require.False(t, g18Dead(t, f, f.ctx, id))
	}

	later := g18At(f.ctx, 26+g18Ret)
	require.NoError(t, f.keeper.EndBlock(later))
	require.False(t, g18Stored(t, f, f.ctx, "d2"), "d2 goes one block past its own retention")
	require.Empty(t, g18Dates(t, f, f.ctx))
	require.True(t, g18Stored(t, f, f.ctx, "d_"))
}

// (2b) A queue entry that names no finished job of that date is dropped and deletes nothing: an entry on a
// live job, one whose date is not the job's, one on an id neither stored nor deleted. No write through the
// collection leaves one (g18Dates checks the twins after every bench); the pass does not rely on it.
func TestG18_AStrayEntryIsDroppedAndDeletesNothing(t *testing.T) {
	f := initFixture(t)
	g18Arm(t, f, f.ctx, g18Ret)
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 10), "live", types.Job{JobId: "live", State: "open", Fee: 500}))
	g18Finish(t, f, "late", 10, 50, "open+settled")
	for _, id := range []string{"live", "late", "ghost"} {
		require.NoError(t, f.keeper.JobFinished.Set(f.ctx, collections.Join(int64(5), id)))
	}
	require.NoError(t, f.keeper.JobFinishHeight.Set(f.ctx, "live", 5))
	r, c := g18Prune(t, f, 6+g18Ret)
	require.NoError(t, r.Err)
	require.Equal(t, keeper.PruneReportForTest{Stray: 3}, r)
	require.Empty(t, g18DeletedEvents(c))
	for _, id := range []string{"live", "late"} {
		require.True(t, g18Stored(t, f, f.ctx, id), id)
	}
	for _, id := range []string{"live", "late", "ghost"} {
		require.False(t, g18Dead(t, f, f.ctx, id), id)
	}
	require.Equal(t, map[string]int64{"late": 50}, g18Dates(t, f, f.ctx), "the strays go, the true date stays")
	r, _ = g18Prune(t, f, 51+g18Ret)
	require.NoError(t, r.Err)
	require.Equal(t, 1, r.Deleted, "the job goes at its own date")
	require.True(t, g18Stored(t, f, f.ctx, "live"))
}

// (3) Each obligation, alone, keeps a finished job whole, and dates it again at the block that kept it: its
// retention starts again. Once the obligation is gone the job is deleted one block past that new retention,
// not before.
func TestG18_EachObligationKeepsTheJobAndItsRetentionRestarts(t *testing.T) {
	require.Len(t, g18Obligations, 20, "the table names every clause of jobObligation")
	for _, ob := range g18Obligations {
		t.Run(ob.name, func(t *testing.T) {
			f := initFixture(t)
			g18Arm(t, f, f.ctx, g18Ret)
			g18Finish(t, f, "o", 10, 20, "open+paid+optimistic")
			g18Settled(t, f, f.ctx, "o")
			require.NoError(t, ob.set(f.keeper, f.ctx, "o"))
			if ob.name != "audit lottery pending" { // the lottery is read by the pass, not by this hook
				held, err := f.keeper.JobObligationForTest(f.ctx, "o")
				require.NoError(t, err)
				require.Equal(t, ob.name, held)
			}
			whole := g18Present(t, f, f.ctx, "o")

			h := int64(21 + g18Ret)
			r, _ := g18Prune(t, f, h)
			require.NoError(t, r.Err)
			require.Equal(t, keeper.PruneReportForTest{Kept: 1}, r)
			require.True(t, g18Stored(t, f, f.ctx, "o"))
			require.Equal(t, whole, g18Present(t, f, f.ctx, "o"), "kept whole")
			require.Equal(t, map[string]int64{"o": h}, g18Dates(t, f, f.ctx), "dated again: its retention starts again")

			require.NoError(t, ob.clear(f.keeper, f.ctx, "o"))
			r, _ = g18Prune(t, f, h+g18Ret)
			require.Equal(t, keeper.PruneReportForTest{}, r, "not due before its new retention")
			require.True(t, g18Stored(t, f, f.ctx, "o"))
			r, _ = g18Prune(t, f, h+g18Ret+1)
			require.NoError(t, r.Err)
			require.Equal(t, 1, r.Deleted)
			require.False(t, g18Stored(t, f, f.ctx, "o"))
			require.True(t, g18Dead(t, f, f.ctx, "o"))
		})
	}

	// A job finished by a resolution alone, its escrow neither paid nor returned, is kept the same way.
	f := initFixture(t)
	g18Arm(t, f, f.ctx, g18Ret)
	g18Finish(t, f, "u", 10, 20, "open+verified+resolved")
	r, _ := g18Prune(t, f, 21+g18Ret)
	require.NoError(t, r.Err)
	require.Equal(t, keeper.PruneReportForTest{Kept: 1}, r)
	require.True(t, g18Stored(t, f, f.ctx, "u"))
	require.Equal(t, map[string]int64{"u": 21 + g18Ret}, g18Dates(t, f, f.ctx))
}

// (4) A store the pass cannot read keeps the job: the pass stops on the error, writes nothing about the
// entry, and the end blocker goes on. Each read the pass makes is failed in turn, for good and then once (a
// pass that went on after the failed read would act on what the next read says); the twin, with the same
// store readable, deletes the job, so the fault is the only reason it stayed.
func TestG18_AStoreItCannotReadKeepsTheJob(t *testing.T) {
	type probe struct {
		name         string
		prefix       func(k keeper.Keeper) []byte
		continuation bool // the job record is already gone, its last commits left (the tombstone is read)
	}
	probes := []probe{
		{"module parameters", func(keeper.Keeper) []byte { return types.ParamsKey.Bytes() }, false},
		{"finished-job queue", func(k keeper.Keeper) []byte { return g18SetPrefix(k.JobFinished) }, false},
		{"audit lottery queue", func(k keeper.Keeper) []byte { return g18SetPrefix(k.PendingAudit) }, false},
		{"job store", func(keeper.Keeper) []byte { return types.JobKey.Bytes() }, false},
		{"finish dates", func(k keeper.Keeper) []byte { return k.JobFinishHeight.GetPrefix() }, false},
		{"commit store", func(k keeper.Keeper) []byte { return k.Commit.GetPrefix() }, false},
		{"commit store, continuation", func(k keeper.Keeper) []byte { return k.Commit.GetPrefix() }, true},
		{"deleted-job registry", func(k keeper.Keeper) []byte { return g18SetPrefix(k.JobTombstone) }, true},
		{"held fee", func(k keeper.Keeper) []byte { return k.HeldFee.GetPrefix() }, false},
		{"held burn", func(k keeper.Keeper) []byte { return k.HeldBurn.GetPrefix() }, false},
		{"held validator share", func(k keeper.Keeper) []byte { return k.HeldValidatorShare.GetPrefix() }, false},
		{"held team share", func(k keeper.Keeper) []byte { return k.HeldTeamShare.GetPrefix() }, false},
		{"held treasury share", func(k keeper.Keeper) []byte { return k.HeldTreasuryShare.GetPrefix() }, false},
		{"held demand", func(k keeper.Keeper) []byte { return k.HeldDemand.GetPrefix() }, false},
		{"held judge share", func(k keeper.Keeper) []byte { return k.HeldJudgeShare.GetPrefix() }, false},
		{"held since", func(k keeper.Keeper) []byte { return k.HeldSince.GetPrefix() }, false},
		{"held release due", func(k keeper.Keeper) []byte { return g18SetPrefix(k.PendingHeldRelease) }, false},
		{"audit selected", func(k keeper.Keeper) []byte { return g18SetPrefix(k.AuditSelected) }, false},
		{"audit committee", func(k keeper.Keeper) []byte { return k.AuditCommittee.GetPrefix() }, false},
		{"committee date", func(k keeper.Keeper) []byte { return k.CommitteeSince.GetPrefix() }, false},
		{"verdict round", func(k keeper.Keeper) []byte { return k.VerdictRounds.GetPrefix() }, false},
		{"beacon", func(k keeper.Keeper) []byte { return k.Beacon.GetPrefix() }, false},
	}
	type faultRun struct {
		p    probe
		once bool
	}
	var runs []faultRun
	for _, p := range probes {
		runs = append(runs, faultRun{p, false}, faultRun{p, true})
	}
	for _, run := range runs {
		p := run.p
		mode := "every read fails"
		if run.once {
			mode = "the first read fails"
		}
		t.Run(p.name+", "+mode, func(t *testing.T) {
			f, fault := g18ReadFaultFixture(t)
			fault.once = run.once
			g18Arm(t, f, f.ctx, g18Ret)
			g18Finish(t, f, "r", 10, 20, "open+settled")
			g18Settled(t, f, f.ctx, "r")
			g18Finish(t, f, "s", 10, 20, "open+settled") // due behind "r": the stopped pass must not reach it
			h := int64(21 + g18Ret)
			if p.continuation {
				for i := 0; i < keeper.PruneMaxKeysPerBlockForTest; i++ {
					key := fmt.Sprintf("r__y%05d", i)
					require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
				}
				r, _ := g18Prune(t, f, h)
				require.NoError(t, r.Err)
				require.Equal(t, 1, r.Deleted)
				require.False(t, g18Stored(t, f, f.ctx, "r"), "premise: the record is gone")
				require.Positive(t, g18Commits(t, f, f.ctx, "r"), "premise: commits are left")
				h++
			}
			state := func() string {
				return fmt.Sprintf("stored %v, dead %v, dates %v, stores %v, commits %d, s stored %v", g18Stored(t, f, f.ctx, "r"),
					g18Dead(t, f, f.ctx, "r"), g18Dates(t, f, f.ctx), g18Present(t, f, f.ctx, "r"), g18Commits(t, f, f.ctx, "r"),
					g18Stored(t, f, f.ctx, "s"))
			}
			before := state()

			fault.prefixes = [][]byte{p.prefix(f.keeper)}
			r, c := g18Prune(t, f, h)
			fault.prefixes = nil
			require.ErrorIs(t, r.Err, errG18Read)
			require.Zero(t, r.Deleted+r.Kept+r.Stray+r.Keys)
			require.Empty(t, g18DeletedEvents(c))
			require.Equal(t, before, state(), "nothing about the entry was written")

			r, _ = g18Prune(t, f, h)
			require.NoError(t, r.Err, "the twin, readable")
			require.False(t, g18Stored(t, f, f.ctx, "r"))
			require.False(t, g18Stored(t, f, f.ctx, "s"))
			require.Empty(t, g18Present(t, f, f.ctx, "r"), "with every store that only settled it")
			require.Zero(t, g18Commits(t, f, f.ctx, "r"))
			require.Empty(t, g18Dates(t, f, f.ctx))
		})
	}

	// The end blocker logs the stopped pass and goes on.
	f, fault := g18ReadFaultFixture(t)
	g18Arm(t, f, f.ctx, g18Ret)
	g18Finish(t, f, "r", 10, 20, "open+settled")
	fault.prefixes = [][]byte{g18SetPrefix(f.keeper.JobFinished)}
	require.NoError(t, f.keeper.EndBlock(g18At(f.ctx, 21+g18Ret)))
	fault.prefixes = nil
	require.True(t, g18Stored(t, f, f.ctx, "r"))
}

// (5) The pass is bounded and takes the oldest first: at most PruneMaxPerBlock deletions, in finish order
// (the ids run the other way, so the store order cannot pass for it); at most PruneScanMaxPerBlock entries
// examined when every one is kept; at most PruneMaxKeysPerBlock commit keys read, a job with more keeping
// its entry until the last is gone and holding back the jobs behind it; the epoch markers of an id shaped
// like an epoch are not even read.
func TestG18_ThePassIsBoundedAndTakesTheOldestFirst(t *testing.T) {
	t.Run("deletions", func(t *testing.T) {
		f := initFixture(t)
		g18Arm(t, f, f.ctx, g18Ret)
		const n = 2*keeper.PruneMaxPerBlockForTest + 50
		var want []string
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("b%03d", n-1-i)
			g18Finish(t, f, id, 10, int64(1000+i), "open+settled")
			want = append(want, id)
		}
		h := int64(1000 + n + g18Ret)
		var got []string
		for pass, deleted := range []int{keeper.PruneMaxPerBlockForTest, keeper.PruneMaxPerBlockForTest, 50, 0} {
			r, c := g18Prune(t, f, h+int64(pass))
			require.NoError(t, r.Err)
			require.Equal(t, deleted, r.Deleted, "pass %d", pass)
			for _, e := range g18DeletedEvents(c) {
				got = append(got, e["job_id"])
			}
		}
		require.Equal(t, want, got, "oldest first")
	})

	t.Run("examinations", func(t *testing.T) {
		f := initFixture(t)
		g18Arm(t, f, f.ctx, g18Ret)
		const n = keeper.PruneScanMaxPerBlockForTest + 50
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("k%03d", i)
			g18Finish(t, f, id, 10, int64(1000+i), "open+settled")
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, id, 1))
		}
		h := int64(1000 + n + g18Ret)
		r, _ := g18Prune(t, f, h)
		require.NoError(t, r.Err)
		require.Equal(t, keeper.PruneReportForTest{Kept: keeper.PruneScanMaxPerBlockForTest}, r)
		dates := g18Dates(t, f, f.ctx)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("k%03d", i)
			want := h
			if i >= keeper.PruneScanMaxPerBlockForTest {
				want = int64(1000 + i) // beyond the bound: not examined, its date untouched
			}
			require.Equal(t, want, dates[id], id)
		}
		r, _ = g18Prune(t, f, h+1)
		require.Equal(t, keeper.PruneReportForTest{Kept: 50}, r, "the rest next block; the kept ones are not due again")
	})

	t.Run("commit keys", func(t *testing.T) {
		f := initFixture(t)
		g18Arm(t, f, f.ctx, g18Ret)
		const many = keeper.PruneMaxKeysPerBlockForTest + 500
		g18Finish(t, f, "big", 10, 20, "open+settled")
		for i := 0; i < many; i++ {
			key := fmt.Sprintf("big__m%05d", i)
			require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
		}
		g18Finish(t, f, "next", 10, 21, "open+settled")
		h := int64(22 + g18Ret)
		r, _ := g18Prune(t, f, h)
		require.NoError(t, r.Err)
		require.Equal(t, keeper.PruneReportForTest{Deleted: 1, Keys: keeper.PruneMaxKeysPerBlockForTest}, r)
		require.False(t, g18Stored(t, f, f.ctx, "big"), "the record goes first")
		require.True(t, g18Dead(t, f, f.ctx, "big"))
		require.Equal(t, 500, g18Commits(t, f, f.ctx, "big"))
		require.Equal(t, map[string]int64{"big": 20, "next": 21}, g18Dates(t, f, f.ctx), "its entry stays until its last commit")
		require.True(t, g18Stored(t, f, f.ctx, "next"), "the block's key budget is spent")

		r, _ = g18Prune(t, f, h+1)
		require.NoError(t, r.Err)
		require.Equal(t, keeper.PruneReportForTest{Deleted: 1, Keys: 500}, r)
		require.Zero(t, g18Commits(t, f, f.ctx, "big"))
		require.False(t, g18Stored(t, f, f.ctx, "next"))
		require.Empty(t, g18Dates(t, f, f.ctx))
	})

	t.Run("epoch markers and the job with one more underscore", func(t *testing.T) {
		f := initFixture(t)
		g18Arm(t, f, f.ctx, g18Ret)
		g18Finish(t, f, "e7", 10, 20, "open+settled")
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "e7__m1", types.Commit{JobId: "e7__m1"}))
		const markers = keeper.PruneMaxKeysPerBlockForTest + 1
		for i := 0; i < markers; i++ {
			key := fmt.Sprintf("e7__reveals__m%05d", i)
			require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
		}
		require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 10), "e7_", types.Job{JobId: "e7_", State: "open", Fee: 500}))
		for i := 0; i < 3; i++ {
			key := fmt.Sprintf("e7___m%d", i) // job "e7_", under the prefix "e7__"
			require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
		}
		r, _ := g18Prune(t, f, 21+g18Ret)
		require.NoError(t, r.Err)
		require.Equal(t, keeper.PruneReportForTest{Deleted: 1, Keys: 1}, r, "only the job's own commit is read")
		n := 0
		require.NoError(t, f.keeper.Commit.Walk(f.ctx, new(collections.Range[string]).Prefix("e7__reveals__"),
			func(string, types.Commit) (bool, error) { n++; return false, nil }))
		require.Equal(t, markers, n, "the markers name no job")
		require.Equal(t, 3, g18Commits(t, f, f.ctx, "e7_"), "the commits of e7_ are not read")
		require.Empty(t, g18Dates(t, f, f.ctx))
	})
}

// (6) A job whose audit draw is pending must not be deleted, and the lottery queue cannot be read by job, so
// the pass reads it whole: up to PruneAuditScanMax entries it deletes, one more and it deletes nothing.
func TestG18_ALongAuditLotteryDeletesNothing(t *testing.T) {
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d over the bound", extra), func(t *testing.T) {
			f := initFixture(t)
			g18Arm(t, f, f.ctx, g18Ret)
			g18Finish(t, f, "l", 10, 20, "open+settled")
			for i := 0; i < keeper.PruneAuditScanMaxForTest+extra; i++ {
				require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(int64(500+i), fmt.Sprintf("other%04d", i))))
			}
			r, _ := g18Prune(t, f, 21+g18Ret)
			if extra == 0 {
				require.NoError(t, r.Err)
				require.Equal(t, 1, r.Deleted)
				return
			}
			require.ErrorIs(t, r.Err, keeper.ErrAuditLotteryTooLongForTest)
			require.Zero(t, r.Deleted)
			require.True(t, g18Stored(t, f, f.ctx, "l"))
			require.Equal(t, map[string]int64{"l": 20}, g18Dates(t, f, f.ctx))
		})
	}
}

// (7) A deleted id is never opened again, refused before the escrow moves; another id opens. A registry of
// deleted ids that cannot be read refuses, and so does a job store that cannot be read.
func TestG18_ADeletedIdIsNeverOpenedAgain(t *testing.T) {
	f, ctx, srv, client, _ := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	require.NoError(t, f.keeper.JobTombstone.Set(ctx, "g18t"))
	before := g18Coins(t, f, ctx)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g18t", Fee: 500})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "was deleted after it finished")
	require.Equal(t, before, g18Coins(t, f, ctx), "refused before the escrow moves")
	require.False(t, g18Stored(t, f, ctx, "g18t"))
	require.Equal(t, int64(-1), g8Due(t, f, ctx, "g18t"), "no appointment booked")
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g18u", Fee: 500})
	require.NoError(t, err, "the twin: an id never deleted opens")

	for name, tc := range map[string]struct {
		prefix func(k keeper.Keeper) []byte
		want   string
	}{
		"deleted-job registry": {func(k keeper.Keeper) []byte { return g18SetPrefix(k.JobTombstone) }, "deleted-job registry unreadable"},
		"job store":            {func(keeper.Keeper) []byte { return types.JobKey.Bytes() }, "job store unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx, srv, client, fault := g18FaultRegistry(t)
			fault.prefixes = [][]byte{tc.prefix(f.keeper)}
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g18v", Fee: 500})
			fault.prefixes = nil
			require.ErrorIs(t, err, sdkerrors.ErrLogic)
			require.ErrorContains(t, err, tc.want)
			// The duplicate check runs after the escrow is taken, which the refused transaction reverts; the
			// in-memory bank cannot revert, so only the record is checked here.
			require.False(t, g18Stored(t, f, ctx, "g18v"))
			_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g18v", Fee: 500})
			require.NoError(t, err, "the twin, readable")
		})
	}
}

// g18Chain is the shipped scenario of g18Scenario, and the height of the first block past the retention of
// its three finished jobs.
type g18Chain struct {
	f      *fixture
	ctx    sdk.Context
	srv    types.MsgServer
	client string
	sender string
	ops    map[string]string
	miners []string
	h      int64
}

var g18ScenarioJobs = []string{"g18A", "g18B", "g18C"}

// g18FreshnessBlocks and g18PruneBlocks are the vitality windows g18Scenario posts: three and seven days at one
// second a block, the compiled values before they were counted at the target interval.
const g18FreshnessBlocks, g18PruneBlocks = 3 * 86_400, 7 * 86_400

// g18Scenario plays the shipped finishing paths, with job_retention_blocks at the effective expiry (the
// least Params.Validate accepts) or at 0: g18A is declared unserved and refunded by the end of its block
// (G16), g18B is served by its whole committee and settled, g18C is refunded by its expiry, and g18D, opened
// later, stays live. The same calls run on both twins.
func g18Scenario(t *testing.T, armed bool) g18Chain {
	t.Helper()
	f, ctx, srv, client, ops := g8Fixture(t)
	g8Armed(t, f, ctx, false)
	f.bank.setBalance(g8Acc(t, f, client), sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1_000_000))))
	var bonds int64
	require.NoError(t, f.keeper.Miner.Walk(ctx, nil, func(_ string, m types.Miner) (bool, error) {
		bonds += int64(m.Stake)
		return false, nil
	}))
	f.bank.mod[types.ModuleName] = f.bank.mod[types.ModuleName].Add(sdk.NewCoin("udndr", sdkmath.NewInt(bonds)))
	sender, _ := g16Stranger(t, f)
	for i, id := range g18ScenarioJobs {
		_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: id, Fee: uint64(500 + 200*i)})
		require.NoError(t, err)
	}
	g16Arm(t, f, ctx, g16Early)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	retention := uint64(keeper.EffectiveJobExpiryForTest(p))
	// The scenario runs to two expiries past the opening (g18D opens at about 150 000, the pass runs at about
	// 200 000), its miners last active at 11, beyond the compiled vitality windows of three and seven days at
	// the target interval (51 840 and 120 960 blocks). It posts, through the governed juror_freshness_blocks and
	// miner_prune_blocks (keeper/miner_vitality.go::effectiveJurorFreshness and ::effectivePruneWindow), the
	// windows the compiled values had at one second a block, so every miner stays eligible and none is evicted,
	// on both twins alike.
	p.JurorFreshnessBlocks, p.MinerPruneBlocks = g18FreshnessBlocks, g18PruneBlocks
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	if armed {
		g18Arm(t, f, ctx, retention)
	}
	for _, mid := range g8Committee(t, f, ctx, "g18B", ops) {
		_, err := srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[mid], "g18B__"+mid, "", "", ""))
		require.NoError(t, err)
	}
	// g18B is settled by the shipped redundant settlement, which pays its whole committee: Payout, since the
	// semantic settlement of verification_mode 0 is retired (G154). The scenario stays in redundant mode: in
	// optimistic mode without an audit sample the Nash guard refuses every opening
	// (msg_server_open_job.go::OpenJob), g18D's included, and the one primary it pays is drawn on the
	// fixture's wall-clock block time, so the twins would pay different miners.
	require.Zero(t, p.VerificationMode, "premise: the scenario runs in redundant mode")
	_, err = srv.Payout(ctx.WithBlockHeight(12), &types.MsgPayout{Creator: client, JobId: "g18B"})
	require.NoError(t, err)
	jobB, err := f.keeper.Job.Get(ctx, "g18B")
	require.NoError(t, err)
	require.Contains(t, jobB.State, "+paid", "premise: g18B is settled")
	_, _, err = g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, sender, "g18A")
	require.NoError(t, err)
	due := g8Due(t, f, ctx, "g18C")
	require.Less(t, uint64(due)+retention+2, uint64(g18FreshnessBlocks), "premise: every miner stays fresh to the end")
	s6Visits(t, f, ctx, due)
	_, err = srv.OpenJob(ctx.WithBlockHeight(due+int64(retention)/2), &types.MsgOpenJob{Creator: client, JobId: "g18D", Fee: 300})
	require.NoError(t, err)
	var miners []string
	for mid := range ops {
		miners = append(miners, mid)
	}
	sort.Strings(miners)
	return g18Chain{f: f, ctx: ctx, srv: srv, client: client, sender: sender, ops: ops, miners: miners, h: due + int64(retention) + 1}
}

// (8) The shipped paths, on twins: one chain with the deletion armed, one with it off, the same calls on both.
// Past the retention the armed twin has deleted the three finished jobs, through each finishing path, and
// kept the live one; the two twins hold the same coins everywhere and answer every consensus walk the same.
// A leftover appointment of a deleted job is consumed without moving anything or booking anything; every
// later message on a deleted job is refused and moves nothing; the deleted ids are never opened again.
func TestG18_TheShippedPathsDeleteWithoutMovingACoin(t *testing.T) {
	armed, dormant := g18Scenario(t, true), g18Scenario(t, false)
	require.Equal(t, armed.h, dormant.h)
	h := armed.h
	for _, c := range []g18Chain{armed, dormant} {
		for _, id := range g18ScenarioJobs {
			job, err := c.f.keeper.Job.Get(c.ctx, id)
			if err == nil {
				require.False(t, keeper.JobIsLiveForTest(job.State), "premise: %s finished (%s)", id, job.State)
				require.Zero(t, job.DisputeBond, "premise: %s owes no dispute bond", id)
			}
		}
		require.NoError(t, c.f.keeper.EndBlock(c.ctx.WithBlockHeight(h).WithEventManager(sdk.NewEventManager())))
	}
	for _, id := range g18ScenarioJobs {
		require.False(t, g18Stored(t, armed.f, armed.ctx, id), "%s deleted past its retention", id)
		require.True(t, g18Dead(t, armed.f, armed.ctx, id))
		require.Zero(t, g18Commits(t, armed.f, armed.ctx, id), "%s: its commits went with it", id)
		require.True(t, g18Stored(t, dormant.f, dormant.ctx, id), "%s kept on the dormant twin", id)
	}
	require.Positive(t, g18Commits(t, dormant.f, dormant.ctx, "g18B"), "premise: the settled job had commits")
	require.True(t, g18Stored(t, armed.f, armed.ctx, "g18D"), "the live job stays")
	require.Equal(t, fkSnapshot(t, dormant.f), fkSnapshot(t, armed.f), "the deletion moved no coin")
	walk := func(c g18Chain, h int64) string { return g18Walks(t, c.f, c.ctx.WithBlockHeight(h), c.miners) }
	require.Equal(t, walk(dormant, h), walk(armed, h), "every consensus walk answers the same")

	// Leftover appointments of the deleted jobs, which no path should leave: consumed, nothing moved or booked.
	require.NoError(t, armed.f.keeper.PendingJobExpiry.Set(armed.ctx, collections.Join(h+1, "g18A")))
	require.NoError(t, armed.f.keeper.PendingDeclaration.Set(armed.ctx, "g18B"))
	for _, c := range []g18Chain{armed, dormant} {
		require.NoError(t, c.f.keeper.EndBlock(c.ctx.WithBlockHeight(h+1).WithEventManager(sdk.NewEventManager())))
	}
	require.Empty(t, g8Pending(t, armed.f, armed.ctx, "g18A"), "the expiry appointment is consumed, not renewed")
	booked, err := armed.f.keeper.PendingDeclaration.Has(armed.ctx, "g18B")
	require.NoError(t, err)
	require.False(t, booked, "the booked declaration is consumed")
	require.Equal(t, fkSnapshot(t, dormant.f), fkSnapshot(t, armed.f), "consumed without moving a coin")
	require.Equal(t, walk(dormant, h+1), walk(armed, h+1))
	for _, id := range g18ScenarioJobs {
		require.False(t, g18Stored(t, armed.f, armed.ctx, id), "%s is not brought back", id)
	}

	// Every later message on a deleted job is refused and moves nothing. Disputes are opened first, so their
	// refusal is the job's absence and not the dormant window.
	later := armed.ctx.WithBlockHeight(h + 2)
	p, err := armed.f.keeper.Params.Get(later)
	require.NoError(t, err)
	// Mode 0 too, where the redundant settlement handlers (Payout, FinalizeJob) get past their refusal on the
	// mode. VerifySemantic, retired since G154, refuses every job before reading it (asserted below).
	p.DisputeWindow, p.AuditResolveTimeout, p.VerificationMode = 10, 120, 0
	keeper.RequireValidButForTheMode(t, p, "premise: a value the chain accepts")
	require.NoError(t, armed.f.keeper.Params.Set(later, p))
	before := fkSnapshot(t, armed.f)
	for _, id := range g18ScenarioJobs {
		for name, call := range map[string]func() error{
			"SettleSemantic": func() error {
				_, err := armed.srv.SettleSemantic(later, &types.MsgSettleSemantic{Creator: armed.client, JobId: id})
				return err
			},
			"SettlePay": func() error {
				_, err := armed.srv.SettlePay(later, &types.MsgSettlePay{Creator: armed.client, JobId: id, Amount: 500})
				return err
			},
			"FinalizeJob": func() error {
				_, err := armed.srv.FinalizeJob(later, &types.MsgFinalizeJob{Creator: armed.client, JobId: id})
				return err
			},
			"DisputeVerdict": func() error {
				_, err := armed.srv.DisputeVerdict(later, &types.MsgDisputeVerdict{Creator: armed.client, JobId: id})
				return err
			},
			"AdjudicateDispute": func() error {
				_, err := armed.srv.AdjudicateDispute(later, &types.MsgAdjudicateDispute{Creator: armed.client, JobId: id})
				return err
			},
		} {
			require.ErrorIs(t, call(), sdkerrors.ErrKeyNotFound, "%s on the deleted %s", name, id)
		}
		_, err := armed.srv.VerifySemantic(later, &types.MsgVerifySemantic{Creator: armed.client, JobId: id})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "VerifySemantic on the deleted %s", id)
		require.ErrorContains(t, err, "verify-semantic is retired", "VerifySemantic on the deleted %s", id)
		// Payout derives the committee before it looks the job up (msg_server_payout.go::Payout), and the
		// derivation refuses on the pool freeze height the deletion removed (committee.go): refused too, with the
		// logic error of a job that has no anchor.
		_, err = armed.srv.Payout(later, &types.MsgPayout{Creator: armed.client, JobId: id})
		require.ErrorIs(t, err, sdkerrors.ErrLogic, "Payout on the deleted %s", id)
		require.ErrorContains(t, err, "pool freeze height missing", "Payout on the deleted %s", id)
		_, err = armed.srv.DeclareUnserved(later, &types.MsgDeclareUnserved{Creator: armed.sender, JobId: id})
		require.ErrorContains(t, err, g16Absent, "DeclareUnserved on the deleted %s", id)
		for _, mid := range armed.miners {
			_, err := armed.srv.CreateCommit(later, g8Vec(armed.ops[mid], id+"__"+mid, "", "", ""))
			require.Error(t, err, "a commit on the deleted %s", id)
		}
		_, err = armed.srv.OpenJob(later, &types.MsgOpenJob{Creator: armed.client, JobId: id, Fee: 500})
		require.ErrorContains(t, err, "was deleted after it finished")
		require.False(t, g18Stored(t, armed.f, armed.ctx, id))
	}
	require.Equal(t, before, fkSnapshot(t, armed.f), "no message moved a coin")
}

// (9) An export carries the dates, as ages, and the deleted ids; the queue is rebuilt by the import. At the
// export height the import restores every date exactly, and the imported chain then behaves as the source:
// the same later passes leave the same state. At a later height the dates move with it. An import that
// would let the pass act on a state the chain never had is refused.
func TestG18_GenesisCarriesTheFinishHeightsAndTheDeletedIds(t *testing.T) {
	f := initFixture(t)
	g18Arm(t, f, f.ctx, g18Ret)
	g18Finish(t, f, "g0", 5, 10, "open+settled")
	for i := 0; i < keeper.PruneMaxKeysPerBlockForTest+100; i++ {
		key := fmt.Sprintf("g0__m%05d", i)
		require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key, ResultCommit: testEmbeddingHash, AnswerHash: fixtureAnswerHash(key)}))
	}
	g18Finish(t, f, "g1", 5, 40, "open+expired+refunded")
	g18Finish(t, f, "g2", 5, 60, "open+paid+optimistic")
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 5), "g3", types.Job{JobId: "g3", State: "open", Fee: 500}))
	r, _ := g18Prune(t, f, 10+g18Ret+1)
	require.NoError(t, r.Err)
	require.Equal(t, 1, r.Deleted)
	require.True(t, g18Dead(t, f, f.ctx, "g0"), "premise: a deleted id whose last commits are left")

	const exportH = 150
	exported, err := f.keeper.ExportGenesis(g18At(f.ctx, exportH))
	require.NoError(t, err)
	require.ElementsMatch(t, []types.Uint64Entry{{Key: "g0", Value: 140}, {Key: "g1", Value: 110}, {Key: "g2", Value: 90}},
		exported.JobFinishedElapsed, "exported as ages")
	require.Equal(t, []string{"g0"}, exported.JobTombstone)
	cdc := moduletestutil.MakeTestEncodingConfig(module.AppModule{}).Codec
	bz, err := cdc.MarshalJSON(exported)
	require.NoError(t, err)
	var imported types.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(bz, &imported))
	keeper.RequireValidButForTheMode(t, imported)

	for importH, want := range map[int64]map[string]int64{
		exportH: {"g0": 10, "g1": 40, "g2": 60},
		5000:    {"g0": 4860, "g1": 4890, "g2": 4910},
	} {
		g := initFixture(t)
		require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g18At(g.ctx, importH), imported))
		require.Equal(t, want, g18Dates(t, g, g.ctx), "imported at %d", importH)
		require.True(t, g18Dead(t, g, g.ctx, "g0"))
		require.Equal(t, 100, g18Commits(t, g, g.ctx, "g0"))
		if importH != exportH {
			continue
		}
		// The same passes on the source and on the chain imported at the export height leave the same state.
		for _, h := range []int64{exportH + 1, 60 + g18Ret + 1} {
			for _, c := range []*fixture{f, g} {
				r, _ := g18Prune(t, c, h)
				require.NoError(t, r.Err)
			}
		}
		end := int64(60 + g18Ret + 2)
		a, err := f.keeper.ExportGenesis(g18At(f.ctx, end))
		require.NoError(t, err)
		b, err := g.keeper.ExportGenesis(g18At(g.ctx, end))
		require.NoError(t, err)
		require.Equal(t, a, b, "the imported chain behaves as the source")
		require.Empty(t, b.JobFinishedElapsed, "premise: every finished job went")
		require.Len(t, b.JobMap, 1)
		require.ElementsMatch(t, []string{"g0", "g1", "g2"}, b.JobTombstone)
	}

	for name, tc := range map[string]struct {
		edit func(gs *types.GenesisState)
		want string
	}{
		"a deleted id that names a stored job": {func(gs *types.GenesisState) {
			gs.JobTombstone = append(gs.JobTombstone, "g1")
		}, `job_tombstone entry "g1" names a job that is still stored`},
		"a date on a live job": {func(gs *types.GenesisState) {
			gs.JobFinishedElapsed = append(gs.JobFinishedElapsed, types.Uint64Entry{Key: "g3", Value: 1})
		}, `job_finished_elapsed entry "g3" names a job that is not finished`},
		"a date on an id neither stored nor deleted": {func(gs *types.GenesisState) {
			gs.JobFinishedElapsed = append(gs.JobFinishedElapsed, types.Uint64Entry{Key: "ghost", Value: 1})
		}, `job_finished_elapsed entry "ghost" names no job and no deleted id`},
		"the same date twice": {func(gs *types.GenesisState) {
			gs.JobFinishedElapsed = append(gs.JobFinishedElapsed, types.Uint64Entry{Key: "g1", Value: 5})
		}, `job_finished_elapsed entry "g1" appears twice`},
	} {
		t.Run(name, func(t *testing.T) {
			var gs types.GenesisState
			require.NoError(t, cdc.UnmarshalJSON(bz, &gs))
			tc.edit(&gs)
			h := initFixture(t)
			require.ErrorContains(t, h.keeper.InitGenesis(g18At(h.ctx, 5000), gs), tc.want)
		})
	}
}

// (10) An upgraded state carries no date: the jobs that finished under the old binary, and the jobs an old
// export wrote finished, are never deleted, however far the chain runs. A job of that state that is disputed
// and resolved again is dated by that write, and only it is deleted past its retention.
func TestG18_AStateWithoutFinishHeightsDeletesNothing(t *testing.T) {
	f := initFixture(t)
	olds := []string{"open+paid+optimistic", "open+expired+refunded", "open+settled",
		"open+paid+optimistic+disputed+resolved+vindicated+quorum"}
	whole := map[string][]string{}
	for i, state := range olds {
		id := fmt.Sprintf("old%d", i)
		g18Finish(t, f, id, 10, 20, state)
		g18Settled(t, f, f.ctx, id)
		whole[id] = g18Present(t, f, f.ctx, id)
		require.Len(t, whole[id], 9, "premise: every settlement store holds %s", id)
	}
	// The old binary had no index: its collections are empty after the upgrade.
	require.NoError(t, f.keeper.JobFinished.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.JobFinishHeight.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 30), "imported", types.Job{JobId: "imported", State: "open+settled"}))
	g18Arm(t, f, f.ctx, g18Ret)
	for _, h := range []int64{200, 10_000, 1_000_000} {
		c := g18At(f.ctx, h)
		require.NoError(t, f.keeper.EndBlock(c))
		require.Empty(t, g18DeletedEvents(c), "height %d", h)
	}
	for i := range olds {
		id := fmt.Sprintf("old%d", i)
		require.True(t, g18Stored(t, f, f.ctx, id))
		require.Equal(t, g18Without(whole[id], "declaration"), g18Present(t, f, f.ctx, id), "%s kept", id)
	}
	require.True(t, g18Stored(t, f, f.ctx, "imported"))
	require.Empty(t, g18Dates(t, f, f.ctx))

	const disputed, resolved = 2_000_000, 2_000_010
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, disputed), "old0", types.Job{JobId: "old0", State: "open+paid+optimistic+disputed", Fee: 500}))
	require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, resolved), "old0", types.Job{JobId: "old0", State: "open+paid+optimistic+disputed+resolved", Fee: 500}))
	require.Equal(t, map[string]int64{"old0": resolved}, g18Dates(t, f, f.ctx))
	c := g18At(f.ctx, resolved+g18Ret+1)
	require.NoError(t, f.keeper.EndBlock(c))
	require.Len(t, g18DeletedEvents(c), 1)
	require.False(t, g18Stored(t, f, f.ctx, "old0"))
	for _, id := range []string{"old1", "old2", "old3", "imported"} {
		require.True(t, g18Stored(t, f, f.ctx, id))
	}
}

// (11) On random states, the deletion changes no consensus walk, no coin and no conviction: jobs in every
// state, committees, commits, freeze heights, bonds, every obligation scattered over live and finished jobs,
// convictions and dues. The pass deletes exactly the finished jobs the rule names (paid or returned, no dispute
// bond still recorded, no obligation) and keeps the others whole; every obligation still names a stored job; the walks (the exit
// guard of each miner, the freeze floors, the open fees, the held summary), the ledger and the convictions are
// the same before and after. The counts are printed, and each case that makes the comparison worth something
// must occur.
func TestG18_DeletionChangesNoWalkNoCoinAndNoConviction(t *testing.T) {
	deleted, keptHeld, keptEscrow, keptBond, live, opens, floors, fees := 0, 0, 0, 0, 0, 0, 0, 0
	for seed := int64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := initFixture(t)
		at(f, 60, 1_000_000)
		var miners []string
		for s := 0; s < 4; s++ {
			m, _ := stakeMiner(t, f, byte(s*40+1), 1000)
			miners = append(miners, m.MinerId)
		}
		g18Arm(t, f, f.ctx, g18Ret)
		pick := func() string { return miners[r.Intn(len(miners))] }
		want, held := map[string]bool{}, map[string]bool{}
		var ids []string
		n := 10 + r.Intn(50)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("j%03d", i)
			ids = append(ids, id)
			job := types.Job{JobId: id, MinerId: pick(), State: "open", Fee: uint64(1 + r.Intn(1000))}
			if r.Intn(3) == 0 {
				job.DisputeBond = uint64(1 + r.Intn(100))
			}
			require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, 10), id, job))
			committee := []string{pick(), pick()}
			require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, strings.Join(committee, ",")))
			require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, uint64(1+r.Intn(50))))
			for _, m := range append(committee, job.MinerId) {
				if r.Intn(2) == 0 {
					require.NoError(t, f.keeper.Commit.Set(f.ctx, id+"__"+m, types.Commit{JobId: id + "__" + m, ResultCommit: "r"}))
				}
			}
			finished := r.Intn(4) != 0
			if finished {
				for job.State = randomState(r); keeper.JobIsLiveForTest(job.State); job.State = randomState(r) {
				}
				require.NoError(t, f.keeper.Job.Set(g18At(f.ctx, int64(20+r.Intn(200))), id, job))
			} else {
				live++
			}
			if r.Intn(3) == 0 {
				ob := g18Obligations[r.Intn(len(g18Obligations))]
				require.NoError(t, ob.set(f.keeper, f.ctx, id))
				held[id] = true
			}
			settled := strings.Contains(job.State, "paid") || strings.Contains(job.State, "settled") ||
				strings.Contains(job.State, "refunded")
			bonded := job.DisputeBond > 0 // a bond still recorded on the job
			switch {
			case finished && !held[id] && !bonded && settled:
				want[id] = true
			case finished && !held[id] && !settled:
				keptEscrow++
			case finished && !held[id]:
				keptBond++
			case finished:
				keptHeld++
			}
			if r.Intn(4) == 0 {
				require.NoError(t, f.keeper.WelcomeRevoked.Set(f.ctx, collections.Join(pick(), id)))
			}
		}
		require.NoError(t, f.keeper.UnwoundHonestDue.Set(f.ctx, miners[0], 42))
		h := int64(20 + 200 + g18Ret + 1)
		ctx := g18At(f.ctx, h)
		proofs := func() string {
			var b strings.Builder
			require.NoError(t, f.keeper.WelcomeRevoked.Walk(ctx, nil, func(k collections.Pair[string, string]) (bool, error) {
				fmt.Fprintf(&b, "%s/%s ", k.K1(), k.K2())
				return false, nil
			}))
			require.NoError(t, f.keeper.UnwoundHonestDue.Walk(ctx, nil, func(m string, v uint64) (bool, error) {
				fmt.Fprintf(&b, "due %s %d ", m, v)
				return false, nil
			}))
			return b.String()
		}
		commits := map[string]int{}
		for _, id := range ids {
			commits[id] = g18Commits(t, f, ctx, id)
		}
		walksBefore, ledgerBefore, proofsBefore := g18Walks(t, f, ctx, miners), g18Coins(t, f, ctx), proofs()
		opens += strings.Count(walksBefore, " true;")
		if !strings.Contains(walksBefore, "floor map[];") {
			floors++
		}
		if !strings.Contains(walksBefore, "fees map[];") {
			fees++
		}

		rep := f.keeper.PruneFinishedJobsForTest(ctx, h)
		require.NoError(t, rep.Err)
		got := map[string]bool{}
		for _, id := range ids {
			if !g18Stored(t, f, ctx, id) {
				got[id] = true
				require.Zero(t, g18Commits(t, f, ctx, id), "seed %d: %s left commits", seed, id)
			} else {
				require.Equal(t, commits[id], g18Commits(t, f, ctx, id), "seed %d: %s kept whole", seed, id)
			}
		}
		require.Equal(t, want, got, "seed %d: the pass deletes exactly the finished jobs the rule names", seed)
		for id := range held {
			require.True(t, g18Stored(t, f, ctx, id), "seed %d: %s carries an obligation", seed, id)
		}
		require.Equal(t, walksBefore, g18Walks(t, f, ctx, miners), "seed %d: a walk changed", seed)
		require.Equal(t, ledgerBefore, g18Coins(t, f, ctx), "seed %d: a coin or a liability moved", seed)
		require.Equal(t, proofsBefore, proofs(), "seed %d: a conviction or a due changed", seed)
		deleted += len(got)
	}
	t.Logf("random states: %d deleted, %d kept for an obligation, %d kept for an escrow its state leaves open, %d kept for a dispute bond, %d live; walks: %d miners held by the exit guard, %d states with a freeze floor, %d with an open fee",
		deleted, keptHeld, keptEscrow, keptBond, live, opens, floors, fees)
	for name, n := range map[string]int{"deleted": deleted, "kept for an obligation": keptHeld,
		"kept for its escrow": keptEscrow, "kept for its bond": keptBond, "live": live, "miner held": opens,
		"freeze floor": floors, "open fee": fees} {
		require.Positive(t, n, "the random states never produced a case %q: the comparison would prove nothing on it", name)
	}
}

// (12) The cost of the pass, measured: a full block of deletions (PruneMaxPerBlock jobs of 20 commits, every
// settlement store present), the worst block of reads (PruneScanMaxPerBlock jobs kept by the last clause, with
// an audit lottery of PruneAuditScanMax entries), the commit bound (one job of more commits than
// PruneMaxKeysPerBlock), an armed pass with nothing due and the dormant pass.
func TestG18_PruneGasAndTime(t *testing.T) {
	type cost struct {
		r      keeper.PruneReportForTest
		gas    uint64
		el     time.Duration
		params uint64 // the gas of one read of the parameters on the same state
	}
	measure := func(retention uint64, build func(f *fixture)) cost {
		f := initFixture(t)
		g18Arm(t, f, f.ctx, g18Ret)
		build(f)
		if retention != g18Ret {
			p, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			p.JobRetentionBlocks = retention
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
		}
		h := int64(5000)
		pc := g18At(f.ctx, h).WithGasMeter(storetypes.NewInfiniteGasMeter())
		_, err := f.keeper.Params.Get(pc)
		require.NoError(t, err)
		c := g18At(f.ctx, h).WithGasMeter(storetypes.NewInfiniteGasMeter())
		start := time.Now()
		r := f.keeper.PruneFinishedJobsForTest(c, h)
		el := time.Since(start)
		require.NoError(t, r.Err)
		return cost{r, c.GasMeter().GasConsumed(), el, pc.GasMeter().GasConsumed()}
	}
	full := measure(g18Ret, func(f *fixture) {
		for i := 0; i < keeper.PruneMaxPerBlockForTest; i++ {
			id := fmt.Sprintf("p%03d", i)
			g18Finish(t, f, id, 10, 20, "open+settled")
			g18Settled(t, f, f.ctx, id)
			for m := 0; m < 16; m++ {
				key := fmt.Sprintf("%s__x%02d", id, m)
				require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
			}
		}
	})
	require.Equal(t, keeper.PruneReportForTest{Deleted: keeper.PruneMaxPerBlockForTest, Keys: 20 * keeper.PruneMaxPerBlockForTest}, full.r)
	worst := measure(g18Ret, func(f *fixture) {
		for i := 0; i < keeper.PruneScanMaxPerBlockForTest; i++ {
			id := fmt.Sprintf("w%03d", i)
			g18Finish(t, f, id, 10, 20, "open+settled")
			require.NoError(t, f.keeper.Beacon.Set(f.ctx, id, types.Beacon{JobId: id})) // the last clause read
		}
		for i := 0; i < keeper.PruneAuditScanMaxForTest; i++ {
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(int64(9000+i), fmt.Sprintf("a%04d", i))))
		}
	})
	require.Equal(t, keeper.PruneReportForTest{Kept: keeper.PruneScanMaxPerBlockForTest}, worst.r)
	keys := measure(g18Ret, func(f *fixture) {
		g18Finish(t, f, "big", 10, 20, "open+settled")
		for i := 0; i < keeper.PruneMaxKeysPerBlockForTest+500; i++ {
			key := fmt.Sprintf("big__m%05d", i)
			require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key}))
		}
	})
	require.Equal(t, keeper.PruneReportForTest{Deleted: 1, Keys: keeper.PruneMaxKeysPerBlockForTest}, keys.r)
	idle := measure(g18Ret, func(f *fixture) { g18Finish(t, f, "late", 10, 4990, "open+settled") })
	require.Equal(t, keeper.PruneReportForTest{}, idle.r)
	off := measure(0, func(f *fixture) { g18Finish(t, f, "old", 10, 20, "open+settled") })
	require.Equal(t, keeper.PruneReportForTest{}, off.r)
	t.Logf("prune gas and time: full block %d gas %v; worst reads %d gas %v; commit bound %d gas %v; nothing due %d gas %v; dormant %d gas %v",
		full.gas, full.el, worst.gas, worst.el, keys.gas, keys.el, idle.gas, idle.el, off.gas, off.el)

	// The dormant pass reads the parameters and nothing else; armed with nothing due, it adds only the walk
	// that finds the queue empty below the cutoff.
	require.Equal(t, off.params, off.gas, "dormant: one read of the parameters")
	require.Less(t, idle.gas, idle.params+100, "nothing due: the parameters and an empty walk")
	// The loaded blocks stay within half again of their cost when the pass was written (full block 5.64 M,
	// worst reads 11.23 M, commit bound 2.32 M gas, under the SDK's KVGasConfig), so a change that makes the
	// pass read or write markedly more per entry or per key shows here. The time is printed, not bounded: it
	// depends on the machine and its load.
	require.Less(t, full.gas, uint64(8_500_000), "a full block of deletions")
	require.Less(t, worst.gas, uint64(17_000_000), "the worst block of reads")
	require.Less(t, keys.gas, uint64(3_500_000), "the commit bound")
}

// (G16) recordAnswerAnchor never overwrites an anchor it failed to read: the read error is returned and the
// stored anchor stays; an absent anchor is not written either while the store cannot say it is absent. The
// twin, readable: an absent anchor is written, a present one is kept.
func TestG16_TheAnswerAnchorIsNeverOverwrittenWhenItCannotBeRead(t *testing.T) {
	f, fault := g18ReadFaultFixture(t)
	require.NoError(t, f.keeper.JobAnswerAnchor.Set(f.ctx, "g16r", 40))
	fault.prefixes = [][]byte{f.keeper.JobAnswerAnchor.GetPrefix()}
	require.ErrorIs(t, f.keeper.RecordAnswerAnchorForTest(f.ctx, "g16r", 49), errG18Read)
	require.ErrorIs(t, f.keeper.RecordAnswerAnchorForTest(f.ctx, "g16n", 49), errG18Read)
	fault.prefixes = nil
	anchor, err := f.keeper.JobAnswerAnchor.Get(f.ctx, "g16r")
	require.NoError(t, err)
	require.Equal(t, uint64(40), anchor, "the stored anchor is not overwritten")
	has, err := f.keeper.JobAnswerAnchor.Has(f.ctx, "g16n")
	require.NoError(t, err)
	require.False(t, has, "nothing written while the read fails")

	require.NoError(t, f.keeper.RecordAnswerAnchorForTest(f.ctx, "g16n", 49))
	require.NoError(t, f.keeper.RecordAnswerAnchorForTest(f.ctx, "g16r", 55))
	for id, want := range map[string]uint64{"g16n": 49, "g16r": 40} {
		got, err := f.keeper.JobAnswerAnchor.Get(f.ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, got, id)
	}
}
