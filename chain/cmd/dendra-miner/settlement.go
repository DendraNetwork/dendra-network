package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

const (
	// settlementDelayBlocks is how old the miner's commitment must be before the kit settles in the client's
	// place: one hour at five seconds a block. The chain has no such delay
	// (x/jobs/keeper/msg_server_settle_semantic.go::SettleSemantic). The private gateway can still sign later
	// (cmd/dendra-gateway/workload_acknowledged.go::settleAcknowledged and
	// cmd/dendra-gateway/workload_settlement.go::reserveSettlement). If both simulate before either lands,
	// the second transaction included can pay its fee even though the escrow has already been settled.
	settlementDelayBlocks = 720
	// settlementPoll spaces the turns: at most one broadcast per turn.
	settlementPoll = 30 * time.Second
	// settlementChecks bounds the jobs inspected in one turn.
	settlementChecks = 8
	// settlementHourlyFeeCap bounds the fees the task pays in any sliding hour, in udndr.
	settlementHourlyFeeCap = 10000
)

// settlementScan is the state of the settlement task between its turns.
type settlementScan struct {
	// An open job has a retry date after a fee refusal, or a zero date after its marker was reported.
	deferred          map[string]time.Time
	simulationRefused bool
	pending           []settlementReceipt
	next              time.Time
	after             string
	walks             *jobwalk.Shared
	shares            settlementShares
	pause             time.Time // earliest next turn after a refusal or uncertain broadcast
	refusals          int       // consecutive refusals, doubling the pause
}

func (scan *settlementScan) pauseAfterRefusal(now time.Time, err error) error {
	scan.refusals++
	scan.pause = now.Add(min(settlementPoll<<min(scan.refusals, 7), time.Hour))
	return fmt.Errorf("%w. Next settlement check at %s", err, scan.pause.UTC().Format(time.RFC3339Nano))
}

// settlementShares are the three parts of a job's fee that the miner does not receive, in basis points.
type settlementShares struct{ burn, cut, judges uint64 }

// settlementSharesOf reads them from the params of the chain; the burn and the protocol cut must be there, the
// judges' share (epoch 16) is zero when the chain does not carry it.
func settlementSharesOf(params object) (settlementShares, bool) {
	burn, ok1 := uintValue(firstField(params, "fee_burn_bps", "feeBurnBps"))
	cut, ok2 := uintValue(firstField(params, "protocol_fee_bps", "protocolFeeBps"))
	var judges uint64
	if v := firstField(params, "judge_share_bps", "judgeShareBps"); v != nil {
		var ok bool
		if judges, ok = uintValue(v); !ok {
			return settlementShares{}, false
		}
	}
	if !ok1 || !ok2 || burn+cut+judges > 10000 || burn > 10000 || cut > 10000 || judges > 10000 {
		return settlementShares{}, false
	}
	return settlementShares{burn, cut, judges}, true
}

// minerNet is what a settlement of this fee pays the miner before any retention, as settleOptimistic computes it
// (x/jobs/keeper/msg_server_settle_semantic.go::settleOptimistic): the fee less its burn, protocol cut and judges' share,
// each an integer division of the fee.
func (s settlementShares) minerNet(fee uint64) (uint64, bool) {
	if fee > math.MaxUint64/10000 {
		return 0, false
	}
	away := fee*s.burn/10000 + fee*s.cut/10000 + fee*s.judges/10000
	if fee < away {
		return 0, false
	}
	return fee - away, true
}

// settlementTask is the supervised task that settles the answers this miner served and the client left open.
// The service starts it on the mainnet kit only (run_verb.go::runCLI, miner.mainnetWork).
func settlementTask(m *miner) supervise.Task {
	return supervise.Task{Name: "settlement", Run: func(ctx context.Context, beat func()) error {
		return every(ctx, beat, settlementPoll, func() { m.settleAnswers(time.Now()) })
	}}
}

