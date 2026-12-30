// Command dendra-workload runs the private paid workload of the project.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	prng "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/credfile"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	_ "github.com/lib/pq"
)

const (
	// minInterval is the shortest pause between two questions the service accepts.
	minInterval = time.Second
	// maxQuestionsPerDay bounds the questions of one UTC day, whatever the interval.
	maxQuestionsPerDay  = 1440
	hardQuestionsPerDay = 86400 * workloadbudget.MaxConcurrency
	// maxTokens bounds each answer: a test answer is short.
	maxTokens = 256
	// askTimeout bounds one question, opening, answer and settlement included.
	askTimeout = 10 * time.Minute
	// maxAnswerBytes bounds what is read of the gateway's answer.
	maxAnswerBytes = 1 << 20
)

const defaultIntervalSeconds int64 = 600

//go:embed questions.go
var questionRenderer []byte

//go:embed answers.go
var answerChecker []byte

// A NUL between files makes their boundaries unambiguous in the corpus digest.
var corpusVersion = fmt.Sprintf("%x", sha256.Sum256(bytes.Join([][]byte{questionRenderer, answerChecker}, []byte{0})))

// prompt is a form of request. Once rendered, its Prompt is the question sent.
type prompt struct {
	ID     string
	Prompt string
}

type config struct {
	concurrency, questionLimit int
	minTokens, maxTokens       int64
	targetPercent              int64
	jobsPerMiner               int64
	declareBlocks              int64
	unservedBlocks             int64 // Age at which a job without a primary commit leaves its worker.
	approval, approvalPath     string
	gateway                    string
	apiKey                     string
	address                    string
	rest                       string
	interval                   time.Duration
	jobMax                     int64
	dayBudget                  int64
	total                      int64
	floor                      int64
	dataDir                    string
	fee, gas                   int64
	rpc, network, relay        string
}

func loadConfig(env func(string) string) (config, error) {
	var c config
	settings := workloadEnv(env)
	for _, name := range []string{"DENDRA_WORKLOAD_GATEWAY", "DENDRA_WORKLOAD_REST"} {
		v, err := settings.need(name)
		if err != nil {
			return c, err
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("%s=%q is not an http URL", name, v)
		}
		if name == "DENDRA_WORKLOAD_GATEWAY" {
			c.gateway = strings.TrimRight(v, "/")
		} else {
			c.rest = strings.TrimRight(v, "/")
		}
	}
	key, set, err := credfile.Read(env, "DENDRA_WORKLOAD_API_KEY")
	if err != nil {
		return c, err
	}
	if !set {
		return c, errors.New("DENDRA_WORKLOAD_API_KEY_FILE is required: the gateway's key is a file, never an environment variable")
	}
	c.apiKey = key
	if c.address, err = settings.need("DENDRA_WORKLOAD_ADDRESS"); err != nil {
		return c, err
	}
	if hrp, data, err := bech32.DecodeAndConvert(c.address); err != nil || hrp != "dendra" || len(data) != 20 {
		return c, fmt.Errorf("DENDRA_WORKLOAD_ADDRESS=%q is not an account address", c.address)
	}

	if err := c.loadSchedule(settings); err != nil {
		return c, err
	}
	if err := c.loadLimits(settings); err != nil {
		return c, err
	}
	if c.dataDir, err = settings.need("DENDRA_WORKLOAD_DATA_DIR"); err != nil {
		return c, err
	}
	c.approvalPath = "/run/workload-day-budget"
	if c.approval, err = settings.need("DENDRA_WORKLOAD_APPROVAL"); err != nil {
		return c, err
	}
	c.relay = strings.TrimRight(strings.TrimSpace(env("DENDRA_WORKLOAD_RELAY")), "/")
	if c.relay != "" {
		u, err := url.Parse(c.relay)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, errors.New("DENDRA_WORKLOAD_RELAY must be an HTTP endpoint")
		}
	}
	c.rpc = strings.TrimRight(strings.TrimSpace(env("DENDRA_WORKLOAD_RPC")), "/")
	if u, err := url.Parse(c.rpc); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return c, errors.New("DENDRA_WORKLOAD_RPC must be an HTTP endpoint")
	}
	return c, nil
}

type workloadEnv func(string) string

