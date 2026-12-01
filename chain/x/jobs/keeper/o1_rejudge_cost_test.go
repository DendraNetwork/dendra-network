package keeper_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The cost of the rejudge in one block when the only judge is revoked (observation O1 of the consensus review of
// the g8 registry), and the equivalence of the two ways of computing it.
//
// The worst block: the judge every audit in flight is frozen on is revoked, and a judge in force exists. At the
// deadline, `closeRevokedJudgeAudits` takes up to `auditMaxPerBlock` (200) entries of each deadline queue and
// draws a jury of the judge in force for each one; during a seed outage the lottery's bound
// (`unwindSeedOutage`) asks the same question of up to 200 lottery entries. Each question is a jury pool, and a
// pool is a walk over every registered miner. The benches count the walks and the miners they visit through a
// store that counts its iterators, and time the pass; the world has 6 miners per job (the primary and a sealed
// jury of five) and five spare judges that serve the judge in force.
//
// The digest of a pass is every write it makes to the store, in order, every event it emits, and the money of
// every job's parties afterwards: two implementations of the pass are equivalent on a world when their digests
// are equal. It is printed, so the digest of one tree can be compared with the digest of another.

// o1Counter counts the walks over the Miner map, the miners they visit, and digests the writes.
type o1Counter struct {
	walks, visits int
	writes        int
	h             []byte
}

func (c *o1Counter) write(op string, key, value []byte) {
	sum := sha256.New()
	sum.Write(c.h)
	sum.Write([]byte(op))
	sum.Write([]byte(strconv.Itoa(len(key))))
	sum.Write(key)
	sum.Write([]byte(strconv.Itoa(len(value))))
	sum.Write(value)
	c.h = sum.Sum(nil)
	c.writes++
}

type o1MultiStore struct {
	storetypes.MultiStore
	c *o1Counter
}

func (m o1MultiStore) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return o1Store{m.MultiStore.GetKVStore(key), m.c}
}

type o1Store struct {
	storetypes.KVStore
	c *o1Counter
}

var o1MinerPrefix = types.MinerKey.Bytes()

func (s o1Store) Iterator(start, end []byte) storetypes.Iterator {
	it := s.KVStore.Iterator(start, end)
	if bytes.Equal(start, o1MinerPrefix) {
		s.c.walks++
		return &o1Iterator{it, s.c}
	}
	return it
}

func (s o1Store) Set(key, value []byte) { s.c.write("set", key, value); s.KVStore.Set(key, value) }
func (s o1Store) Delete(key []byte)     { s.c.write("del", key, nil); s.KVStore.Delete(key) }

type o1Iterator struct {
	storetypes.Iterator
	c *o1Counter
}

func (it *o1Iterator) Next() { it.c.visits++; it.Iterator.Next() }

// o1Measure is one run of a pass on a discarded branch of ctx: its walks, the miners visited, the time, and its digest.
type o1Measure struct {
	walks, visits, writes int
	elapsed               time.Duration
	digest                string
}

func o1Run(t *testing.T, f *fixture, ctx sdk.Context, jobs []string, pass func(sdk.Context) error) o1Measure {
	t.Helper()
	branch, _ := ctx.CacheContext()
	c := &o1Counter{}
	counted := branch.WithMultiStore(o1MultiStore{branch.MultiStore(), c}).WithEventManager(sdk.NewEventManager())
	start := time.Now()
	require.NoError(t, pass(counted))
	elapsed := time.Since(start)
	sum := sha256.New()
	sum.Write(c.h)
	for _, e := range counted.EventManager().Events() {
		sum.Write([]byte(e.Type))
		for _, a := range e.Attributes {
			sum.Write([]byte(a.Key + "=" + a.Value + ";"))
		}
	}
	saved := f.ctx
	f.ctx = branch
	for _, id := range jobs {
		m := jrRead(t, f, id)
		sum.Write([]byte(fmt.Sprintf("%s:%d:%d:%d;", id, m.stake, m.payee, m.client)))
	}
	f.ctx = saved
	return o1Measure{walks: c.walks, visits: c.visits, writes: c.writes, elapsed: elapsed, digest: hex.EncodeToString(sum.Sum(nil))}
}