// settleAnswers runs one turn: it inspects a bounded window of open jobs and broadcasts at most one settlement.
func (m *miner) settleAnswers(now time.Time) {
	scan := &m.settlements
	if m.chain.ChainID != "dendra" || m.address == "" || now.Before(scan.next) || m.drain() {
		return
	}
	if !scan.pause.IsZero() && now.Sub(scan.pause) >= time.Hour {
		scan.refusals = 0
	}
	scan.next = now.Add(settlementPoll)
	m.readSettlementReceipts(now)
	if now.Before(scan.pause) {
		return
	}
	status, err := m.chain.read("status")
	if err != nil {
		fmt.Fprintln(os.Stderr, scan.pauseAfterRefusal(now, fmt.Errorf("settlement node status unavailable: %w, check the node connection", err)))
		return
	}
	if text(obj(firstField(status, "node_info", "NodeInfo"))["network"]) != m.chain.ChainID {
		return
	}
	sync := obj(firstField(status, "sync_info", "SyncInfo"))
	height, ok := uintValue(sync["latest_block_height"])
	if !ok || height <= settlementDelayBlocks || height > math.MaxInt64 || sync["catching_up"] != false {
		return
	}
	doc, err := m.chain.Query("params")
	mode, ok := uintValue(firstField(obj(doc["params"]), "verification_mode", "verificationMode"))
	if err != nil || !ok || mode != 1 {
		return
	}
	if scan.shares, ok = settlementSharesOf(obj(doc["params"])); !ok {
		return
	}
	jobs, err := m.chain.judgeJobsFrom(scan.walks)
	if err != nil {
		return
	}
	var open []string
	for _, job := range jobs {
		if job.state == "open" && safeKey.MatchString(job.id) && !strings.Contains(job.id, "__") {
			open = append(open, job.id)
		}
	}
	sort.Strings(open)
	if scan.deferred == nil {
		scan.deferred = make(map[string]time.Time)
	}
	for job := range scan.deferred {
		if _, openJob := slices.BinarySearch(open, job); !openJob {
			delete(scan.deferred, job)
		}
	}
	// Resume after the last inspection so old jobs that cannot settle leave room for the rest.
	start := sort.Search(len(open), func(i int) bool { return open[i] > scan.after })
	for i := 0; i < min(len(open), settlementChecks); i++ {
		job := open[(start+i)%len(open)]
		scan.after = job
		if m.trySettlement(job, height-settlementDelayBlocks, now) {
			return
		}
	}
	if len(open) <= settlementChecks {
		scan.refusals = 0
	}
}

func (m *miner) trySettlement(job string, oldHeight uint64, now time.Time) bool {
	scan := &m.settlements
	marker := settlementMarker(m.dir, m.chain.ChainID, m.id, job)
	retryAt, reported := scan.deferred[job]
	if info, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		if err == nil && (!reported || !retryAt.IsZero()) {
			fmt.Fprintf(os.Stderr, "job %s has a settlement marker since %s; check the transaction history and job on chain, then remove %s only if a retry is safe\n", job, info.ModTime().UTC().Format(time.RFC3339Nano), marker)
			scan.deferred[job] = time.Time{}
		}
		return false
	}
	if now.Before(retryAt) {
		return false
	}
	key := job + "__" + m.id
	doc, _, err := m.chain.judgeRead("get-commit", key, "--height", strconv.FormatUint(oldHeight, 10))
	commit := obj(doc["commit"])
	creator := text(commit["creator"])
	result := text(firstField(commit, "result_commit", "resultCommit"))
	if err != nil || text(firstField(commit, "job_id", "jobId")) != key || creator == "" ||
		!hashPattern.MatchString(result) || result != strings.ToLower(result) {
		return false
	}
	doc, err = m.chain.Query("get-job", job)
	row := obj(doc["job"])
	fee, ok := uintValue(row["fee"])
	if err != nil || text(firstField(row, "job_id", "jobId")) != job || text(row["state"]) != "open" || !ok || fee == 0 {
		return false
	}
	relay := firstField(row, "relay_miner_id", "relayMinerId")
	if relay == nil || relay == "" {
		committee, err := m.chain.Query("assigned-committee", job)
		members, _ := committee["members"].([]any)
		if err != nil || len(members) == 0 || text(members[0]) != m.id {
			return false
		}
	} else if text(relay) != m.id {
		return false
	}
	if creator != m.address {
		doc, err := m.chain.Query("get-miner", m.id)
		miner := obj(doc["miner"])
		if err != nil || text(firstField(miner, "miner_id", "minerId")) != m.id ||
			(m.address != text(miner["operator"]) && m.address != text(miner["creator"])) {
			return false
		}
	}
	net, ok := scan.shares.minerNet(fee)
	if !ok {
		return false
	}
	budgetPath := filepath.Join(m.dir, "settlement-budget.json")
	budgetLock := flock.New(budgetPath + ".lock")
	defer budgetLock.Close()
	var previous []settlementSpend
	var approvalRefused, unprofitable bool
	approve := func(fee uint64) (err error) {
		defer func() { approvalRefused = err != nil }()
		if fee > net {
			unprofitable = true
			return fmt.Errorf("a fee of %d udndr is more than the %d udndr this settlement pays the miner, wait for a lower fee", fee, net)
		}
		locked, err := budgetLock.TryLock()
		if err != nil {
			return err
		}
		if !locked {
			return fmt.Errorf("budget lock %s is held, wait for the other settlement to finish", budgetLock.Path())
		}
		// The committed balance excludes other pending transactions from this key.
		balance, read := identity.Balance(&m.chain.Chain, m.address)
		if !read {
			return fmt.Errorf("balance unavailable, need at least %d udndr, check the node's bank query", identity.FeeReserve+fee)
		}
		if balance < 0 || uint64(balance) < identity.FeeReserve+fee {
			return fmt.Errorf("balance %d udndr does not cover the %d udndr reserve and a fee of %d, fund the signing account", balance, identity.FeeReserve, fee)
		}
		at := now
		if current := time.Now(); current.After(at) {
			at = current
		}
		previous, err = reserveSettlementFee(budgetPath, at, fee)
		return err
	}
	attempted, hash, err := m.chain.SettleAnswer(job, m.address, approve, func() error { return claimSettlement(marker) })
	simulationRefused := errors.Is(err, chaincli.ErrSettlementSimulation)
	repeatedSimulation := simulationRefused && scan.simulationRefused
	scan.simulationRefused = simulationRefused
	if unprofitable {
		if !reported || retryAt.IsZero() {
			fmt.Fprintf(os.Stderr, "job %s settlement: %v; the kit will check again in an hour\n", job, err)
		}
		scan.deferred[job] = now.Add(time.Hour)
		return false
	}
	delete(scan.deferred, job)
	if hash != "" {
		fmt.Fprintf(os.Stderr, "job %s settlement admitted %s, awaiting inclusion\n", job, hash)
		scan.pending = append(scan.pending, settlementReceipt{job, hash, now.Add(2 * time.Minute)})
	}
	retry := errors.Is(err, chaincli.ErrRefusedUnsent)
	if retry {
		// Saving the refund also syncs the directory entry removed here.
		if rmErr := os.Remove(marker); rmErr != nil {
			fmt.Fprintf(os.Stderr, "job %s settlement marker: %v\n", job, rmErr)
		}
	}
	if attempted && err != nil && !retry {
		err = fmt.Errorf("%w, expected admission with code 0. Automatic attempts for this job have stopped at %s, check the transaction history and job state on chain before removing the marker for a retry", err, marker)
	}
	if approvalRefused || repeatedSimulation || attempted && err != nil {
		err = scan.pauseAfterRefusal(now, err)
	} else if attempted {
		scan.refusals = 0
	}
	if previous != nil && (!attempted || retry || errors.Is(err, chaincli.ErrSettlementRejected)) {
		if releaseErr := saveSettlementBudget(budgetPath, previous); releaseErr != nil {
			fmt.Fprintf(os.Stderr, "job %s settlement budget: %v\n", job, releaseErr)
		}
	}

	if err != nil && !errors.Is(err, os.ErrExist) {
		fmt.Fprintf(os.Stderr, "job %s settlement: %v\n", job, err)
	}
	return attempted || approvalRefused || repeatedSimulation
}

