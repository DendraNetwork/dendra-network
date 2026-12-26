package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The payment of a free question, after its answer is shown. A job whose answer was opened gets a
// file named by its id before the answer leaves, and a worker settles it. The file stays until the
// chain shows the job paid or refunded: a miner settles by itself from kit 10 on, an hour after its
// commit, and an older one never does, so after a crash this file is what pays them.

const (
	settleQueueMax    = 64
	settleFirstPause  = 10 * time.Second
	settleMaxPause    = time.Minute
	settleLateBlocks  = 200
	settleLateEvery   = time.Hour
	settleQueueFolder = "settlements"
	settleUnknown     = "unknown" // in it, the files of the jobs the chain does not hold

	// settlePatience is how long the openings may hold every payment of the key back. Openings that
	// never stop leave one a block, about 5 s, so one payment must go in less than that, its signing
	// included (one second at most): at 5 s the queue still climbs and fills up in the end
	// (TestPaymentsKeepUpWithOpeningsThatNeverStop). At zero an opening waits behind every payment a
	// restart resumes (TestOpeningGoesBeforeTheQueuedPayments).
	settlePatience = 3 * time.Second

	// settleOnlyAnswered: the gateway signs a payment only for an answer it opened. A miner that
	// committed and whose answer never came is left to settle its job itself, and the escrow stays on
	// chain until it does. false would pay such a commit in the background.
	settleOnlyAnswered = true
)

// queuedSettlement is what the file of a job holds. The name of the file is enough to settle: an
// empty or damaged file reads as an answered question paid by the key of the free tier.
type queuedSettlement struct {
	Client     string `json:"client,omitempty"`
	Height     int64  `json:"height,omitempty"`     // the block of the opening
	Unanswered bool   `json:"unanswered,omitempty"` // no answer was opened: only a commit is paid
	Sent       int    `json:"sent,omitempty"`       // the settlements that cost gas and did not close it
	Until      int64  `json:"until,omitempty"`      // the last of them may still enter a block, up to this Unix time
}

type settleJob struct {
	queuedSettlement
	jid       string
	committee []string
	meter     *txMeter
	onDisk    bool // its file is there
	stale     bool // its last write failed: written again at the next look
	warned    time.Time
	lastSent  time.Time // the last settlement of this run that cost gas
	missing   time.Time // since when the chain answers that it does not hold the job
}

type settleQueue struct {
	chain                 *chainClient
	client                string // the key of the free tier
	firstPause, maxPause  time.Duration
	commitWait, lateEvery time.Duration
	patience              time.Duration
	reserve               func(jid, client string) (book func([]txRecord), ok bool) // reserveSettlement

	mu   sync.Mutex
	jobs map[string]bool // true for a job of this run, which takes one of the places
	busy int             // the places taken
}

func newSettleQueue(chain *chainClient, client string) *settleQueue {
	return &settleQueue{chain: chain, client: client, firstPause: settleFirstPause, maxPause: settleMaxPause,
		commitWait: commitWait * time.Second, lateEvery: settleLateEvery, patience: settlePatience, jobs: map[string]bool{}}
}

// dir is beside the declarations, in the home of the gateway.
func (q *settleQueue) dir() string {
	beside := q.chain.declarationDir()
	if beside == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(beside), settleQueueFolder)
}

// stop ends when the gateway is asked to stop. It is set before the first request is served.
func (q *settleQueue) stop() context.Context {
	if q.chain.stopping != nil {
		return q.chain.stopping
	}
	return context.Background()
}

// add takes over the settlement of a job, or answers false: no room, or no file that would survive
// a crash. The caller then settles before it shows the answer.
func (q *settleQueue) add(jid string, committee []string, meter *txMeter, record queuedSettlement) bool {
	if q == nil || !q.enter(jid, true) {
		return false
	}
	job := &settleJob{queuedSettlement: record, jid: jid, committee: committee, meter: meter}
	if err := q.store(job); err != nil {
		q.leave(jid)
		q.chain.logf("job %s: its payment could not be queued on disk (%v): it is made before the reply", jid, err)
		return false
	}
	go q.work(job)
	return true
}