// o1Rejudges is the world of the rejudge pass: 2*perQueue sealed audits on the judge omJudge, due at 16, the
// first half on the audit deadline queue and the second half on the appeal deadline queue, the judge revoked
// at 14, the judge in force rjJudge2 served by `spares` declared judges. With `shared`, the spares are also the
// revoked jury of every audit, so a missed draw billed by one rejudge would change the pool of the next. With
// `stranded`, the decentralised seed is required and absent and every retention is past audit_unwind_blocks, so
// each rejudge waits and its bound undoes the trade (unwindStrandedRejudge).
func o1Rejudges(t *testing.T, perQueue, spares int, shared, stranded bool) (*fixture, []string) {
	t.Helper()
	f := initFixture(t)
	jobs := make([]string, 0, 2*perQueue)
	for i := 0; i < 2*perQueue; i++ {
		id := fmt.Sprintf("o1-%04d", i)
		s5Sealed(t, f, id, 5)
		jrArm(t, f, id, true, false)
		if i >= perQueue {
			require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(16), id)))
			require.NoError(t, f.keeper.PendingAppealResolve.Set(f.ctx, collections.Join(int64(16), id)))
		}
		jobs = append(jobs, id)
	}
	rjJudge(f, rjJudge2, 5)
	sp, _ := rjSpares(t, f, "o1", spares, nil, rjJudge2)
	if shared {
		for _, id := range jobs {
			require.NoError(t, f.keeper.AnchorCommitteeForTest(s5At(f, 2), id, strings.Join(sp, ",")))
		}
	}
	if stranded {
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		p.CommitteeSeedSource, p.AuditUnwindBlocks = 1, 10
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	}
	jrRevoke(f, 14)
	return f, jobs
}

// o1Outage is the world of the seed outage: n paid optimistic jobs, each with a lottery entry due at 40, the
// decentralised seed required and absent, the judge in force rjJudge2 served by `spares` declared judges. Every
// job is on the judge omJudge, revoked at 14, unless `mixed`: then every odd job is on rjJudge2, with the spares
// anchored as its jury at 2 and silent, and the retentions are past audit_unwind_blocks. The odd jobs are then
// unwound by the bound (unwindStrandedRetention), which bills the spares a missed draw each; at the cap of three
// they leave the pool of rjJudge2, and the even jobs after that point find no jury of the judge in force.
func o1Outage(t *testing.T, n, spares int, mixed bool) (*fixture, []string) {
	t.Helper()
	f := initFixture(t)
	jobs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("o1o-%04d", i)
		a59Audit(t, f, id, 5, 999999)
		jrArm(t, f, id, true, false)
		require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(999999), id)))
		require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, id))
		job, err := f.keeper.Job.Get(f.ctx, id)
		require.NoError(t, err)
		job.State = "open+paid+optimistic"
		if mixed && i%2 == 1 {
			job.JudgeModelId = rjJudge2
		}
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(int64(40), id)))
		jobs = append(jobs, id)
	}
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.CommitteeSeedSource = 1
	if mixed {
		p.AuditUnwindBlocks = 10
	}
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	rjJudge(f, rjJudge2, 5)
	sp, _ := rjSpares(t, f, "o1o", spares, nil, rjJudge2)
	if mixed {
		for i, id := range jobs {
			if i%2 == 1 {
				require.NoError(t, f.keeper.AnchorCommitteeForTest(s5At(f, 2), id, strings.Join(sp, ",")))
			}
		}
	}
	jrRevoke(f, 14)
	return f, jobs
}

// o1Report writes a measure to the file DENDRA_O1_REPORT names, when it is set, and to the test log.
func o1Report(t *testing.T, line string) {
	t.Helper()
	t.Log(line)
	if path := os.Getenv("DENDRA_O1_REPORT"); path != "" {
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		defer fh.Close()
		_, err = fh.WriteString(line + "\n")
		require.NoError(t, err)
	}
}

func o1Miners(t *testing.T, f *fixture) int {
	t.Helper()
	n := 0
	require.NoError(t, f.keeper.Miner.Walk(f.ctx, nil, func(string, types.Miner) (bool, error) { n++; return false, nil }))
	return n
}

