package keeper

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G18: the deletion of finished jobs, so the module state stops growing with the history.
//
// A job is finished once it is no longer live (job_live.go::jobIsLive): paid and not disputed, refunded, or
// resolved. The Job collection dates every passage from live to finished (finishedJobIndex below), whatever
// `job_retention_blocks` is, so arming it later reaches the jobs that finished while it was 0. The end blocker
// then deletes, oldest first and within the bounds below, the jobs finished more than `job_retention_blocks`
// blocks ago (pruneFinishedJobs), with what only served to settle them: the beacon, the commits, the work
// committee, the pool freeze height, the answer anchor and a declaration still booked.
//
// It deletes nothing a reader of the chain can still need (jobObligation, read again at every visit, a failed
// read keeping the job): a held amount (fee, burn, the three shares of the cut, the client's Demand, the
// judges' share, the hold date), a release still due, an audit selected or still in the lottery, a jury
// seated on the job or its redo, a sealed round, a human dispute, a reveal still pending, an escrow the job's
// state shows neither paid nor returned, and a dispute bond still recorded on it. A job kept for one of them
// goes back to the end of the queue: its retention starts again. What a consensus reader keeps reading about
// a job after it is gone is not keyed by the job and is never touched: the convictions
// (WelcomeRevoked, by miner and job, stake.go::welcomeRevoked), the honest primaries' dues
// (UnwoundHonestDue), the probation counts (MinerOptimisticCount), the judges' seat units and missed draws,
// the last commit heights and the count of audits opened.
//
// The id of a deleted job is tombstoned (JobTombstone): OpenJob never opens it again
// (msg_server_open_job.go::OpenJob), so a leftover appointment of the deleted job can never act on a new
// one. Every pass that still holds an appointment for it finds no job and consumes the appointment without
// moving anything (job_expiry.go::expireUnservedJob, ::judgeDeclaration, audit_sampling.go::runOptimisticAudit,
// ::resolveDisputedAudit, antievasion.go::retryHeldReleases, the reveal pass of abci.go).

const (
	// pruneMaxPerBlock is the most jobs one end blocker deletes. Half the cap of the passes that finish jobs
	// (jobExpiryMaxPerBlock, declarationMaxPerBlock, both 200), so the deletion never weighs more than the
	// passes whose output it cleans; its cost is measured by g18_prune_test.go::TestG18_PruneGasAndTime.
	pruneMaxPerBlock = 100
	// pruneScanMaxPerBlock is the most queue entries one end blocker examines, deleted, kept or stray. Kept
	// jobs leave the due range (their retention restarts), so this only bounds a block that meets many of them.
	pruneScanMaxPerBlock = 400
	// pruneMaxKeysPerBlock is the most commit keys one end blocker reads to delete them (deleteJobCommits). A
	// job carries one commit per miner and role (types/commit_key.go), so a job answered by many miners spreads
	// its commits over several blocks: the job record goes first, and its queue entry stays until the last
	// commit is gone.
	pruneMaxKeysPerBlock = 2000
	// pruneAuditScanMax is the most entries of the audit lottery queue (PendingAudit, keyed by height) one end
	// blocker reads to know which jobs still wait for their draw. A longer queue deletes nothing in that block:
	// a job whose draw is pending must not be deleted, and the queue cannot be read by job.
	pruneAuditScanMax = 2000
)

// errAuditLotteryTooLong stops the pass of a block whose audit lottery queue is longer than pruneAuditScanMax.
var errAuditLotteryTooLong = errors.New("audit lottery queue longer than the deletion pass reads: nothing deleted in this block")