// payFirst settles a job before its reply. Its file is there from before the settlement is sent until
// the miner is paid, so a gateway killed in between pays at its next start. true: the miner is not paid
// when the reply leaves, whether the chain said so or nobody knows, and the queue follows the job to its
// end: its answer is shown, so a commit that came late or a settlement that failed must not cost the
// miner its pay. Unknown is then set, since the payment is still to come. The job takes no place for
// that: a full queue is one of the reasons to be here, and must not lose the job.
func (q *settleQueue) payFirst(jid string, reward int64, committee []string, client string, unanswered bool, meter *txMeter, maxTries int) (*settleOut, bool, error) {
	if meter == nil {
		meter = &txMeter{}
	}
	job := &settleJob{jid: jid, committee: committee, meter: meter}
	job.Client, job.Height, job.Unanswered = client, openingHeight(meter), unanswered
	meter.sending = func(until time.Time) {
		job.Until, job.Sent = unixAfter(until), paidSettlements(meter.records())+1
		_ = q.store(job) // a disk that refuses it does not hold the payment back
	}
	out, err := q.chain.settleWhenReadyUntil(context.Background(), q.commitWait, jid, reward, committee, client, meter, maxTries)
	if err != nil {
		return nil, false, err
	}
	if out.Settled {
		if job.onDisk {
			if err := q.putAway(jid, true); err != nil {
				q.chain.logf("job %s: its settlement is over and its file could not be removed: %v", jid, err)
			}
		}
		return out, false, nil
	}
	why := "it is not paid yet, its payment"
	if out.Unknown {
		why = "the outcome of its settlement is not known, it"
	}
	out.Unknown = true
	job.Until, job.Sent, job.lastSent = 0, paidSettlements(meter.records()), time.Now()
	if !out.until.IsZero() {
		job.Until = unixAfter(out.until)
	}
	if !q.enter(jid, false) {
		return out, false, nil // followed already
	}
	q.chain.logf("job %s: %s is followed after the reply", jid, why)
	job.stale = false // a refusal before the broadcast was not said
	q.keep(job)
	go q.work(job)
	return out, true, nil
}

// store writes the file of a job.
func (q *settleQueue) store(job *settleJob) error {
	if q.dir() == "" {
		return errors.New("the gateway has no home folder")
	}
	err := os.MkdirAll(q.dir(), 0700)
	if err == nil {
		err = storeJournalJSON(q.dir(), job.jid, job.queuedSettlement)
	}
	job.onDisk, job.stale = job.onDisk || err == nil, err != nil
	return err
}

// enter starts to follow a job. Only the jobs of this run take a place: what an earlier run left on
// disk must not send the new questions back to paying before the reply.
func (q *settleQueue) enter(jid string, fresh bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, here := q.jobs[jid]; here || fresh && q.busy >= settleQueueMax {
		return false
	}
	q.jobs[jid] = fresh
	if fresh {
		q.busy++
	}
	return true
}

func (q *settleQueue) leave(jid string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.jobs[jid] {
		q.busy--
	}
	delete(q.jobs, jid)
}

func (q *settleQueue) running() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.jobs)
}

// resume starts the settlements an earlier run left on disk. Their cost is already in the ledger:
// the reservation of a question interrupted by a stop is counted whole (quotaState.chargeInterrupted).
func (q *settleQueue) resume() {
	if q == nil || q.dir() == "" {
		return
	}
	entries, err := os.ReadDir(q.dir())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			q.chain.logf("the queued payments could not be read: %v", err)
		}
		return
	}
	for _, entry := range entries {
		jid := entry.Name()
		if strings.HasPrefix(jid, ".writing-") { // cut before its rename: its answer never left
			_ = os.Remove(filepath.Join(q.dir(), jid))
			continue
		}
		if !reJID.MatchString(jid) || entry.IsDir() || !q.enter(jid, false) {
			continue
		}
		var record queuedSettlement
		raw, err := os.ReadFile(filepath.Join(q.dir(), jid))
		if err != nil || json.Unmarshal(raw, &record) != nil {
			record = queuedSettlement{}
		}
		if record.Client == "" {
			record.Client = q.client
		}
		// A date further away was not written by this queue, or the clock was set back since.
		record.Until = min(record.Until, unixAfter(time.Now().Add(signingLimit*time.Second+q.chain.lifetime())))
		q.chain.logf("job %s: its payment was left unfinished, resuming it", jid)
		go q.work(&settleJob{queuedSettlement: record, jid: jid, meter: &txMeter{}, onDisk: true})
	}
}