// The rejudge pass of the worst block: what it costs, the bound on its walks, and that two runs on two equal
// worlds write the same.
//
// With 5 spares every audit seats a jury of the judge in force (rejudgeSeated); with 3, fewer than the floor,
// every audit closes as never audited (rejudgeImpossible), the path that moves money; stranded, every audit waits
// for a seed and is undone at its bound (rejudgeWaiting). Every audit of the pass has the same pool anchor and the
// same judge in force, so the pass walks the miners once: the pool of a judge in force is the same for all of them
// within the block (audit_judge_revoked.go::closeRevokedJudgeAudits says why nothing the pass writes changes it).
func TestO1_RejudgeCostWhenTheOnlyJudgeIsRevoked(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		perQueue, spares        int
		shared, stranded        bool
		seated, closed, unwound bool
	}{
		{"200 per queue, seated", 200, 5, false, false, true, false, false},
		{"200 per queue, below the floor", 200, 3, false, false, false, true, false},
		{"200 per queue, the spares sat on the revoked juries", 200, 5, true, false, true, false, false},
		{"200 per queue, no seed, at the bound", 200, 5, false, true, false, false, true},
		{"3 per queue, seated", 3, 5, false, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var digests []string
			for run := 0; run < 2; run++ {
				f, jobs := o1Rejudges(t, tc.perQueue, tc.spares, tc.shared, tc.stranded)
				miners := o1Miners(t, f)
				ctx := s5At(f, 16)
				m := o1Run(t, f, ctx, jobs, func(c sdk.Context) error { return f.keeper.CloseRevokedJudgeAuditsForTest(c, 16) })
				// The outcome the pass must reach, read on its own branch.
				branch, _ := ctx.CacheContext()
				require.NoError(t, f.keeper.CloseRevokedJudgeAuditsForTest(branch, 16))
				saved := f.ctx
				f.ctx = branch
				for _, id := range jobs {
					job := rjJob(t, f, id)
					require.Equal(t, tc.seated, job.JudgeModelId == rjJudge2, "%s: frozen on the judge in force", id)
					require.Equal(t, tc.closed, strings.Contains(job.State, "+resolved+judgerevoked"), "%s: %s", id, job.State)
					require.Equal(t, tc.unwound, strings.Contains(job.State, "+resolved+unwound"), "%s: %s", id, job.State)
				}
				f.ctx = saved
				o1Report(t, fmt.Sprintf("O1 rejudge | %s | run %d | jobs=%d miners=%d | miner_walks=%d miners_visited=%d writes=%d | %s | digest=%s",
					tc.name, run, len(jobs), miners, m.walks, m.visits, m.writes, m.elapsed.Round(time.Millisecond), m.digest))
				require.Equal(t, 1, m.walks, "one walk of the miners for the whole pass")
				digests = append(digests, m.digest)
			}
			require.Equal(t, digests[0], digests[1], "two equal worlds, the same writes, events and money")
		})
	}
}