// finishedJobIndex dates the passage of each job from live to finished, in the queue (finish height, job id)
// the deletion pass walks oldest first and, by job id, in the height a later write needs to find the queue
// entry. The two are kept as exact twins. It is an index of the Job collection (job_live.go::jobIndexes), so
// every write of a job, from any path, keeps it, and no call site has to remember it:
//   - a live job has no entry: it is not finished, or a dispute made it live again;
//   - a job that was live and is written finished is dated at the height of the write;
//   - a job already finished keeps its date;
//   - a job written finished with no previous record (InitGenesis, which carries the dates itself) gets none,
//     and neither does a job that finished before this index existed: such a job is never deleted.
type finishedJobIndex struct {
	queue  collections.KeySet[collections.Pair[int64, string]]
	height collections.Map[string, int64]
}

func (i finishedJobIndex) Reference(ctx context.Context, id string, job types.Job, lazyOld func() (types.Job, error)) error {
	if jobIsLive(job.State) {
		return i.forget(ctx, id)
	}
	old, err := lazyOld()
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !jobIsLive(old.State) {
		return nil
	}
	if err := i.forget(ctx, id); err != nil {
		return err
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if err := i.queue.Set(ctx, collections.Join(h, id)); err != nil {
		return err
	}
	return i.height.Set(ctx, id, h)
}

func (i finishedJobIndex) Unreference(ctx context.Context, id string, _ func() (types.Job, error)) error {
	return i.forget(ctx, id)
}

// forget removes the job's date and its queue entry, if it has one.
func (i finishedJobIndex) forget(ctx context.Context, id string) error {
	h, err := i.height.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := i.queue.Remove(ctx, collections.Join(h, id)); err != nil {
		return err
	}
	return i.height.Remove(ctx, id)
}

// pruneReport is what one pass did: jobs deleted, jobs kept for an obligation, queue entries that named no
// finished job, commit keys read to delete them, and the error that stopped the pass, if any.
type pruneReport struct {
	deleted, kept, stray, keys int
	err                        error
}

// pruneFinishedJobs is the deletion pass of the end blocker at height h. It deletes the jobs finished more
// than `job_retention_blocks` blocks before h (h - finish > retention), oldest first, at most pruneMaxPerBlock
// jobs and pruneMaxKeysPerBlock commit keys read, examining at most pruneScanMaxPerBlock queue entries. Each
// entry is handled in a cached context written only when the whole entry succeeded; the first error stops the
// pass and is returned in the report, never to the end blocker: the entry stays where it is, and nothing about
// it was written. Dormant at 0, where it reads only the parameters.
func (k Keeper) pruneFinishedJobs(ctx context.Context, h int64) pruneReport {
	var r pruneReport
	p, err := k.Params.Get(ctx)
	if err != nil {
		r.err = fmt.Errorf("module parameters unreadable: %w", err)
		return r
	}
	retention := p.JobRetentionBlocks
	if retention == 0 || h <= 0 || uint64(h) <= retention {
		return r
	}
	cutoff := h - int64(retention) // finished before cutoff: more than `retention` blocks ago
	var due []collections.Pair[int64, string]
	if err := k.JobFinished.Walk(ctx,
		new(collections.Range[collections.Pair[int64, string]]).
			EndExclusive(collections.PairPrefix[int64, string](cutoff)),
		func(key collections.Pair[int64, string]) (bool, error) {
			due = append(due, key)
			return len(due) >= pruneScanMaxPerBlock, nil
		}); err != nil {
		r.err = fmt.Errorf("finished-job queue unreadable: %w", err)
		return r
	}
	if len(due) == 0 {
		return r
	}
	lottery, err := k.auditLotteryJobs(ctx)
	if err != nil {
		r.err = err
		return r
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range due {
		if r.deleted >= pruneMaxPerBlock || r.keys >= pruneMaxKeysPerBlock {
			break
		}
		cache, write := sdkCtx.CacheContext()
		out, err := k.pruneEntry(cache, h, key, lottery, pruneMaxKeysPerBlock-r.keys)
		if err != nil {
			r.err = fmt.Errorf("finished job %q: %w", key.K2(), err)
			return r
		}
		write()
		r.deleted += out.deleted
		r.kept += out.kept
		r.stray += out.stray
		r.keys += out.keys
	}
	return r
}

// auditLotteryJobs returns the jobs of the audit lottery queue, read whole, or errAuditLotteryTooLong past
// pruneAuditScanMax entries.
func (k Keeper) auditLotteryJobs(ctx context.Context) (map[string]bool, error) {
	ids := map[string]bool{}
	n := 0
	if err := k.PendingAudit.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		n++
		if n > pruneAuditScanMax {
			return true, nil
		}
		ids[key.K2()] = true
		return false, nil
	}); err != nil {
		return nil, fmt.Errorf("audit lottery queue unreadable: %w", err)
	}
	if n > pruneAuditScanMax {
		return nil, errAuditLotteryTooLong
	}
	return ids, nil
}