func (env workloadEnv) need(name string) (string, error) {
	v := strings.TrimSpace(env(name))
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

func (env workloadEnv) whole(name string, byDefault int64) (int64, error) {
	v := strings.TrimSpace(env(name))
	if v == "" {
		return byDefault, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q is not a whole number above zero", name, v)
	}
	return n, nil
}

func (env workloadEnv) bounded(name string, fallback, lower, limit int64) (int64, error) {
	n, err := env.whole(name, fallback)
	if err != nil || n < lower || n > limit {
		return 0, fmt.Errorf("%s must be between %d and %d", name, lower, limit)
	}
	return n, nil
}

func (c *config) loadSchedule(env workloadEnv) error {
	secs, err := env.whole("DENDRA_WORKLOAD_INTERVAL_SECONDS", defaultIntervalSeconds)
	if err != nil {
		return err
	}
	minimum, err := env.bounded("DENDRA_WORKLOAD_MIN_INTERVAL_SECONDS", int64(minInterval/time.Second), 1, 86400)
	if err != nil {
		return err
	}
	if secs < minimum || secs > 86400 {
		return fmt.Errorf("interval must be between %d and 86400 seconds", minimum)
	}
	c.interval = time.Duration(secs) * time.Second
	workers, err := env.bounded("DENDRA_WORKLOAD_CONCURRENCY", 1, 1, workloadbudget.MaxConcurrency)
	if err != nil {
		return err
	}
	c.concurrency = int(workers)
	if c.unservedBlocks, err = env.bounded("DENDRA_WORKLOAD_UNSERVED_BLOCKS", 120, 1, 100000); err != nil {
		return err
	}
	if c.declareBlocks, err = env.bounded("DENDRA_WORKLOAD_DECLARE_BLOCKS", max(4320, c.unservedBlocks), c.unservedBlocks, 100000); err != nil {
		return err
	}
	questions, err := env.bounded("DENDRA_WORKLOAD_MAX_QUESTIONS_PER_DAY", maxQuestionsPerDay, 1, hardQuestionsPerDay)
	if err != nil {
		return err
	}
	c.questionLimit = int(questions)
	if c.maxTokens, err = env.bounded("DENDRA_WORKLOAD_MAX_TOKENS", maxTokens, workloadbudget.MinOutputTokens, workloadbudget.MaxOutputTokens); err != nil {
		return err
	}
	if c.minTokens, err = env.bounded("DENDRA_WORKLOAD_MIN_TOKENS", min(maxTokens, c.maxTokens), workloadbudget.MinOutputTokens, c.maxTokens); err != nil {
		return err
	}
	if c.targetPercent, err = env.bounded("DENDRA_WORKLOAD_TARGET_PERCENT", 0, 1, 100); err != nil {
		return err
	}
	if c.jobsPerMiner, err = env.bounded("DENDRA_WORKLOAD_JOBS_PER_MINER", 0, 1, 20000); err != nil {
		return err
	}

	return nil
}

func (c *config) loadLimits(env workloadEnv) error {
	var err error
	if c.dayBudget, err = env.whole("DENDRA_WORKLOAD_DAY_BUDGET_UDNDR", 0); err != nil {
		return err
	}
	if c.total, err = env.whole("DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR", 0); err != nil {
		return err
	}
	if c.dayBudget < 1 || c.total < 1 || c.dayBudget > workloadbudget.DailyLimit || c.total > workloadbudget.LifetimeLimit {
		return errors.New("set workload daily and lifetime budgets within the R293 limits")
	}
	if c.fee, err = env.whole("DENDRA_FEE", 0); err != nil || c.fee == 0 {
		return errors.New("set a positive workload escrow ceiling")
	}
	if c.gas, err = env.bounded("DENDRA_GAS_RESERVE_UDNDR", 0, 1000, 50000); err != nil {
		return err
	}
	if c.gas > (math.MaxInt64-c.fee)/(1+workloadbudget.PricedSettlements) {
		return errors.New("invalid or overflowing workload gas reserve")
	}
	c.jobMax = c.fee + c.gas*(1+workloadbudget.PricedSettlements)
	if c.floor, err = env.bounded("DENDRA_WORKLOAD_FLOOR_UDNDR", 0, workloadbudget.MinimumFloor, math.MaxInt64); err != nil {
		return err
	}

	return nil
}

type workload struct {
	/*
	*/
	lateRunning   map[string]bool
	legacyRunning bool
	detachedAt    int64
	detachedLoad  map[string]int
	historyReader workloadbudget.Reader
	mu            sync.Mutex
	cfg           config
	prompts       []prompt
	http          *http.Client
	now           func() time.Time
	logf          func(string, ...any)
	refundCursor  string
	lastInventory string
	lastCounts    map[string]int
	speed         atomic.Pointer[map[string][]underLoad]
	said          string
	lateWhy       map[string]lateWait // why each late settlement is not sent, guarded by mu
	put           func(context.Context, *workloadobs.Job) error

	auditRefundReader workloadbudget.AuditRefundReader
	auditRefunds      workloadbudget.AuditRefunds
	commitMu          sync.Mutex
	commitPolledAt    time.Time
	commitHead        int64
	commitJobs        map[string]bool
}

// openWorkload keeps the running total of the signer's debits next to its budget.
func openWorkload(cfg config, logf func(string, ...any)) *workload {
	w := &workload{cfg: cfg, prompts: requestForms, http: workloadHTTP(nil), now: time.Now, logf: logf}
	w.historyReader.Keep(filepath.Join(cfg.dataDir, "history.jsonl"), logf)
	return w
}

// readBalance reads the client key's udndr balance from the node's REST. Anything that is not a whole number is an
// error: an unread balance stops the questions, it is never a zero nor a full key.
func (w *workload) readBalance(ctx context.Context) (int64, error) {
	u := w.cfg.rest + "/cosmos/bank/v1beta1/balances/" + w.cfg.address + "/by_denom?denom=udndr"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the balance cannot be read: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil || len(body) > 64<<10 {
		return 0, errors.New("incomplete or oversized balance response")
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("the balance answer is HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Balance *struct {
			Denom  string `json:"denom"`
			Amount string `json:"amount"`
		} `json:"balance"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.Balance == nil || doc.Balance.Denom != "udndr" {
		return 0, errors.New("the balance answer holds no udndr balance")
	}
	n, err := strconv.ParseInt(doc.Balance.Amount, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != doc.Balance.Amount {
		return 0, fmt.Errorf("the balance %q is not a whole number of udndr", doc.Balance.Amount)
	}
	return n, nil
}

type answerLine struct {
	Occurrence string `json:"occurrence,omitempty"`
	Time       string `json:"time"`
	ID         string `json:"id"`
	Model      string `json:"model,omitempty"`
	Answer     string `json:"answer,omitempty"`
	Expect     string `json:"expect"`
	Match      bool   `json:"match"`
	Error      string `json:"error,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	MinerID    string `json:"miner_id,omitempty"`
	CostUdnr   *int64 `json:"cost_udndr,omitempty"`
}

// The private gateway echoes the durable reservation ID. An inconclusive HTTP
// attempt can be archived separately from the reply later read from its journal.
func archivedJob(j *workloadobs.Job, reservedAt time.Time, reportedCost *int64) *answerLine {
	line := &answerLine{Occurrence: j.JobID, Time: reservedAt.UTC().Format(time.RFC3339),
		ID: j.ID, Expect: j.Expect, Model: j.Model, MinerID: j.MinerID, Error: j.Error, CostUdnr: reportedCost}
	if j.GatewayReceipt {
		line.JobID = j.JobID
	} else {
		line.Occurrence += "-attempt"
	}
	if j.Answer != nil {
		line.Answer = *j.Answer
	}
	if j.Match != nil {
		line.Match = *j.Match
	}
	return line
}

// A seed and its selected form travel together through crash recovery.
func drawPrompt(ps []prompt, seed int64) prompt {
	return ps[prng.New(prng.NewPCG(uint64(seed), 1)).IntN(len(ps))]
}

type workAdapter interface {
	send(context.Context, *workload, *workloadobs.Job) *int64
}

var adapters = map[string]workAdapter{"text": textAdapter{}}

// step is one turn of the loop: read the balance, decide, and send at most one question. It returns whether a
// question was sent.
func (w *workload) step(ctx context.Context) (bool, error) {
	lock, err := lockData(w.cfg.dataDir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	return w.stepLocked(ctx, 0)
}

// One goroutine owns each slot. All slots share the checkpoint lock through admission.
func (w *workload) stepLocked(ctx context.Context, slot int) (sent bool, e error) {
	return w.stepTurn(ctx, slot, false)
}

func (w *workload) stepTurn(ctx context.Context, slot int, recoveryOnly bool) (sent bool, e error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	path := filepath.Join(w.cfg.dataDir, "state.json")
	s, err := loadWorker(path, slot)
	if err != nil {
		reason := map[string]any{"time": w.now().UTC(), "reason": err.Error()}
		return false, errors.Join(err, writeJSON(filepath.Join(w.cfg.dataDir, "status.json"), reason))
	}
	/*
	*/
	if recoveryOnly && s.Active == nil {
		return false, nil
	}

	turn := workerTurn{path: path, state: &s, job: s.Active}
	turn.status = runStatus{Time: w.now().UTC(), DayBudget: w.cfg.dayBudget, TotalBudget: w.cfg.total, Pending: s.Pending}
	defer func() {
		if err := w.reportTurn(&turn, e); e == nil {
			e = err
		}
	}()
	if s.Address != w.cfg.address {
		return false, errors.New("budget belongs to a different signer")
	}
	if s.DayBudget != w.cfg.dayBudget || s.TotalBudget != w.cfg.total {
		if s.DayBudget == 0 && s.TotalBudget == 0 {
			w.logf("initial recorded budgets: daily %s, lifetime %s", dndr(w.cfg.dayBudget), dndr(w.cfg.total))
		} else {
			w.logf("budget configuration: daily %s -> %s, lifetime %s -> %s", dndr(s.DayBudget), dndr(w.cfg.dayBudget), dndr(s.TotalBudget), dndr(w.cfg.total))
		}
		s.DayBudget, s.TotalBudget = w.cfg.dayBudget, w.cfg.total
	}
	if s.Unarchived != nil {
		return false, finishArchive(path, &s)
	}

	turn.balance, err = w.turnBalance(ctx)
	if err != nil {
		turn.status.Reason = err.Error()
		w.say(turn.status.Reason)
		return false, nil
	}
	if err := w.reconcileTurn(ctx, &turn, recoveryOnly); err != nil {
		return false, err
	}
	if err := w.finishReceipts(ctx, &s, path); err != nil {
		return false, err
	}
	if recoveryOnly {
		return false, nil
	}
	sent, e = w.tryOpening(ctx, &turn)
	if !sent && e == nil {
		attempted, err := w.payDetached(ctx, &s, turn.history, turn.balance, path)
		if !attempted && err == nil {
			err = w.declareDetached(ctx, &s, turn.history, turn.balance, path)
		}
		return false, err
	}
	return sent, e
}

// Keep the original job for the status report even if reconciliation frees its slot.
type workerTurn struct {
	path    string
	state   *state
	status  runStatus
	job     *workloadobs.Job
	balance int64
	day     string
	history history
}

func (w *workload) reportTurn(turn *workerTurn, e error) error {
	s, status, turnJob := turn.state, turn.status, turn.job
	status.Time = w.now().UTC()
	status.Pending = s.Pending
	status.SettlementReopenings = map[string][]workloadobs.SettlementReopening{}
	if turnJob != nil && len(turnJob.Reopenings) != 0 {
		status.SettlementReopenings[turnJob.JobID] = turnJob.Reopenings
	}
	status.SettlementHolds = map[string]string{}
	for _, worker := range s.Slots {
		if worker.Active != nil && len(worker.Active.Reopenings) != 0 {
			status.SettlementReopenings[worker.Pending] = worker.Active.Reopenings
		}
		if worker.SettlementHold != "" && worker.Pending != "" {
			status.SettlementHolds[worker.Pending] = worker.SettlementHold
		}
	}
	if s.SettlementHold != "" && s.Pending != "" {
		status.SettlementHolds[s.Pending] = s.SettlementHold
	}
	// Waits are kept in memory only, for the jobs still pending in a slot.
	pending := map[string]bool{s.Pending: true}
	for _, worker := range s.Slots {
		pending[worker.Pending] = true
	}
	status.SettlementWaits = map[string]string{}
	for job, wait := range w.lateWhy {
		if !pending[job] {
			delete(w.lateWhy, job)
			continue
		}
		status.SettlementWaits[job] = wait.why
	}
	status.Spent = s.Spent
	status.DaySpent = s.DaySpent
	if e != nil {
		status.Reason = e.Error()
	}

	return writeJSON(filepath.Join(w.cfg.dataDir, "status.json"), status)
}

func (w *workload) turnBalance(ctx context.Context) (int64, error) {
	bctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return w.readBalance(bctx)
}

func (w *workload) refreshDebits(ctx context.Context, turn *workerTurn) error {
	day := w.now().UTC().Format(time.DateOnly)
	if day < turn.state.Day {
		return errors.New("UTC date moved backwards")
	}
	h, err := w.debits(ctx, day, turn.state.Pending)
	if err != nil {
		return err
	}
	turn.day, turn.history = day, h
	return nil
}

func (w *workload) reconcileTurn(ctx context.Context, turn *workerTurn, recoveryOnly bool) error {
	s, path := turn.state, turn.path
	if err := w.refreshDebits(ctx, turn); err != nil {
		return err
	}
	if s.LateCutoff == 0 && turn.history.head > 0 {
		s.LateCutoff = turn.history.head
		if err := saveState(path, *s); err != nil {
			return err
		}
	}
	pending, err := w.pendingReceipt(ctx, s, path)
	if err != nil {
		return err
	}
	if pending != nil {
		turn.job = s.Active
		turn.balance, err = w.turnBalance(ctx)
		if err != nil {
			return err
		}
		if err := w.refreshDebits(ctx, turn); err != nil {
			return err
		}
	}
	oldDay := s.Day
	if err := w.reconcileBudget(ctx, s, &turn.history, !recoveryOnly); err != nil {
		return err
	}
	if s.Active != nil {
		attempted, err := w.retryPrimary(ctx, s, turn.history, turn.balance, path)
		if err != nil {
			return err
		}
		if attempted {
			// A peer may have checkpointed spend during the gateway call.
			oldDay = s.Day
			if err := w.refreshDebits(ctx, turn); err != nil {
				return err
			}
			if err := w.reconcileBudget(ctx, s, &turn.history, false); err != nil {
				return err
			}
		}
	}
	var refusedModel string
	h := turn.history
	if s.Active != nil {
		j := s.Active
		if pending != nil {
			err = w.applyReconciliation(ctx, s, h, pending)
		} else {
			err = w.reconcile(ctx, s, h)
		}
		if err != nil {
			return err
		}
		if s.Active == nil {
			switch {
			case h.settled || h.indexed.Openings[j.JobID].Paid():
				s.creditSettlement(j, h.indexed.Time)
			case j.OpeningRefused != nil && *j.OpeningRefused && j.Stages["open"].Height == 0:
				refusedModel = j.Model
			}
		}
	}
	if err := w.checkpointTurn(turn, oldDay, refusedModel); err != nil {
		return err
	}
	if recoveryOnly {
		return nil
	}
	return w.declareUnserved(ctx, s, h, turn.balance, path)
}

func (w *workload) checkpointTurn(turn *workerTurn, oldDay, refusedModel string) error {
	s, h, day := turn.state, turn.history, turn.day
	if err := s.observe(day, h); err != nil {
		return err
	}
	/*
	*/
	if s.Version >= 3 {
		s.Version = 5
	}
	if day > oldDay {
		s.Use = nil
		s.Rotation = nil
		s.retrySilentQuestions()
		s.LastRefused = ""
	}
	if refusedModel != "" {
		s.coolModel(refusedModel, w.now())
	}
	return saveState(turn.path, *s)
}

func (w *workload) finishReceipts(ctx context.Context, s *state, path string) error {
	if s.Unarchived != nil {
		if err := finishArchive(path, s); err != nil {
			return err
		}
	}
	// An older checkpoint may have stopped between detachment and acknowledgement.
	if s.Detached[s.Ack] != nil || s.DetachedAcks[s.Ack] != "" {
		s.Ack = ""
		if err := saveState(path, *s); err != nil {
			return err
		}
	}
	if s.Ack != "" {
		res, err := w.receiptRequest(ctx, "ack", s.Ack, s.Journal)
		if err != nil {
			return err
		}
		_ = res.Body.Close() // the status is already read; a close error changes nothing
		if res.StatusCode != 200 {
			return errors.New("private receipt cleanup needs reconciliation")
		}
		s.Ack = ""
		if err := saveState(path, *s); err != nil {
			return err
		}
	}

	return w.ackDetached(ctx, s, path)
}

func (w *workload) tryOpening(ctx context.Context, turn *workerTurn) (bool, error) {
	s, status, bal := turn.state, &turn.status, turn.balance
	stop := func(why string) (bool, error) {
		status.Reason = why
		w.say(why)
		return false, nil
	}
	/*
	*/
	overhead := w.cfg.jobMax - w.cfg.fee
	if why := w.decide(s, bal, overhead+1); why != "" {
		if s.Pending != "" && s.Active != nil && s.SettlementHold == "" {
			status.Reason = why
			return false, nil
		}
		return stop(why)
	}
	if s.worker >= w.cfg.concurrency {
		return stop("worker retired")
	}
	readCtx, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()
	models, height, err := w.catalog(readCtx)
	if err != nil {
		return false, err
	}
	status.Models = models
	online, err := w.onlineMiners(readCtx, height, models)
	if err != nil {
		return stop("cannot verify active miners: " + err.Error())
	}
	weights := w.realCounts(keepOnline(models, online))

	w.reportInventory(models)
	var entropy [24]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return false, err
	}
	seed := int64(binary.BigEndian.Uint64(entropy[:8]))
	jobID := "w" + hex.EncodeToString(entropy[8:])
	limit := w.cfg.minTokens + prng.New(prng.NewPCG(uint64(seed), 2)).Int64N(w.cfg.maxTokens-w.cfg.minTokens+1)

	questions, err := w.quotePrompts(turn, models, seed, jobID, limit)
	if err != nil {
		return false, err
	}
	s.detachedLoad = w.recentDetached(readCtx, s, turn.history, weights)
	m, shares := choose(models, weights, s, w.cfg.jobsPerMiner, w.now())
	status.Classes = shares
	if m == nil {
		return stop("no model is eligible for another opening")
	}
	occupied := 0
	for _, other := range s.Slots {
		if other.Pending != "" {
			occupied++
		}
	}
	if occupied >= min(w.cfg.concurrency, len(online)) {
		return stop("all available workers are occupied")
	}
	if why := w.decide(s, bal, m.Fee+overhead); why != "" {
		return stop(why)
	}
	generation, err := w.journalID(ctx)
	if err != nil {
		return false, err
	}
	s.Journal = generation
	p := questions[m.ID]
	j := &workloadobs.Job{
		BudgetDay: turn.day, MaxTokens: limit, Time: w.now().UTC(), Corpus: corpusVersion,
		Journal: generation, JobID: jobID, Class: m.Class, Model: m.ID, Servers: len(m.Miners),
		ID: p.ID, Family: requestFamily, Seed: seed, Prompt: p.Prompt,
		PromptChars: utf8.RuneCountInString(p.Prompt), Fee: m.Fee, Stages: map[string]workloadobs.Stage{},
	}
	why, err := w.prepareDispatch(ctx, turn, j, height)
	if err != nil {
		return false, err
	}
	if why != "" {
		return stop(why)
	}
	if err := w.reserveJob(turn, j, m, overhead); err != nil {
		return false, err
	}
	return w.dispatch(ctx, turn, j, m)
}

// Check approval and the day on both sides of the storage and network calls.
func (w *workload) prepareDispatch(ctx context.Context, turn *workerTurn, j *workloadobs.Job, height int64) (string, error) {
	day := turn.day
	if err := w.cfg.checkApproval(); err != nil {
		return "", err
	}
	if w.now().UTC().Format(time.DateOnly) != day {
		return "UTC day changed during admission", nil
	}
	if err := w.put(ctx, j); err != nil {
		return "", err
	}
	w.measureRPC(ctx, j)
	/*
	*/
	if err := w.cfg.checkApproval(); err != nil {
		return "", err
	}
	if w.now().UTC().Format(time.DateOnly) != day {
		return "UTC day changed before dispatch", nil
	}
	return "", nil
}

func (w *workload) reportInventory(models []candidate) {
	var summary []string
	for _, m := range models {
		reason := m.Reason
		if reason == "" {
			reason = "available for simulation"
		}
		summary = append(summary, fmt.Sprintf("%s/%s: %d online, %s", m.Class, m.ID, len(m.Miners), reason))
	}
	inventory := strings.Join(summary, ", ")
	if w.lastInventory != inventory {
		w.logf("registry: %s", inventory)
		w.lastInventory = inventory
	}
}

func (w *workload) quotePrompts(turn *workerTurn, models []candidate, seed int64, jobID string, limit int64) (map[string]prompt, error) {
	s := turn.state
	overhead := w.cfg.jobMax - w.cfg.fee
	questionTime := w.now()
	questions := map[string]prompt{}
	for i := range models {
		m := &models[i]
		if m.Reason != "" {
			continue
		}
		// Two miners that leave a question unanswered point to the question, not to a machine.
		ps := w.prompts
		if silent := s.SilentQuestions[m.ID]; len(silent) > 0 {
			kept := slices.DeleteFunc(slices.Clone(ps), func(p prompt) bool { return len(silent[p.ID]) >= 2 })
			if len(kept) > 0 {
				ps = kept
			}
		}
		p, err := selectQuestion(turn.path, s, drawPrompt(ps, seed), ps, w.prompts, seed, m.Class, jobID, questionTime)
		if err != nil {
			return nil, err
		}
		// The quote is that of the question sent, the one the gateway prices; it is kept in both admission and dispatch.
		input := workloadbudget.PromptTokens("User: " + p.Prompt + "\nAssistant:")
		fee, ok := w.cfg.escrow(*m, input, limit)
		if !ok {
			m.Reason = "unavailable price or fee above escrow ceiling"
			continue
		}
		questions[m.ID] = p
		m.Fee = fee
		m.Reason = w.decide(s, turn.balance, m.Fee+overhead)
	}
	return questions, nil
}

func (w *workload) reserveJob(turn *workerTurn, j *workloadobs.Job, m *candidate, overhead int64) error {
	amount := m.Fee + overhead
	s, status := turn.state, &turn.status
	if s.Use == nil {
		s.Use = map[string]usage{}
	}
	u := s.Use[m.ID]
	s.recordClass(m.ID, m.Class)
	s.AwaitingReply = true
	s.QuotaHeld = true
	u.Reserved += amount
	s.Use[m.ID] = u
	s.Pending = j.JobID
	s.Active = j
	s.Reservation = amount
	s.Version = 5
	status.Pending = s.Pending
	status.Reason = "waiting for the private gateway"
	if err := writeJSON(filepath.Join(w.cfg.dataDir, "status.json"), status); err != nil {
		return err
	}
	/*
	*/

	return saveState(turn.path, *s)
}

func (w *workload) dispatch(ctx context.Context, turn *workerTurn, j *workloadobs.Job, m *candidate) (bool, error) {
	s, status, path := turn.state, &turn.status, turn.path
	// The reservation is durable. Release the checkpoint while the primary works.
	reservedAt := j.Time
	w.mu.Unlock()
	actx, cancelJob := context.WithTimeout(ctx, askTimeout)
	reportedCost := adapters[m.Kind].send(actx, w, j)
	cancelJob()
	w.mu.Lock()
	line := archivedJob(j, reservedAt, reportedCost)

	current, err := loadWorker(path, s.worker)
	*s = current
	if err != nil {
		return true, errors.Join(err, archiveAnswer(w.cfg.dataDir, *line))
	}
	if s.Pending != j.JobID {
		return true, errors.Join(errors.New("worker reservation changed during dispatch"), archiveAnswer(w.cfg.dataDir, *line))
	}
	s.Active = j
	s.AwaitingReply = !j.GatewayReceipt
	s.Unarchived = line
	if hasAnswer(j) {
		s.clearSilentQuestion(j)
	}
	if j.OpeningRefused == nil || !*j.OpeningRefused {
		s.countQuestion()
	}
	if err = saveState(path, *s); err != nil {
		return true, errors.Join(fmt.Errorf("cannot checkpoint the reply: %w", err), archiveAnswer(w.cfg.dataDir, *line))
	}
	if err = finishArchive(path, s); err != nil {
		return true, err
	}
	certified := j.GatewayReceipt && (j.NotBroadcast || j.NoDebit) && len(j.Hashes) == 0 && !j.UnknownBroadcast
	if certified {
		cost := int64(0)
		j.Cost = &cost
	}
	if err = w.put(ctx, j); err != nil {
		return !certified, err
	}
	status.Reason = "waiting for indexed receipts"
	if certified {
		s.finishSlot(0, true)
		s.coolModel(m.ID, w.now())
		if err = saveState(path, *s); err != nil {
			return false, err
		}
		status.Reason = j.Error
	}
	w.logf("job %s class %s model %s question %s seed %d: %s", j.JobID, j.Class, j.Model, j.ID, j.Seed, status.Reason)
	w.said = ""
	return !certified, nil
}

type runStatus struct {
	/*
	*/
	SettlementReopenings map[string][]workloadobs.SettlementReopening `json:"settlement_reopenings,omitempty"`

	SettlementHolds map[string]string      `json:"settlement_holds,omitempty"`
	SettlementWaits map[string]string      `json:"settlement_waits,omitempty"`
	Time            time.Time              `json:"time"`
	Reason          string                 `json:"reason"`
	Pending         string                 `json:"pending,omitempty"`
	DayBudget       int64                  `json:"day_budget_udndr"`
	TotalBudget     int64                  `json:"total_budget_udndr"`
	DaySpent        int64                  `json:"day_spent_udndr"`
	Spent           int64                  `json:"spent_udndr"`
	Models          []candidate            `json:"models,omitempty"`
	Classes         map[string]*allocation `json:"classes,omitempty"`
}

// say logs a reason once, and again only when it changes.
func (w *workload) say(why string) {
	if why != w.said {
		w.logf("%s", why)
		w.said = why
	}
}

// A paid POST must never be replayed at a redirect destination.
func workloadHTTP(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: askTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// version is stamped by the release build.
var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("dendra-workload", version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--check-funds" {
		if err := checkFunds(os.Args[2:], os.Getenv("DENDRA_WORKLOAD_REST")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--ready" {
		if _, err := os.Stat("/tmp/workload-ready"); err != nil {
			os.Exit(1)
		}
		return
	}
	logger := log.New(os.Stderr, "dendra-workload ", log.LstdFlags|log.LUTC)
	if len(os.Args) >= 2 && os.Args[1] == "--recover-archive" {
		if err := recoverArchive(os.Getenv("DENDRA_WORKLOAD_DATA_DIR"), os.Args[2:]); err != nil {
			logger.Fatal(err)
		}
		return
	}
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(2)
	}
	w := openWorkload(cfg, logger.Printf)
	db, scope, err := w.openTelemetry()
	if err != nil {
		logger.Fatal(err)
	}
	defer db.Close()
	hasCommand := len(os.Args) > 1
	minimum := false
	/*
	*/
	if hasCommand {
		if len(os.Args) != 2 || os.Args[1] != "--init-state" {
			logger.Fatal("expected --init-state or no arguments")
		}
		if err := w.initialize(context.Background()); err != nil {
			logger.Fatal(err)
		}
		return
	}
	logger.Printf("client key %s, %d workers at interval %s, daily budget %s, lifetime budget %s, balance floor %s, daily question limit %d",
		cfg.address, cfg.concurrency, cfg.interval, dndr(cfg.dayBudget), dndr(cfg.total), dndr(cfg.floor), cfg.questionLimit)
	lock, err := lockData(cfg.dataDir)
	if err != nil {
		logger.Fatal(err)
	}
	defer lock.Close()

	s, head, err := w.startupState(minimum)
	if err != nil {
		logger.Fatal(err)
	}
	go w.follow(db, scope, head)
	w.refreshSpeed(db, scope)
	go w.followSpeed(db, scope)
	workers := w.cfg.concurrency
	for slot := range s.Slots {
		workers = max(workers, slot+1)
	}

	w.runWorkers(workers, minimum, logger)
}

func (w *workload) openTelemetry() (*sql.DB, telemetry.Scope, error) {
	scope := telemetry.Scope{Network: os.Getenv("DENDRA_TELEMETRY_NETWORK"), Genesis: os.Getenv("DENDRA_TELEMETRY_GENESIS")}
	w.cfg.network = scope.Network
	if !scope.Valid() {
		return nil, scope, errors.New("invalid private telemetry scope")
	}
	dsn, set, err := credfile.Read(os.Getenv, "DENDRA_WORKLOAD_DSN")
	if err != nil || !set {
		return nil, scope, errors.New("private workload database connection file required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, scope, errors.New("invalid private database connection")
	}
	w.put = func(ctx context.Context, j *workloadobs.Job) error {
		write, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		if err := workloadobs.Save(write, db, scope, j); err != nil {
			return errors.New("private workload storage unavailable")
		}
		return nil
	}
	return db, scope, nil
}

func (w *workload) startupState(minimum bool) (state, int64, error) {
	cfg := w.cfg
	if err := os.Remove("/tmp/workload-ready"); err != nil && !os.IsNotExist(err) {
		return state{}, 0, err
	}
	statePath := filepath.Join(cfg.dataDir, "state.json")
	s, err := loadState(statePath)
	if err != nil {
		return state{}, 0, err
	}
	if s.Address != cfg.address {
		return state{}, 0, errors.New("budget belongs to a different signer")
	}
	/*
	*/
	if err := finishWorkerArchives(statePath, s); err != nil {
		return state{}, 0, err
	}
	if _, err = w.readBalance(context.Background()); err != nil {
		return state{}, 0, err
	}
	initial, err := w.debits(context.Background(), time.Now().UTC().Format(time.DateOnly), s.Pending)
	if err != nil || initial.head < 1 {
		return state{}, 0, fmt.Errorf("unavailable initial debit history or height: %v", err)
	}
	if err = cfg.checkApproval(); err != nil {
		return state{}, 0, err
	}
	if s.LateCutoff == 0 {
		s, err = loadState(statePath)
		if err != nil {
			return state{}, 0, err
		}
		s.LateCutoff = initial.head
		if err = saveState(statePath, s); err != nil {
			return state{}, 0, err
		}
	}
	if err = os.WriteFile("/tmp/workload-ready", []byte("ready\n"), 0600); err != nil {
		return state{}, 0, err
	}

	return s, initial.head, nil
}

func (w *workload) runWorkers(workers int, minimum bool, logger *log.Logger) {
	var group sync.WaitGroup
	for slot := 0; slot < workers; slot++ {
		group.Go(func() {
			blocks := time.NewTicker(commitPollInterval)
			defer blocks.Stop()
			for {
				if _, err := w.stepLocked(context.Background(), slot); err != nil {
					/*
					*/
					logger.Printf("worker %d paused: %v", slot, err)
				}
				nextQuestion := time.NewTimer(w.cfg.interval)
				_ = w.waitWorker(context.Background(), slot, nextQuestion.C, blocks.C)
				nextQuestion.Stop()
			}
		})
	}
	group.Wait()
}

// dndr writes an amount in DNDR first, the udndr in brackets (the owner's rule): 100000 is "0.1 DNDR (100000 udndr)".
func dndr(udndr int64) string {
	sign := ""
	if udndr < 0 {
		sign, udndr = "-", -udndr
	}
	whole, frac := udndr/1000000, udndr%1000000
	s := strconv.FormatInt(whole, 10)
	if frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	return fmt.Sprintf("%s%s DNDR (%d udndr)", sign, s, udndr)
}