// The lottery's bound during a seed outage, on the same judge revoked: what one block of due entries costs, and
// the bound on its walks. Mixed, the bound settles jobs that bill the spares between two questions on the pool of
// the judge in force: the memo is dropped after each settled job, as the lottery drops it after an unwind
// (audit_committee.go::juryPools.forget), so the pool after the cap is walked again and the later even jobs close
// as never audited; one walk more per settled job is the bound.
func TestO1_SeedOutageCostWhenTheOnlyJudgeIsRevoked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		n     int
		mixed bool
	}{
		{"200 due", 200, false},
		{"200 due, mixed with jobs of the judge in force at the bound", 200, true},
		{"3 due", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var digests []string
			for run := 0; run < 2; run++ {
				f, jobs := o1Outage(t, tc.n, 5, tc.mixed)
				miners := o1Miners(t, f)
				ctx := s5At(f, 40)
				seed := f.keeper.EndBlockSeedForTest(ctx, 40)
				m := o1Run(t, f, ctx, jobs, func(c sdk.Context) error { return f.keeper.RunOptimisticAuditForTest(c, 40, seed) })
				branch, _ := ctx.CacheContext()
				require.NoError(t, f.keeper.RunOptimisticAuditForTest(branch, 40, seed))
				deferred, unwound, closed := 0, 0, 0
				saved := f.ctx
				f.ctx = branch
				for _, id := range jobs {
					if ok, err := f.keeper.PendingAudit.Has(branch, collections.Join(int64(40)+keeper.AuditDeferStrideForTest, id)); err == nil && ok {
						deferred++
					}
					st := rjJob(t, f, id).State
					if strings.Contains(st, "+resolved+unwound") {
						unwound++
					}
					if strings.Contains(st, "+resolved+judgerevoked") {
						closed++
					}
				}
				f.ctx = saved
				settled := unwound + closed
				if tc.mixed {
					require.Positive(t, closed, "premise: after the cap, the even jobs find no jury of the judge in force")
					require.Positive(t, unwound-tc.n/2, "premise: before the cap, the even jobs are undone as by a jury of it")
					require.Equal(t, tc.n, settled, "premise: every job is past its bound and settled")
				} else {
					require.Equal(t, len(jobs), deferred, "premise: no seed, every due entry is deferred")
				}
				o1Report(t, fmt.Sprintf("O1 outage  | %s | run %d | jobs=%d miners=%d | miner_walks=%d miners_visited=%d writes=%d | unwound=%d closed=%d | %s | digest=%s",
					tc.name, run, len(jobs), miners, m.walks, m.visits, m.writes, unwound, closed, m.elapsed.Round(time.Millisecond), m.digest))
				require.LessOrEqual(t, m.walks, 1+settled, "one walk, and one more after each settled job at most")
				digests = append(digests, m.digest)
			}
			require.Equal(t, digests[0], digests[1], "two equal worlds, the same writes, events and money")
		})
	}
}

// o1KeysEmbed2 is the second embedder of the world with several pool keys.
const o1KeysEmbed2 = "embed-two"

// o1Keys is a world whose jobs do not share one pool key (from the consensus review of this memo): three classes of n jobs in one block, a (anchor 1000,
// embedder omEmbed), b (anchor 999, omEmbed) and c (anchor 1000, o1KeysEmbed2). The spares that serve the judge in
// force are 3 registered at 0 and 5 registered at 1000 serving omEmbed, and 5 registered at 0 serving
// o1KeysEmbed2. The pools are then a = 8, b = 3 (below the floor: the 5 late spares are not in the pool of anchor
// 999) and c = 5. In the outage, a is too young for the bound (deferred, nothing settled), b closes as never
// audited and c is undone. A memo whose key drops the anchor or the embedder hands a's pool to b or to c, which
// changes their outcome; every class comes after a in the walk order of the queues.
func o1Keys(t *testing.T, n int, outage bool) (*fixture, []string, []string, []string) {
	t.Helper()
	f := initFixture(t)
	var jobs []string
	for _, cls := range []string{"a", "b", "c"} {
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("o1k-%s-%02d", cls, i)
			if outage {
				a59Audit(t, f, id, 5, 999999)
				jrArm(t, f, id, true, false)
				require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(999999), id)))
				require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, id))
			} else {
				s5Sealed(t, f, id, 5)
				jrArm(t, f, id, true, false)
			}
			job, err := f.keeper.Job.Get(f.ctx, id)
			require.NoError(t, err)
			if outage {
				job.State = "open+paid+optimistic"
				require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(int64(40), id)))
				if cls == "a" {
					require.NoError(t, f.keeper.HeldSince.Set(f.ctx, id, 35)) // too young for the bound: deferred
				}
			}
			if cls == "c" {
				job.EmbedModelId = o1KeysEmbed2
			}
			require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
			if cls == "b" {
				require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, gvFreezeH-1))
			}
			jobs = append(jobs, id)
		}
	}
	if outage {
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		p.CommitteeSeedSource, p.AuditUnwindBlocks = 1, 10
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	}
	rjJudge(f, rjJudge2, 5)
	early, _ := rjSpares(t, f, "o1k-early", 3, nil, rjJudge2)
	late, _ := rjSpares(t, f, "o1k-late", 5, nil, rjJudge2)
	for _, id := range late {
		require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, id, gvFreezeH))
	}
	var e2 []string
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("o1k-e2-%d", i)
		a59Miner(t, f, id, 1000)
		a59Declare(t, f, 1, id)
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		serve(t, f, m, 0, o1KeysEmbed2, rjJudge2)
		e2 = append(e2, id)
	}
	jrRevoke(f, 14)
	return f, jobs, append(append([]string{}, early...), late...), e2
}