// pruneEntry handles one due queue entry (finish height, job id) in the cached context it is given:
//   - the job is gone and its id tombstoned: the commits a previous block could not delete, within budget;
//     the entry leaves with the last of them;
//   - the job is gone and its id is not tombstoned, the job is live, or its date is another one: a stray
//     entry, removed (with the date when it is this one);
//   - the job carries an obligation (jobObligation): kept, and dated again at h, so its retention starts
//     again;
//   - otherwise deleted (deleteFinishedJob).
func (k Keeper) pruneEntry(ctx context.Context, h int64, key collections.Pair[int64, string], lottery map[string]bool, budget int) (pruneReport, error) {
	var out pruneReport
	id := key.K2()
	job, err := k.Job.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		dead, err := k.JobTombstone.Has(ctx, id)
		if err != nil {
			return out, err
		}
		if !dead {
			out.stray = 1
			return out, k.dropFinishEntry(ctx, key)
		}
		n, done, err := k.deleteJobCommits(ctx, id, budget)
		if err != nil {
			return out, err
		}
		out.keys = n
		if done {
			return out, k.dropFinishEntry(ctx, key)
		}
		return out, nil
	}
	if err != nil {
		return out, err
	}
	recorded, err := k.JobFinishHeight.Get(ctx, id)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return out, err
	}
	if err != nil || recorded != key.K1() || jobIsLive(job.State) {
		out.stray = 1
		return out, k.dropFinishEntry(ctx, key)
	}
	held, err := k.jobObligation(ctx, id, job, lottery)
	if err != nil {
		return out, err
	}
	if held != "" {
		out.kept = 1
		if err := k.JobFinished.Remove(ctx, key); err != nil {
			return out, err
		}
		if err := k.JobFinished.Set(ctx, collections.Join(h, id)); err != nil {
			return out, err
		}
		return out, k.JobFinishHeight.Set(ctx, id, h)
	}
	n, err := k.deleteFinishedJob(ctx, h, key, budget)
	if err != nil {
		return out, err
	}
	out.deleted, out.keys = 1, n
	return out, nil
}

// dropFinishEntry removes a queue entry, and the job's date when it is the date of this entry.
func (k Keeper) dropFinishEntry(ctx context.Context, key collections.Pair[int64, string]) error {
	if err := k.JobFinished.Remove(ctx, key); err != nil {
		return err
	}
	recorded, err := k.JobFinishHeight.Get(ctx, key.K2())
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if recorded != key.K1() {
		return nil
	}
	return k.JobFinishHeight.Remove(ctx, key.K2())
}