// drain waits for the attempts under way. What is not finished stays on disk for the next start, and
// is named: a gateway from before this queue would never pay it.
func (q *settleQueue) drain(ctx context.Context) {
	if q == nil {
		return
	}
	for over := false; !over && q.running() > 0; {
		select {
		case <-ctx.Done():
			q.chain.logf("%d payment(s) still running at the end of the grace period: the next start resumes them", q.running())
			over = true
		case <-time.After(50 * time.Millisecond):
		}
	}
	left := 0
	entries, _ := os.ReadDir(q.dir())
	for _, entry := range entries {
		if reJID.MatchString(entry.Name()) && !entry.IsDir() {
			left++
		}
	}
	if left > 0 {
		q.chain.logf("%d payment(s) left in %s for the next start. A gateway version without this folder does not make them: go back to one only when it is empty", left, q.dir())
	}
}

func (q *settleQueue) work(job *settleJob) {
	defer q.leave(job.jid)
	defer job.meter.logStages(q.chain.logf, job.jid)
	job.meter.patience = q.patience
	stop := q.stop()
	for pause := q.firstPause; stop.Err() == nil; pause = min(2*pause, q.maxPause) {
		if job.stale {
			_ = q.store(job) // keep said it
		}
		paid := q.attempt(stop, job)
		if paid || q.late(stop, job) {
			// The books first: a crash between the two finds the job closed and only removes the file.
			if job.meter.closed != nil {
				job.meter.closed()
			} else if paid {
				q.chain.logf("job %s: nothing is left to pay", job.jid)
			}
			job.meter.compareLast(q.chain, job.jid)
			if !job.onDisk {
				return
			}
			if err := q.putAway(job.jid, paid); err != nil {
				q.chain.logf("job %s: nothing is left to pay and its file could not be removed: %v", job.jid, err)
			}
			return
		}
		select {
		case <-stop.Done():
		case <-time.After(pause):
		}
	}
	if !job.onDisk {
		q.chain.logf("job %s: the gateway stops and this payment is on no disk, so the next start does not make it: settle it with `dendrad tx jobs settle-semantic %s 1 %d`",
			job.jid, job.jid, settleThreshBps)
	}
}

// putAway removes the file of a job that is over, and keeps the one of a job the chain does not hold.
func (q *settleQueue) putAway(jid string, paid bool) error {
	file := filepath.Join(q.dir(), jid)
	if paid {
		return os.Remove(file)
	}
	kept := filepath.Join(q.dir(), settleUnknown)
	if err := os.MkdirAll(kept, 0700); err != nil {
		return err
	}
	return os.Rename(file, filepath.Join(kept, jid))
}

// unixAfter is the first whole second after t.
func unixAfter(t time.Time) int64 { return t.Unix() + 1 }

// attempt reads the job, settles it once if it is open, and reads it again. It answers true when
// nothing is left to pay, which only the job's state on chain can say.
func (q *settleQueue) attempt(stop context.Context, job *settleJob) bool {
	c := q.chain
	// The clock of the chain before the job: read the other way, a settlement of the block between the
	// two would be missed, and only the dry run of the next one would find the job paid.
	over := job.Until == 0 || c.passed(time.Unix(job.Until, 0))
	state, got := c.readJob(job.jid)
	if job.closedBy(state) {
		return true
	}
	if got != readAbsent {
		job.missing = time.Time{}
	} else if job.missing.IsZero() {
		job.missing = time.Now()
	}
	if state == "" || !over {
		return false
	}
	if len(job.committee) == 0 {
		committee, err := c.assignedCommittee(job.jid, c.submitCommitteeK(), 0, 0)
		if err != nil {
			return false
		}
		job.committee = committee
	}
	meter := job.meter
	if job.Sent >= freeSettleTries {
		// The question reserved the gas of that many settlements. Each one more is reserved by itself,
		// unless its key is the one of a caller who pays: the free tier does not count its gas.
		if time.Since(job.lastSent) < q.lateEvery {
			return false
		}
		meter = &txMeter{patience: q.patience}
		if job.Client == q.client {
			if q.reserve == nil {
				return false
			}
			book, ok := q.reserve(job.jid, job.Client)
			if !ok {
				return false
			}
			defer func() { book(meter.records()) }()
		}
	}
	before, sent := paidSettlements(meter.records()), job.Sent
	job.Until = 0
	// Written before it is sent: the next start of a gateway killed in between knows that one is out.
	meter.sending = func(until time.Time) {
		job.Until, job.Sent = unixAfter(until), sent+1
		q.keep(job)
	}
	// The chain pays the escrow whatever the reward named here (quickMetered).
	out, err := c.settleWhenReadyUntil(stop, q.commitWait, job.jid, 1, job.committee, job.Client, meter, 1)
	if err != nil {
		return false
	}
	state = c.jobState(job.jid)
	if job.closedBy(state) {
		return true
	}
	if job.Until != 0 {
		if job.Until = 0; !out.until.IsZero() {
			job.Until = unixAfter(out.until)
		}
		if paidSettlements(meter.records()) == before {
			job.Sent = sent
		} else if job.lastSent = time.Now(); job.Sent == freeSettleTries {
			c.logf("job %s: %d settlements were sent and it is still not paid: one more is sent every %s", job.jid, job.Sent, q.lateEvery)
		}
		q.keep(job)
	}
	// No commit ends the wait of an unanswered job, and only the chain can say so: a node that holds the
	// job, at the end of the whole wait.
	return job.Unanswered && state != "" && stop.Err() == nil && c.nobodyCommitted(job.jid, job.committee)
}