func o1Sorted(xs []string) string {
	c := append([]string{}, xs...)
	sort.Strings(c)
	return strings.Join(c, ",")
}

// The rejudge pass keeps every pool key apart: each class is judged on its own pool, and the pass walks the miners
// once per key.
func TestO1_RejudgeKeepsEveryPoolKeyApart(t *testing.T) {
	f, jobs, aPool, cPool := o1Keys(t, 3, false)
	ctx := s5At(f, 16)
	m := o1Run(t, f, ctx, jobs, func(c sdk.Context) error { return f.keeper.CloseRevokedJudgeAuditsForTest(c, 16) })
	o1Report(t, fmt.Sprintf("O1 keys rejudge | jobs=%d | miner_walks=%d writes=%d | digest=%s", len(jobs), m.walks, m.writes, m.digest))
	require.Equal(t, 3, m.walks, "one walk per pool key")
	branch, _ := ctx.CacheContext()
	require.NoError(t, f.keeper.CloseRevokedJudgeAuditsForTest(branch, 16))
	saved := f.ctx
	f.ctx = branch
	defer func() { f.ctx = saved }()
	for _, id := range jobs {
		job := rjJob(t, f, id)
		raw, _ := f.keeper.AuditCommittee.Get(branch, id)
		switch {
		case strings.HasPrefix(id, "o1k-a-"):
			require.Equal(t, rjJudge2, job.JudgeModelId, "%s seated", id)
			require.Equal(t, o1Sorted(aPool), o1Sorted(splitNonEmpty(raw)), "%s: the jury of anchor 1000 and omEmbed", id)
		case strings.HasPrefix(id, "o1k-b-"):
			require.Contains(t, job.State, "+resolved+judgerevoked", "%s: the pool of anchor 999 is below the floor", id)
		case strings.HasPrefix(id, "o1k-c-"):
			require.Equal(t, rjJudge2, job.JudgeModelId, "%s seated", id)
			require.Equal(t, o1Sorted(cPool), o1Sorted(splitNonEmpty(raw)), "%s: the jury of the second embedder", id)
		}
	}
}

// The seed outage keeps every pool key apart too: a deferred, b closed as never audited, c undone.
func TestO1_SeedOutageKeepsEveryPoolKeyApart(t *testing.T) {
	f, jobs, _, _ := o1Keys(t, 3, true)
	ctx := s5At(f, 40)
	seed := f.keeper.EndBlockSeedForTest(ctx, 40)
	m := o1Run(t, f, ctx, jobs, func(c sdk.Context) error { return f.keeper.RunOptimisticAuditForTest(c, 40, seed) })
	o1Report(t, fmt.Sprintf("O1 keys outage  | jobs=%d | miner_walks=%d writes=%d | digest=%s", len(jobs), m.walks, m.writes, m.digest))
	branch, _ := ctx.CacheContext()
	require.NoError(t, f.keeper.RunOptimisticAuditForTest(branch, 40, seed))
	saved := f.ctx
	f.ctx = branch
	defer func() { f.ctx = saved }()
	settled := 0
	for _, id := range jobs {
		st := rjJob(t, f, id).State
		switch {
		case strings.HasPrefix(id, "o1k-a-"):
			ok, err := f.keeper.PendingAudit.Has(branch, collections.Join(int64(40)+keeper.AuditDeferStrideForTest, id))
			require.NoError(t, err)
			require.True(t, ok, "%s: too young, deferred (%s)", id, st)
		case strings.HasPrefix(id, "o1k-b-"):
			require.Contains(t, st, "+resolved+judgerevoked", "%s: no jury of the judge in force at anchor 999", id)
			settled++
		case strings.HasPrefix(id, "o1k-c-"):
			require.Contains(t, st, "+resolved+unwound", "%s: a jury of the second embedder seats, the trade undone", id)
			settled++
		}
	}
	require.LessOrEqual(t, m.walks, 3+settled, "one walk per key, and one more after each settled job at most")
}