// jobObligation names the first obligation finished job `id`, whose record is `job`, still carries, "" when
// it carries none. It is the one function that decides whether a job is kept: pruneEntry deletes on its ""
// and on nothing else. A store it cannot read is an error, which keeps the job: a doubt never deletes. Each
// clause names the reader the job is kept for.
func (k Keeper) jobObligation(ctx context.Context, id string, job types.Job, lottery map[string]bool) (string, error) {
	// What the record itself still owes. A job finished by a resolution alone, its escrow neither paid nor
	// returned (job_state.go::jobIsPaid, ::jobEscrowReturned): no path resolves a job it has not paid, so the
	// pass never decides on an escrow the state does not account for, and the record stays its only trace.
	if !jobIsPaid(job.State) && !jobEscrowReturned(job.State) {
		return "escrow neither paid nor returned", nil
	}
	// A dispute bond still recorded on the job: redo_committee.go::refundDisputeBond sets it to 0 once the bond
	// is returned, and the paths that confiscate it do the same (audit_sampling.go::resolveDisputedAudit,
	// msg_server_adjudicate.go::AdjudicateDispute); a refund the bank refused leaves it on the resolved job, the
	// coins in the module, and the record as the only trace of that debt.
	if job.DisputeBond > 0 {
		return "dispute bond unpaid", nil
	}
	if lottery[id] {
		return "audit lottery pending", nil // audit_sampling.go::runOptimisticAudit draws it later
	}
	redo := redoAnchorKey(id)
	checks := []struct {
		name string
		has  func() (bool, error)
	}{
		// The held amounts, paid or returned at finality (judge_pay.go, antievasion.go::releaseHeld,
		// audit_unwind.go::unwindStrandedRetention). HeldSince is the twin of HeldFee.
		{"held fee", func() (bool, error) { return k.HeldFee.Has(ctx, id) }},
		{"held burn", func() (bool, error) { return k.HeldBurn.Has(ctx, id) }},
		{"held validator share", func() (bool, error) { return k.HeldValidatorShare.Has(ctx, id) }},
		{"held team share", func() (bool, error) { return k.HeldTeamShare.Has(ctx, id) }},
		{"held treasury share", func() (bool, error) { return k.HeldTreasuryShare.Has(ctx, id) }},
		{"held demand", func() (bool, error) { return k.HeldDemand.Has(ctx, id) }},
		{"held judge share", func() (bool, error) { return k.HeldJudgeShare.Has(ctx, id) }},
		{"held since", func() (bool, error) { return k.HeldSince.Has(ctx, id) }},
		// A release whose transfer failed and is replayed (antievasion.go::retryHeldReleases).
		{"held release due", func() (bool, error) { return k.PendingHeldRelease.Has(ctx, id) }},
		// An audit already won and deferred (audit_jury_floor.go::deferAuditForSmallJury).
		{"audit selected", func() (bool, error) { return k.AuditSelected.Has(ctx, id) }},
		// A jury seated on the job, its redo, or a human dispute mark (miner_vitality.go::clearAuditCommittee
		// removes all of them when the audit concludes), with their dates and sealed rounds.
		{"audit committee", func() (bool, error) { return k.AuditCommittee.Has(ctx, id) }},
		{"redo committee", func() (bool, error) { return k.AuditCommittee.Has(ctx, redo) }},
		{"human dispute", func() (bool, error) { return k.AuditCommittee.Has(ctx, humanDisputeKey(id)) }},
		{"committee date", func() (bool, error) { return k.CommitteeSince.Has(ctx, id) }},
		{"redo committee date", func() (bool, error) { return k.CommitteeSince.Has(ctx, redo) }},
		{"verdict round", func() (bool, error) { return k.VerdictRounds.Has(ctx, id) }},
		{"redo verdict round", func() (bool, error) { return k.VerdictRounds.Has(ctx, redo) }},
	}
	for _, c := range checks {
		has, err := c.has()
		if err != nil {
			return "", fmt.Errorf("%s unreadable: %w", c.name, err)
		}
		if has {
			return c.name, nil
		}
	}
	// A reveal still pending: the end blocker lands the seed later (abci.go).
	b, err := k.Beacon.Get(ctx, id)
	switch {
	case err == nil && b.Seed == "":
		return "reveal pending", nil
	case err != nil && !errors.Is(err, collections.ErrNotFound):
		return "", fmt.Errorf("beacon unreadable: %w", err)
	}
	return "", nil
}