// settlementMarker names the file that records the single attempt for one job of one miner on one chain.
func settlementMarker(dir, chainID, minerID, job string) string {
	sum := sha256.Sum256([]byte(chainID + "\x00" + minerID + "\x00" + job))
	return filepath.Join(dir, fmt.Sprintf("settlement-%x", sum))
}

// claimSettlement makes the single attempt durable before the broadcast can leave the signer.
func claimSettlement(marker string) (err error) {
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	// Only the creator may undo an incomplete claim. No broadcast can have started.
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(marker))
		}
	}()
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(marker))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

type settlementReceipt struct {
	job, hash string
	deadline  time.Time
}

// A turn admits at most one transaction. Look for its receipt on subsequent turns,
// outside the signing and budget locks, including while new broadcasts are paused.
func (m *miner) readSettlementReceipts(now time.Time) {
	pending := m.settlements.pending[:0]
	for _, receipt := range m.settlements.pending {
		doc, err := m.chain.read("query", "tx", receipt.hash, "--output", "json")
		height, hOK := uintValue(doc["height"])
		code, cOK := zeroUint(doc, "code")
		if err == nil && strings.EqualFold(text(doc["txhash"]), receipt.hash) && hOK && height > 0 && height <= math.MaxInt64 && cOK && code <= math.MaxUint32 {
			fmt.Fprintf(os.Stderr, "job %s settlement %s at height %d: delivered code %d, fee %s\n", receipt.job, receipt.hash, height, code, deliveredSettlementFee(doc))
		} else if now.Before(receipt.deadline) {
			pending = append(pending, receipt)
		} else {
			fmt.Fprintf(os.Stderr, "job %s settlement %s: inclusion unknown, check the transaction on chain\n", receipt.job, receipt.hash)
		}
	}
	m.settlements.pending = pending
}

func deliveredSettlementFee(doc object) string {
	auth := obj(firstField(obj(doc["tx"]), "auth_info", "authInfo"))
	coins, _ := obj(auth["fee"])["amount"].([]any)
	if len(coins) == 1 {
		coin := obj(coins[0])
		amount, ok := uintValue(coin["amount"])
		if ok && text(coin["denom"]) == "udndr" && amount > 0 && amount <= chaincli.SettlementFeeCap {
			return fmt.Sprintf("%d udndr", amount)
		}
	}
	return "unknown"
}