// keep is store for a settlement that is out: when the disk refuses the file, the log says so once for a
// run of refusals, and the job goes on in memory.
func (q *settleQueue) keep(job *settleJob) {
	said := job.stale
	if err := q.store(job); err != nil && !said {
		q.chain.logf("job %s: the settlements it was sent could not be counted on disk (%v): this run follows it all the same", job.jid, err)
	}
}

func (j *settleJob) closedBy(state string) bool {
	if jobPaid(state) {
		j.meter.reached(stageSettled)
	}
	return jobClosed(state)
}

// paidSettlements counts the settlements that cost their fee, or may have: a refused or unsent one has a fee of 0.
func paidSettlements(recs []txRecord) int {
	n := 0
	for _, r := range recs {
		if r.sub == "settle-semantic" && r.fee != 0 {
			n++
		}
	}
	return n
}

// late looks at a job that is not closed settleLateBlocks blocks after its opening. One that waits for
// its payment is named once an hour. One that the chain has not held for an hour belongs to another
// chain, or was deleted there after its end: late answers true, and it is followed no more.
func (q *settleQueue) late(stop context.Context, job *settleJob) bool {
	if !job.warned.IsZero() && time.Since(job.warned) < q.lateEvery ||
		!job.missing.IsZero() && time.Since(job.missing) < q.lateEvery {
		return false
	}
	ctx, cancel := context.WithTimeout(stop, 5*time.Second)
	defer cancel()
	head, err := q.chain.latestHeight(ctx)
	if err != nil {
		return false
	}
	if job.Height <= 0 { // a damaged file: count from the first height read
		job.Height = head
	}
	if head-job.Height <= settleLateBlocks {
		return false
	}
	if !job.missing.IsZero() {
		q.chain.logf("job %s: the chain does not hold it (another chain, or deleted after its end): no payment is sent for it, and its file is kept in %s",
			job.jid, filepath.Join(q.dir(), settleUnknown))
		return true
	}
	job.warned = time.Now()
	job.meter.forgetAnswer() // a commit that never comes must not hold it in memory
	q.chain.logf("job %s: opened %d blocks ago and still not paid; read it with `dendrad query jobs get-job %s`",
		job.jid, head-job.Height, job.jid)
	return false
}

// reserveSettlement holds in the ledger the gas of one settlement that no question reserved, against
// the budget of the day and the balance of the key. book replaces it with what the settlement cost.
func (g *gateway) reserveSettlement(jid, client string) (book func([]txRecord), ok bool) {
	ask := questionAsk{id: jid + "-settlement", udndr: g.cfg.gasReserve}
	fail, _ := g.quota.admitExpense(ask, func() (int64, error) {
		addr, err := g.payer.fromAddress(client)
		if err != nil {
			return 0, err
		}
		return g.payer.balanceUdndr(addr)
	})
	if fail != nil {
		return nil, false
	}
	return func(recs []txRecord) {
		spent, _ := questionSpend(recs, 0, g.cfg.gasReserve, ask.udndr)
		g.quota.book(ask, spent, false)
	}, true
}