// deleteFinishedJob deletes job `id` and what only served to settle it, tombstones its id, and reads up to
// `budget` of its commit keys to delete them (deleteJobCommits); with commits left, its queue entry and date
// stay for the next blocks. The record goes first, whatever its commit count: a job half deleted but still
// stored could be disputed again (msg_server_dispute.go::DisputeVerdict) with its commits gone. Commits left
// behind are read by nobody: every reader of a commit holds its job, and CreateCommit refuses a job that does
// not exist.
func (k Keeper) deleteFinishedJob(ctx context.Context, h int64, key collections.Pair[int64, string], budget int) (int, error) {
	id := key.K2()
	if err := k.Job.Remove(ctx, id); err != nil { // with its index entries (job_live.go::jobIndexes)
		return 0, err
	}
	if err := k.JobTombstone.Set(ctx, id); err != nil {
		return 0, err
	}
	for _, remove := range []func() error{
		func() error { return k.Beacon.Remove(ctx, id) },
		func() error { return k.WorkCommittee.Remove(ctx, id) },
		func() error { return k.JobPoolFreezeHeight.Remove(ctx, id) },
		func() error { return k.JobAnswerAnchor.Remove(ctx, id) },
		func() error { return k.PendingDeclaration.Remove(ctx, id) },
	} {
		if err := remove(); err != nil {
			return 0, err
		}
	}
	n, done, err := k.deleteJobCommits(ctx, id, budget)
	if err != nil {
		return 0, err
	}
	if !done {
		if err := k.JobFinished.Set(ctx, key); err != nil {
			return 0, err
		}
		if err := k.JobFinishHeight.Set(ctx, id, key.K1()); err != nil {
			return 0, err
		}
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("job_deleted",
		sdk.NewAttribute("job_id", id),
		sdk.NewAttribute("finish_height", strconv.FormatInt(key.K1(), 10)),
		sdk.NewAttribute("height", strconv.FormatInt(h, 10)),
	))
	return n, nil
}

// deleteJobCommits reads up to `budget` commit keys under "<id>__", deletes those that are commits of job `id`,
// and reports how many it read and whether none is left to read. A commit of job `id` is a key
// types/commit_key.go::ParseCommitKey assigns to it (the primary, verdict, redo and redo verdict roles); the
// parse splits at the last "__", so two ranges under the prefix hold keys of no commit of `id` and are
// neither read nor deleted:
//   - "<id>___", the commits of job "<id>_" (an id may end with "_"), which can still be live;
//   - "<id>__reveals__", the epoch markers of an id shaped like an epoch ("e<N>"), which name no job.
//
// A key of the other ranges that the parse assigns elsewhere has a shape CreateCommit refuses
// (msg_server_commit.go: the key is parsed and its job must exist, and no job id holds "__"); it is read,
// counted, and left in place.
func (k Keeper) deleteJobCommits(ctx context.Context, id string, budget int) (int, bool, error) {
	if budget <= 0 {
		return 0, false, nil
	}
	prefix := id + "__"
	sibling := prefix + "_"
	markers := prefix + "reveals__"
	read, full := 0, false
	var own []string
	visit := func(key string, _ types.Commit) (bool, error) {
		if read == budget {
			full = true
			return true, nil
		}
		read++
		if p, ok := types.ParseCommitKey(key); ok && p.JobScoped() && p.JobId == id {
			own = append(own, key)
		}
		return false, nil
	}
	for _, rng := range []*collections.Range[string]{
		new(collections.Range[string]).StartInclusive(prefix).EndExclusive(sibling),
		new(collections.Range[string]).StartInclusive(prefixEnd(sibling)).EndExclusive(markers),
		new(collections.Range[string]).StartInclusive(prefixEnd(markers)).EndExclusive(prefixEnd(prefix)),
	} {
		if full {
			break
		}
		if err := k.Commit.Walk(ctx, rng, visit); err != nil {
			return 0, false, err
		}
	}
	for _, key := range own {
		if err := k.Commit.Remove(ctx, key); err != nil {
			return 0, false, err
		}
	}
	return read, !full, nil
}

// prefixEnd is the smallest string above every string that starts with p. Every prefix it is given ends in
// "_", whose byte is below 0xff, so the loop always returns from its first step.
func prefixEnd(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return p
}
