package simulation

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	simtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	"github.com/cosmos/cosmos-sdk/x/simulation"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The pipeline simulates the life of an optimistic job (verification_mode 1) with sealed juries, on
// whatever parameters the genesis carries; app/jobs_sim_test.go::TestJobsSimMainnet runs it on the
// mainnet genesis. Each operation aims at a state the previous ones built, and the ones that prepare
// the next return it as a FutureOperation:
//
//	create_miner, declare_judge (standard)  -> the pool the draws read
//	open_job (standard)       -> create_commit at the reveal height (msg_server_open_job.go, committee_reveal_delay)
//	create_commit             -> settle_semantic one block later
//	settle_semantic           -> summon of the audit jury one block later (settleOptimistic books PendingAudit at h+1)
//	summon                    -> seal_verdict per seat inside the commit phase, the round watch, adjudicate_dispute
//	seal_verdict              -> reveal_verdict inside the reveal phase, with the vote and salt of the seal
//	dispute_verdict           -> summon of the re-adjudication jury one block later
//	add_stake, unbond_stake (standard) -> a miner seated on an open jury when there is one
//	finalize_job, settle_pay (standard) -> the refusals the optimistic mode gives them
//
// The SDK simulation runs the operations of block h after the EndBlocker of h, at height h
// (x/simulation/simulate.go::SimulateFromSeedX). A transaction at the last height of a phase would then be
// accepted by its handler and land after the EndBlocker that closes the phase, which no real block allows.
// The pipeline therefore never books a seal at the commit end, nor a reveal at the reveal end.

// Operation names, the keys of the Tally.
const (
	OpCreateMiner    = "create_miner"
	OpDeclareJudge   = "declare_judge"
	OpOpenJob        = "open_job"
	OpCommit         = "create_commit"
	OpSettleSemantic = "settle_semantic"
	OpSettlePay      = "settle_pay"
	OpFinalizeJob    = "finalize_job"
	OpDispute        = "dispute_verdict"
	OpSeal           = "seal_verdict"
	OpReveal         = "reveal_verdict"
	OpAdjudicate     = "adjudicate_dispute"
	OpAddStake       = "add_stake"
	OpUnbondStake    = "unbond_stake"
)

// Ops lists every operation name, in the order the report prints them.
var Ops = []string{
	OpCreateMiner, OpDeclareJudge, OpOpenJob, OpCommit, OpSettleSemantic, OpSettlePay, OpFinalizeJob,
	OpDispute, OpSeal, OpReveal, OpAdjudicate, OpAddStake, OpUnbondStake,
}

// Expected refusals, each the text of the handler refusal it matches. A refusal that matches none of the
// operation's list stops the simulation.
const (
	// msg_server_finalize_job.go::FinalizeJob refuses every call while verification_mode != 0.
	refusalFinalizeOptimistic = "finalize-job is disabled in optimistic mode"
	// msg_server_settle_pay.go::SettlePay refuses a job that holds the escrow OpenJob took, and OpenJob
	// takes one for every job, the model's min_job_fee being above 0 (job_models.go::jobModelsAt).
	refusalSettlePayEscrow = "still holds the escrow OpenJob took"
	// msg_server_miner.go::CreateMiner, a stake below stake.go::requiredStake (the open phase is over).
	refusalRequiredStake = "< required stake"
	// registration_cap.go::admitRegistration, the window is full.
	refusalRegistrationCap = "registration cap reached"
	// stake.go::nashCovered, no miner the draw could take covers the fee over its open jobs.
	refusalNash = "fee too high for the optimistic Nash equilibrium"
	// pool_freeze.go::enoughEligibleMinersToVerify, the pool the job would freeze is too small.
	refusalPool = "job refused:"
	// stake_queue.go::enqueueUnbonding, stake.max_unbonding_entries reached.
	refusalUnbondingEntries = "unbonding entries (stake.max_unbonding_entries)"
	// msg_server_adjudicate.go::AdjudicateDispute, in the order it refuses.
	refusalDisputeWindow = "re-adjudication window has not elapsed"
	refusalStillVoting   = "is still voting"
	// Since G154 the redo jury is tallied like the audit jury: one participation floor for both, no redo quorum.
	refusalBelowFloor     = "juries below the participation floor"
	refusalAlreadyDecided = "dispute already resolved"
	refusalBelowBar       = "verdicts below the relative bar"
)

// clientGas is the gas of a transaction a client pays for. The simulation delivers every transaction
// with a zero fee, which DeliverTx accepts: app/ante.go::validatorMinGasPriceFee reads the minimum gas
// price in CheckTx only.
const clientGas = 10_000_000

// Outcome counts the transactions of one operation: delivered, refused for an expected reason (by
// reason), and not attempted for want of a reachable state (by reason).
type Outcome struct {
	Delivered int
	Refused   map[string]int
	Skipped   map[string]int
}

// RefusedTotal is the number of expected refusals of every reason.
func (o Outcome) RefusedTotal() int {
	n := 0
	for _, v := range o.Refused {
		n += v
	}
	return n
}

// Tally holds the Outcome of every operation.
type Tally struct{ ops map[string]*Outcome }

func (t *Tally) of(op string) *Outcome {
	o, ok := t.ops[op]
	if !ok {
		o = &Outcome{Refused: map[string]int{}, Skipped: map[string]int{}}
		t.ops[op] = o
	}
	return o
}

// Get returns the Outcome of op, the zero Outcome when op never ran.
func (t *Tally) Get(op string) Outcome {
	if o, ok := t.ops[op]; ok {
		return *o
	}
	return Outcome{}
}

// String prints one line per operation, reasons sorted.
func (t *Tally) String() string {
	var b strings.Builder
	for _, op := range Ops {
		o := t.Get(op)
		fmt.Fprintf(&b, "%s delivered=%d refused=%s skipped=%s\n", op, o.Delivered, sortedCounts(o.Refused), sortedCounts(o.Skipped))
	}
	return b.String()
}

func sortedCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%q:%d", k, m[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// Adjudication is an AdjudicateDispute the chain accepted: the height it ran at and the dispute height
// of its job, which app/jobs_sim_test.go checks against dispute_window.
type Adjudication struct {
	JobId                 string
	Height, DisputeHeight int64
}

// Pipeline holds what the operations share within one simulation run. It is built for one run and read
// by the test afterwards; nothing in it is iterated in map order where the order reaches the chain.
type Pipeline struct {
	ak         types.AuthKeeper
	bk         types.BankKeeper
	k          keeper.Keeper
	mr         types.ModelRegistryKeeper
	txGen      client.TxConfig
	seed       int64
	workModels []string

	Tally *Tally
	// Seeds counts the heights the seam planted a decentralized seed for, Outages the heights it left
	// without one on purpose (seedOutageBps).
	Seeds, Outages int
	// Rounds counts the audit juries seen in a replacement round (audit_round.go::closeCommitPhase).
	Rounds int
	// CountedReveals counts the reveals delivered with a vote that counts (types.VoteCounts): the seats
	// judge_pay.go::noteJudgeSeat counts in JudgeSeatUnits unless judge_pay_mode is off.
	CountedReveals uint64
	// SeatedStakeMoves counts the stake operations delivered for a miner seated on an open sealed jury.
	SeatedStakeMoves int
	// Adjudications lists the AdjudicateDispute the chain accepted; InWindowAttempts counts the ones tried
	// inside dispute_window, which the chain must refuse.
	Adjudications    []Adjudication
	InWindowAttempts int
	// AppHashes is the app hash of every committed block the seam saw, in height order.
	AppHashes [][]byte
	// Bonded is, per miner, the stake its delivered CreateMiner and AddStake bonded: the only coins a
	// stake may rise by besides the held pay that matures into it (keeper/held_pay.go::matureHeldIntoStake).
	Bonded map[string]uint64

	results hash.Hash
	seamOn  bool
	jobs    []string
	juries  []string
	// heavyMuted says that an audit jury that may still open a replacement round was summoned with many mute
	// seats; the first one always is, so that a run reaches closeCommitPhase's replacement whatever its draws.
	heavyMuted bool
}

// NewPipeline returns the pipeline of one run. workModels are the ids of the work models a job may name
// (the text and image models of the registry genesis); seed is the simulation seed, from which the seam
// derives the decentralized seeds.
func NewPipeline(ak types.AuthKeeper, bk types.BankKeeper, k keeper.Keeper, mr types.ModelRegistryKeeper,
	txGen client.TxConfig, seed int64, workModels []string,
) *Pipeline {
	return &Pipeline{
		ak: ak, bk: bk, k: k, mr: mr, txGen: txGen, seed: seed,
		workModels: append([]string(nil), workModels...),
		Tally:      &Tally{ops: map[string]*Outcome{}},
		Bonded:     map[string]uint64{},
		results:    sha256.New(),
	}
}

// ResultsDigest is the sha256 of every delivery the run made, in order: the operation, the signer's
// message, the gas used, the result data and events, or the refusal. Two runs of one seed give the same
// digest, as they give the same app hash.
func (p *Pipeline) ResultsDigest() []byte { return p.results.Sum(nil) }

// Jobs returns the jobs the run opened, in opening order.
func (p *Pipeline) Jobs() []string { return append([]string(nil), p.jobs...) }

// WeightedOperations are the standard operations of the pipeline; the others are FutureOperations they
// book. The first standard operation that runs starts the seed seam.
func (p *Pipeline) WeightedOperations() []simtypes.WeightedOperation {
	return []simtypes.WeightedOperation{
		simulation.NewWeightedOperation(40, p.standard(p.createMiner)),
		simulation.NewWeightedOperation(30, p.standard(p.declareJudge)),
		simulation.NewWeightedOperation(30, p.standard(p.openJob)),
		simulation.NewWeightedOperation(4, p.standard(p.disputeAny)),
		simulation.NewWeightedOperation(6, p.standard(p.addStake)),
		simulation.NewWeightedOperation(6, p.standard(p.unbondStake)),
		simulation.NewWeightedOperation(2, p.standard(p.finalizeJob)),
		simulation.NewWeightedOperation(2, p.standard(p.settlePay)),
	}
}

// Seed seam.
//
// The SDK simulation sends no vote extensions, so the PreBlocker never writes a decentralized seed
// (app/vote_extensions.go), and under committee_seed_source = 1 every draw is deferred: the reveal by
// abci.go (auditDeferStride), the audit lottery by audit_sampling.go::runOptimisticAudit, the replacement
// round by audit_round.go::closeCommitPhase. The seam writes, at the end of each block, the seed of the
// next one, with what the PreBlocker writes beside it (contributors at the governed floor, full
// contributor power), as app/sanction_replay_test.go::sanctionBlockAt does before each block. The seed is
// a hash of the simulation seed and the height, so a run replays. In seedOutageBps of the blocks it writes
// nothing, which keeps the deferral paths in the run.
const seedOutageBps = 300

func (p *Pipeline) plantSeed(r *rand.Rand, ctx sdk.Context, height int64) error {
	if r.Intn(10000) < seedOutageBps {
		p.Outages++
		return nil
	}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte("dendra/jobs-simulation/seed|" + strconv.FormatInt(p.seed, 10) + "|" + strconv.FormatInt(height, 10)))
	if err := p.k.SetDecentralizedSeed(ctx, height, sum[:]); err != nil {
		return err
	}
	if err := p.k.SetDecentralizedSeedContributors(ctx, height, max(params.CommitteeMinVrfContributors, 1)); err != nil {
		return err
	}
	if err := p.k.SetDecentralizedSeedContributorPower(ctx, height, 10000); err != nil {
		return err
	}
	p.Seeds++
	return nil
}

func (p *Pipeline) seam() simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, _ []simtypes.Account, _ string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		p.AppHashes = append(p.AppHashes, append([]byte(nil), app.LastCommitID().Hash...))
		next := ctx.BlockHeight() + 1
		if err := p.plantSeed(r, ctx, next); err != nil {
			return simtypes.NoOpMsg(types.ModuleName, "seed_seam", "seed not written"), nil, err
		}
		return simtypes.NoOpMsg(types.ModuleName, "seed_seam", "seed of the next block"),
			[]simtypes.FutureOperation{{BlockHeight: int(next), Op: p.seam()}}, nil
	}
}

// standard starts the seam on the first standard operation, then runs op.
func (p *Pipeline) standard(op simtypes.Operation) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		var started []simtypes.FutureOperation
		if !p.seamOn {
			p.seamOn = true
			next := ctx.BlockHeight() + 1
			if err := p.plantSeed(r, ctx, next); err != nil {
				return simtypes.NoOpMsg(types.ModuleName, "seed_seam", "seed not written"), nil, err
			}
			started = []simtypes.FutureOperation{{BlockHeight: int(next), Op: p.seam()}}
		}
		msg, future, err := op(r, app, ctx, accs, chainID)
		return msg, append(future, started...), err
	}
}

// Delivery.

// deliver signs msg for `from` with a zero fee and delivers it. refusal is the handler's or the ante's
// answer; err is a transaction the simulation could not even build.
func (p *Pipeline) deliver(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, chainID, op string, from simtypes.Account, msg sdk.Msg, gas uint64) (refusal, err error) {
	acc := p.ak.GetAccount(ctx, from.Address)
	if acc == nil {
		return nil, fmt.Errorf("%s: signer %s has no account", op, from.Address)
	}
	tx, err := simtestutil.GenSignedMockTx(r, p.txGen, []sdk.Msg{msg}, sdk.NewCoins(), gas, chainID,
		[]uint64{acc.GetAccountNumber()}, []uint64{acc.GetSequence()}, from.PrivKey)
	if err != nil {
		return nil, fmt.Errorf("%s: sign %s: %w", op, sdk.MsgTypeURL(msg), err)
	}
	gasInfo, res, refusal := app.SimDeliver(p.txGen.TxEncoder(), tx)
	p.fold(op, ctx.BlockHeight(), gasInfo.GasUsed, res, refusal)
	return refusal, nil
}

func (p *Pipeline) fold(op string, height int64, gasUsed uint64, res *sdk.Result, refusal error) {
	var n [8]byte
	p.results.Write([]byte(op))
	binary.BigEndian.PutUint64(n[:], nonNegative(height))
	p.results.Write(n[:])
	binary.BigEndian.PutUint64(n[:], gasUsed)
	p.results.Write(n[:])
	if refusal != nil {
		p.results.Write([]byte("refused|" + refusal.Error()))
		return
	}
	if res != nil {
		p.results.Write(res.Data)
		for _, e := range res.Events {
			p.results.Write([]byte(e.Type))
			for _, a := range e.Attributes {
				p.results.Write([]byte(a.Key + "=" + a.Value))
			}
		}
	}
}

// result turns a delivery into the operation's answer: delivered, refused for one of the expected
// reasons, or an error that stops the simulation.
func (p *Pipeline) result(op string, msg sdk.Msg, refusal error, expected []string, future []simtypes.FutureOperation,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	o := p.Tally.of(op)
	if refusal == nil {
		o.Delivered++
		return simtypes.NewOperationMsg(msg, true, ""), future, nil
	}
	for _, e := range expected {
		if strings.Contains(refusal.Error(), e) {
			o.Refused[e]++
			return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "refused: "+e), nil, nil
		}
	}
	return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "unexpected refusal"), nil,
		fmt.Errorf("%s: %s refused for an unexpected reason: %w", op, sdk.MsgTypeURL(msg), refusal)
}

// skip is an operation with no reachable state to aim at: a NoOpMsg, counted by reason.
func (p *Pipeline) skip(op string, msg sdk.Msg, why string) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	p.Tally.of(op).Skipped[why]++
	return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), why), nil, nil
}

func fail(msg sdk.Msg, err error) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "chain state unreadable"), nil, err
}

// workGas is the gas of a miner's work transaction: free_tx_max_gas, the most a free work transaction may
// ask (keeper/free_work.go::FreeWork), or clientGas when the free work is off.
func workGas(params types.Params) uint64 {
	if params.FreeTxMaxGas > 0 {
		return params.FreeTxMaxGas
	}
	return clientGas
}

// Reads.

func (p *Pipeline) account(accs []simtypes.Account, bech32 string) (simtypes.Account, bool) {
	bz, err := p.ak.AddressCodec().StringToBytes(bech32)
	if err != nil {
		return simtypes.Account{}, false
	}
	return simtypes.FindAccount(accs, sdk.AccAddress(bz))
}

// funded draws an account that can spend amount udndr, starting from a random one.
func (p *Pipeline) funded(r *rand.Rand, ctx sdk.Context, accs []simtypes.Account, amount uint64) (simtypes.Account, bool) {
	start := r.Intn(len(accs))
	for i := range accs {
		a := accs[(start+i)%len(accs)]
		if p.bk.SpendableCoins(ctx, a.Address).AmountOf("udndr").Uint64() >= amount {
			return a, true
		}
	}
	return simtypes.Account{}, false
}

func (p *Pipeline) members(ctx sdk.Context, juryKey string) ([]string, error) {
	raw, err := p.k.AuditCommittee.Get(ctx, juryKey)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range strings.Split(raw, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out, nil
}

// servedModels is the list a miner declares: every work model of the genesis still declarable, and the
// judge and the embedder in force.
func (p *Pipeline) servedModels(ctx sdk.Context) []string {
	h := ctx.BlockHeight()
	var ids []string
	for _, id := range p.workModels {
		if p.mr.Declarable(ctx, id, h) {
			ids = append(ids, id)
		}
	}
	for _, kind := range []modelregistrytypes.ModelKind{modelregistrytypes.ModelKind_MODEL_KIND_JUDGE, modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING} {
		if m, ok := p.mr.CurrentOfKind(ctx, kind, h); ok {
			ids = append(ids, m.Id)
		}
	}
	return ids
}

// cheats says whether the primary of job answers falsely: a quarter of the jobs, fixed by the seed and the
// job so that its audit jury and its re-adjudication jury judge the same truth.
func (p *Pipeline) cheats(job string) bool {
	sum := sha256.Sum256([]byte("dendra/jobs-simulation/truth|" + strconv.FormatInt(p.seed, 10) + "|" + job))
	return sum[0] < 64
}

// salt is the salt a seat seals with, kept from the seal to the reveal through the FutureOperation.
func (p *Pipeline) salt(juryKey, mid string, round uint64) string {
	sum := sha256.Sum256([]byte("dendra/jobs-simulation/salt|" + strconv.FormatInt(p.seed, 10) + "|" + juryKey + "|" + mid + "|" + strconv.FormatUint(round, 10)))
	return hex.EncodeToString(sum[:])
}

// vote is a seat's vote: the truth of the job most of the time, sometimes the other side, sometimes an
// abstention.
func (p *Pipeline) vote(r *rand.Rand, job string) types.VerdictVote {
	truth, other := types.VerdictVote_VERDICT_VOTE_VALID, types.VerdictVote_VERDICT_VOTE_INVALID
	if p.cheats(job) {
		truth, other = other, truth
	}
	switch n := r.Intn(100); {
	case n < 90:
		return truth
	case n < 94:
		return other
	default:
		return types.VerdictVote_VERDICT_VOTE_ABSTAIN
	}
}

// inFlight is whether a job the pipeline opened still has a step to come: not resolved, and either not
// paid, still held, or disputed.
func (p *Pipeline) inFlight(ctx sdk.Context, job types.Job) bool {
	if strings.Contains(job.State, "resolved") {
		return false
	}
	if !strings.Contains(job.State, "paid") || strings.Contains(job.State, "disputed") {
		return true
	}
	held, err := p.k.HeldFee.Has(ctx, job.JobId)
	return err != nil || held
}

// maxInFlight bounds the jobs in flight, so that a run spends its blocks on lifecycles rather than on
// an ever longer queue of juries.
const maxInFlight = 10

// Miners.

// The miner pool the simulation aims at: minerPoolBase miners, and one more every minerPoolGrowth blocks.
const (
	minerPoolBase   = 24
	minerPoolGrowth = 10
)

func (p *Pipeline) createMiner(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgCreateMiner{}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return fail(msg, err)
	}
	// The pool grows with the chain rather than all at once, so that registrations still come once the
	// open phase is over, when a stake below min_stake is refused.
	miners := 0
	if err := p.k.Miner.Walk(ctx, nil, func(string, types.Miner) (bool, error) {
		miners++
		return false, nil
	}); err != nil {
		return fail(msg, err)
	}
	if int64(miners) >= minerPoolBase+ctx.BlockHeight()/minerPoolGrowth {
		return p.skip(OpCreateMiner, msg, "pool at its size for the height")
	}
	start := r.Intn(len(accs))
	var from simtypes.Account
	id := ""
	for i := range accs {
		a := accs[(start+i)%len(accs)]
		mid, err := types.DeriveMinerID(a.Address.Bytes())
		if err != nil {
			return fail(msg, err)
		}
		has, err := p.k.Miner.Has(ctx, mid)
		if err != nil {
			return fail(msg, err)
		}
		if !has {
			from, id = a, mid
			break
		}
	}
	if id == "" {
		return p.skip(OpCreateMiner, msg, "every account runs a miner")
	}
	// Most miners bond min_stake, the jury floor of the open phase; some bond more; some bond nothing,
	// which the open phase admits (entry_stake_udndr) and refuses once it is over.
	stake := params.MinStake
	switch n := r.Intn(100); {
	case n < 15:
		stake = 0
	case n < 30:
		stake = params.MinStake + nonNegative(r.Int63n(signed(params.MinStake)+1))
	}
	if p.bk.SpendableCoins(ctx, from.Address).AmountOf("udndr").Uint64() < stake {
		return p.skip(OpCreateMiner, msg, "bond not fundable")
	}
	enc := sha256.Sum256(append([]byte("dendra/jobs-simulation/enc|"), from.Address.Bytes()...))
	addr := from.Address.String()
	msg = &types.MsgCreateMiner{
		Creator: addr, MinerId: id, Operator: addr, Stake: stake,
		EncPubkey: hex.EncodeToString(enc[:]), ServedModels: p.servedModels(ctx),
	}
	refusal, err := p.deliver(r, app, ctx, chainID, OpCreateMiner, from, msg, clientGas)
	if err != nil {
		return fail(msg, err)
	}
	if refusal == nil {
		p.Bonded[id] += stake
	}
	return p.result(OpCreateMiner, msg, refusal, []string{refusalRequiredStake, refusalRegistrationCap}, nil)
}

func (p *Pipeline) declareJudge(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgDeclareJudge{}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return fail(msg, err)
	}
	var ids []string
	if err := p.k.Miner.Walk(ctx, nil, func(id string, _ types.Miner) (bool, error) {
		ids = append(ids, id)
		return false, nil
	}); err != nil {
		return fail(msg, err)
	}
	if len(ids) == 0 {
		return p.skip(OpDeclareJudge, msg, "no miner")
	}
	start := r.Intn(len(ids))
	for i := range ids {
		id := ids[(start+i)%len(ids)]
		judge, err := p.k.MinerJudge.Has(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		if judge {
			continue
		}
		m, err := p.k.Miner.Get(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		from, ok := p.account(accs, m.Operator)
		if !ok {
			continue
		}
		// One miner in ten stays out of the jury pool: a primary that never judges.
		if sum := sha256.Sum256([]byte("dendra/jobs-simulation/judge|" + id)); sum[0] < 26 {
			continue
		}
		msg = &types.MsgDeclareJudge{Creator: m.Operator, MinerId: id, Judge: true}
		refusal, err := p.deliver(r, app, ctx, chainID, OpDeclareJudge, from, msg, workGas(params))
		if err != nil {
			return fail(msg, err)
		}
		return p.result(OpDeclareJudge, msg, refusal, nil, nil)
	}
	return p.skip(OpDeclareJudge, msg, "every miner that judges has declared")
}

// Jobs.

func (p *Pipeline) openJob(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgOpenJob{}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return fail(msg, err)
	}
	live := 0
	for _, id := range p.jobs {
		job, err := p.k.Job.Get(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		if p.inFlight(ctx, job) {
			live++
		}
	}
	if live >= maxInFlight {
		return p.skip(OpOpenJob, msg, "jobs in flight at the bound")
	}
	h := ctx.BlockHeight()
	var model modelregistrytypes.Model
	found := false
	for _, id := range p.workModels {
		// The pool anchor of a job opened at h is h-1 (pool_freeze.go::frozenPoolAnchor).
		if m, ok := p.mr.UsableForJob(ctx, id, h-1); ok {
			model, found = m, true
			break
		}
	}
	if !found {
		return p.skip(OpOpenJob, msg, "no work model usable")
	}
	floor := max(model.MinJobFeeUdndr, 1)
	fee := floor * nonNegative(int64(1+r.Intn(8)))
	if o := params.Stake; o != nil && o.NewcomerMaxFeeUdndr > 0 && r.Intn(10) == 0 {
		// A job above stake.newcomer_max_fee_udndr, which only a miner whose own stake covers it may take
		// (keeper/stake.go::nashCovered).
		fee = max(fee, o.NewcomerMaxFeeUdndr) + nonNegative(r.Int63n(signed(2*o.NewcomerMaxFeeUdndr)+1))
	}
	client, ok := p.funded(r, ctx, accs, fee)
	if !ok {
		return p.skip(OpOpenJob, msg, "no client can pay the fee")
	}
	id := "sj" + strconv.Itoa(len(p.jobs)) + "h" + strconv.FormatInt(h, 10)
	msg = &types.MsgOpenJob{Creator: client.Address.String(), JobId: id, Fee: fee, ModelId: model.Id}
	refusal, err := p.deliver(r, app, ctx, chainID, OpOpenJob, client, msg, clientGas)
	if err != nil {
		return fail(msg, err)
	}
	var future []simtypes.FutureOperation
	if refusal == nil {
		p.jobs = append(p.jobs, id)
		at := h + signed(max(params.CommitteeRevealDelay, 1))
		future = []simtypes.FutureOperation{{BlockHeight: int(at), Op: p.commit(id, 0)}}
	}
	return p.result(OpOpenJob, msg, refusal, []string{refusalNash, refusalPool}, future)
}

// commit anchors the primary's answer once the committee is revealed. A reveal deferred for want of a
// seed (abci.go, auditDeferStride) retries the next block.
func (p *Pipeline) commit(job string, attempt int) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgCreateCommit{}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		res, qErr := keeper.NewQueryServerImpl(p.k).AssignedCommittee(ctx, &types.QueryAssignedCommitteeRequest{JobId: job})
		if qErr != nil {
			if strings.Contains(qErr.Error(), "not revealed") && attempt < 200 {
				p.Tally.of(OpCommit).Skipped["committee not revealed yet"]++
				return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "committee not revealed yet"),
					[]simtypes.FutureOperation{{BlockHeight: int(ctx.BlockHeight() + 1), Op: p.commit(job, attempt+1)}}, nil
			}
			if strings.Contains(qErr.Error(), "no registered miner") {
				return p.skip(OpCommit, msg, "empty committee")
			}
			return fail(msg, qErr)
		}
		primary := res.Members[0]
		miner, err := p.k.Miner.Get(ctx, primary)
		if err != nil {
			return fail(msg, err)
		}
		from, ok := p.account(accs, miner.Operator)
		if !ok {
			return p.skip(OpCommit, msg, "primary operator outside the simulation")
		}
		if r.Intn(100) < 4 {
			// A silent primary: the job keeps its escrow until its expiry (job_expiry_blocks).
			return p.skip(OpCommit, msg, "primary stays silent")
		}
		j, err := p.k.Job.Get(ctx, job)
		if err != nil {
			return fail(msg, err)
		}
		model, ok := p.mr.GetModel(ctx, j.ModelId)
		if !ok {
			return fail(msg, fmt.Errorf("job %s names model %q, unknown to the registry", job, j.ModelId))
		}
		weights := ""
		for _, a := range model.Artifacts {
			if a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
				weights = a.Sha256
				break
			}
		}
		vec := make([]string, 8)
		for i := range vec {
			vec[i] = strconv.Itoa(r.Intn(2001) - 1000)
		}
		prompt := sha256.Sum256([]byte("dendra/jobs-simulation/prompt|" + job))
		// The answer hash of the simulated answer under the weights the commit names (F15); the chain checks its form.
		salt := sha256.Sum256([]byte("dendra/jobs-simulation/salt|" + job))
		answer := "simulated answer to " + job
		// G154: result_commit is the hash of the embedding under the parts and salt of the answer hash, never the
		// embedding (types/embedding_hash.go); the draw of the vector keeps the simulation's random sequence.
		embedding := types.EmbeddingHash(job, primary, weights, hex.EncodeToString(salt[:]), strings.Join(vec, ","))
		msg = &types.MsgCreateCommit{
			Creator: miner.Operator, JobId: job + "__" + primary,
			PromptCommit: hex.EncodeToString(prompt[:]), ResultCommit: embedding, Kind: "semantic",
			ModelId: j.ModelId, WeightsHash: weights, ConfigHash: model.Compute.Digest(),
			// An up-to-date kit declares the highest floor announced (keeper/kit_floor.go::kitFloorAt).
			KitVersion: max(params.MinKitVersion, params.NextMinKitVersion),
			AnswerHash: types.AnswerHash(job, primary, weights, hex.EncodeToString(salt[:]), []byte(answer)),
		}
		refusal, err := p.deliver(r, app, ctx, chainID, OpCommit, from, msg, workGas(params))
		if err != nil {
			return fail(msg, err)
		}
		future := []simtypes.FutureOperation{{BlockHeight: int(ctx.BlockHeight() + 1), Op: p.settleSemantic(job)}}
		return p.result(OpCommit, msg, refusal, nil, future)
	}
}

// settleSemantic settles the job on its primary's answer (msg_server_settle_semantic.go::settleOptimistic),
// which books the audit lottery for the next block.
func (p *Pipeline) settleSemantic(job string) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		from, _ := simtypes.RandomAcc(r, accs)
		msg := &types.MsgSettleSemantic{Creator: from.Address.String(), JobId: job}
		refusal, err := p.deliver(r, app, ctx, chainID, OpSettleSemantic, from, msg, clientGas)
		if err != nil {
			return fail(msg, err)
		}
		future := []simtypes.FutureOperation{{BlockHeight: int(ctx.BlockHeight() + 1), Op: p.summon(job, types.JuryKind_JURY_KIND_AUDIT)}}
		return p.result(OpSettleSemantic, msg, refusal, nil, future)
	}
}

// finalizeJob asks the k=3 finalization, which the optimistic mode refuses.
func (p *Pipeline) finalizeJob(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgFinalizeJob{}
	if len(p.jobs) == 0 {
		return p.skip(OpFinalizeJob, msg, "no job")
	}
	from, _ := simtypes.RandomAcc(r, accs)
	msg = &types.MsgFinalizeJob{Creator: from.Address.String(), JobId: p.jobs[r.Intn(len(p.jobs))]}
	refusal, err := p.deliver(r, app, ctx, chainID, OpFinalizeJob, from, msg, clientGas)
	if err != nil {
		return fail(msg, err)
	}
	return p.result(OpFinalizeJob, msg, refusal, []string{refusalFinalizeOptimistic}, nil)
}

// settlePay is a client paying its job's majority from its own wallet, which a job holding its escrow
// refuses.
func (p *Pipeline) settlePay(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgSettlePay{}
	if len(p.jobs) == 0 {
		return p.skip(OpSettlePay, msg, "no job")
	}
	start := r.Intn(len(p.jobs))
	for i := range p.jobs {
		job, err := p.k.Job.Get(ctx, p.jobs[(start+i)%len(p.jobs)])
		if err != nil {
			return fail(msg, err)
		}
		if strings.Contains(job.State, "paid") || strings.Contains(job.State, "settled") || strings.Contains(job.State, "refunded") || job.Fee == 0 {
			continue
		}
		from, ok := p.account(accs, job.Client)
		if !ok {
			continue
		}
		msg = &types.MsgSettlePay{Creator: job.Client, JobId: job.JobId, Amount: 1 + nonNegative(r.Int63n(signed(job.Fee)))}
		refusal, err := p.deliver(r, app, ctx, chainID, OpSettlePay, from, msg, clientGas)
		if err != nil {
			return fail(msg, err)
		}
		return p.result(OpSettlePay, msg, refusal, []string{refusalSettlePayEscrow}, nil)
	}
	return p.skip(OpSettlePay, msg, "no unpaid job")
}

// Juries.

// summon reads a jury once it is anchored and books, for each seat, the seal it makes inside the commit
// phase or its silence; for an audit jury that may be replaced, the watch of its round; and the
// adjudication attempts. A sampled job whose lottery is still pending is summoned again at its height; a
// job the lottery left alone may be disputed.
func (p *Pipeline) summon(job string, jury types.JuryKind) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgSealVerdict{}
		h := ctx.BlockHeight()
		key, _ := types.JuryKeyOf(job, jury)
		round, err := p.k.VerdictRounds.Get(ctx, key)
		if err != nil {
			if jury == types.JuryKind_JURY_KIND_REDO {
				return p.skip(OpSeal, msg, "no re-adjudication jury anchored")
			}
			j, jErr := p.k.Job.Get(ctx, job)
			if jErr != nil {
				return fail(msg, jErr)
			}
			if strings.Contains(j.State, "resolved") {
				return p.skip(OpSeal, msg, "job resolved before any jury")
			}
			pending := int64(0)
			if wErr := p.k.PendingAudit.Walk(ctx, nil, func(k collections.Pair[int64, string]) (bool, error) {
				if k.K2() == job {
					pending = k.K1()
					return true, nil
				}
				return false, nil
			}); wErr != nil {
				return fail(msg, wErr)
			}
			if pending > 0 {
				p.Tally.of(OpSeal).Skipped["audit lottery deferred"]++
				return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "audit lottery deferred"),
					[]simtypes.FutureOperation{{BlockHeight: int(max(pending, h+1)), Op: p.summon(job, jury)}}, nil
			}
			if strings.Contains(j.State, "disputed") {
				return p.skip(OpSeal, msg, "audit drawn below the jury floor")
			}
			// Not drawn: the job was released. A third of them are disputed.
			if r.Intn(3) == 0 {
				p.Tally.of(OpSeal).Skipped["not audited, dispute booked"]++
				return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "not audited, dispute booked"),
					[]simtypes.FutureOperation{{BlockHeight: int(h + 1 + int64(r.Intn(5))), Op: p.disputeJob(job)}}, nil
			}
			return p.skip(OpSeal, msg, "not audited")
		}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		p.juries = append(p.juries, key)
		// Three juries in ten leave many seats mute, below the bar of closeCommitPhase, so that a replacement
		// round opens; the others leave few. The first audit jury that may still be replaced always does: a
		// run watches few such juries (three in the mainnet run of seed 7), and three in ten alone left that
		// run without a replacement round.
		muteBps := 800
		if r.Intn(10) < 3 {
			muteBps = 4500
		}
		if jury == types.JuryKind_JURY_KIND_AUDIT && round.Round < round.MaxRounds && !p.heavyMuted {
			muteBps = 4500
		}
		if muteBps == 4500 && jury == types.JuryKind_JURY_KIND_AUDIT && round.Round < round.MaxRounds {
			p.heavyMuted = true
		}
		future, err := p.bookSeals(r, ctx, job, jury, round, muteBps)
		if err != nil {
			return fail(msg, err)
		}
		if jury == types.JuryKind_JURY_KIND_AUDIT && round.Round < round.MaxRounds {
			future = append(future, simtypes.FutureOperation{BlockHeight: int(round.CommitEnd), Op: p.watch(job, round.Round)})
		}
		future = append(future, p.bookAdjudication(r, ctx, params, job, jury, round)...)
		p.Tally.of(OpSeal).Skipped["jury summoned"]++
		return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "jury summoned"), future, nil
	}
}

// bookSeals books a seal for every seat of the jury that has not sealed, in (h, commit_end), each seat
// mute with probability muteBps.
func (p *Pipeline) bookSeals(r *rand.Rand, ctx sdk.Context, job string, jury types.JuryKind, round types.VerdictRound, muteBps int) ([]simtypes.FutureOperation, error) {
	h := ctx.BlockHeight()
	key, _ := types.JuryKeyOf(job, jury)
	seats, err := p.members(ctx, key)
	if err != nil {
		return nil, err
	}
	span := round.CommitEnd - 1 - h // heights h+1 .. commit_end-1
	if span < 1 {
		return nil, nil
	}
	var future []simtypes.FutureOperation
	for _, mid := range seats {
		sealed, err := p.k.VerdictSeals.Has(ctx, collections.Join(key, mid))
		if err != nil {
			return nil, err
		}
		if sealed {
			continue
		}
		if r.Intn(10000) < muteBps {
			p.Tally.of(OpSeal).Skipped["mute seat"]++
			continue
		}
		at := h + 1 + r.Int63n(span)
		future = append(future, simtypes.FutureOperation{BlockHeight: int(at), Op: p.seal(job, jury, mid, p.vote(r, job))})
	}
	return future, nil
}

// bookAdjudication books the AdjudicateDispute attempts of a jury: one in the middle of the reveal phase,
// when the reveals booked early are in; for a re-adjudication jury, one before dispute_window has elapsed.
func (p *Pipeline) bookAdjudication(r *rand.Rand, ctx sdk.Context, params types.Params, job string, jury types.JuryKind, round types.VerdictRound) []simtypes.FutureOperation {
	h := ctx.BlockHeight()
	mid := round.CommitEnd + signed(round.RevealBlocks)/2
	future := []simtypes.FutureOperation{{BlockHeight: int(max(mid, h+1)), Op: p.adjudicate(job)}}
	if jury == types.JuryKind_JURY_KIND_REDO && params.DisputeWindow > 1 {
		j, err := p.k.Job.Get(ctx, job)
		if err == nil {
			early := j.DisputeHeight + signed(params.DisputeWindow) - 1 - r.Int63n(signed(params.DisputeWindow)/2+1)
			if early > h {
				future = append(future, simtypes.FutureOperation{BlockHeight: int(early), Op: p.adjudicate(job)})
			}
		}
	}
	return future
}

// watch reads an audit jury's round after its commit end: when closeCommitPhase opened a replacement
// round, the seats that have not sealed seal in the new commit phase, and a new adjudication is booked.
func (p *Pipeline) watch(job string, seen uint64) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgSealVerdict{}
		round, err := p.k.VerdictRounds.Get(ctx, job)
		if err != nil {
			return p.skip(OpSeal, msg, "jury concluded before its round closed")
		}
		if round.Round <= seen {
			return p.skip(OpSeal, msg, "no replacement round")
		}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		p.Rounds++
		future, err := p.bookSeals(r, ctx, job, types.JuryKind_JURY_KIND_AUDIT, round, 500)
		if err != nil {
			return fail(msg, err)
		}
		if round.Round < round.MaxRounds {
			future = append(future, simtypes.FutureOperation{BlockHeight: int(round.CommitEnd), Op: p.watch(job, round.Round)})
		}
		future = append(future, p.bookAdjudication(r, ctx, params, job, types.JuryKind_JURY_KIND_AUDIT, round)...)
		p.Tally.of(OpSeal).Skipped["replacement round"]++
		return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "replacement round"), future, nil
	}
}

// seal seals a seat's vote with its salt, then books the reveal early in the reveal phase. One sealer in
// twenty-five never reveals.
func (p *Pipeline) seal(job string, jury types.JuryKind, mid string, vote types.VerdictVote) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgSealVerdict{}
		key, _ := types.JuryKeyOf(job, jury)
		round, err := p.k.VerdictRounds.Get(ctx, key)
		if err != nil {
			return p.skip(OpSeal, msg, "jury concluded")
		}
		h := ctx.BlockHeight()
		if h >= round.CommitEnd {
			return fail(msg, fmt.Errorf("seal of %s on %s booked at %d, past the commit phase ending at %d", mid, key, h, round.CommitEnd))
		}
		seats, err := p.members(ctx, key)
		if err != nil {
			return fail(msg, err)
		}
		if !contains(seats, mid) {
			return p.skip(OpSeal, msg, "seat replaced")
		}
		m, err := p.k.Miner.Get(ctx, mid)
		if err != nil {
			return p.skip(OpSeal, msg, "juror left")
		}
		from, ok := p.account(accs, m.Operator)
		if !ok {
			return p.skip(OpSeal, msg, "juror operator outside the simulation")
		}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		salt := p.salt(key, mid, round.Round)
		msg = &types.MsgSealVerdict{
			Creator: m.Operator, JobId: job, MinerId: mid, Jury: jury, Round: round.Round,
			Seal: types.SealOf(ctx.ChainID(), job, mid, jury, round.Round, vote, salt),
		}
		refusal, err := p.deliver(r, app, ctx, chainID, OpSeal, from, msg, workGas(params))
		if err != nil {
			return fail(msg, err)
		}
		var future []simtypes.FutureOperation
		if refusal == nil && r.Intn(25) != 0 {
			future = []simtypes.FutureOperation{{BlockHeight: int(revealHeight(r, round)), Op: p.reveal(job, jury, mid, round.Round, vote, salt)}}
		}
		return p.result(OpSeal, msg, refusal, nil, future)
	}
}

// revealHeight is a height in the first third of the reveal phase, never its last block.
func revealHeight(r *rand.Rand, round types.VerdictRound) int64 {
	span := max(signed(round.RevealBlocks)/3, 1)
	return round.CommitEnd + 1 + r.Int63n(span)
}

// reveal opens a seal with the vote and salt the seal was made of. A replacement round moved the reveal
// phase since the seal was booked: the reveal follows it.
func (p *Pipeline) reveal(job string, jury types.JuryKind, mid string, sealRound uint64, vote types.VerdictVote, salt string) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgRevealVerdict{}
		key, _ := types.JuryKeyOf(job, jury)
		round, err := p.k.VerdictRounds.Get(ctx, key)
		if err != nil {
			return p.skip(OpReveal, msg, "jury concluded")
		}
		h := ctx.BlockHeight()
		if h <= round.CommitEnd {
			p.Tally.of(OpReveal).Skipped["reveal phase moved"]++
			return simtypes.NoOpMsg(types.ModuleName, sdk.MsgTypeURL(msg), "reveal phase moved"),
				[]simtypes.FutureOperation{{BlockHeight: int(revealHeight(r, round)), Op: p.reveal(job, jury, mid, sealRound, vote, salt)}}, nil
		}
		if h >= round.RevealEnd {
			return fail(msg, fmt.Errorf("reveal of %s on %s booked at %d, at or past the reveal end %d", mid, key, h, round.RevealEnd))
		}
		m, err := p.k.Miner.Get(ctx, mid)
		if err != nil {
			return p.skip(OpReveal, msg, "juror left")
		}
		from, ok := p.account(accs, m.Operator)
		if !ok {
			return p.skip(OpReveal, msg, "juror operator outside the simulation")
		}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		msg = &types.MsgRevealVerdict{Creator: m.Operator, JobId: job, MinerId: mid, Jury: jury, Round: sealRound, Vote: vote, Salt: salt}
		refusal, err := p.deliver(r, app, ctx, chainID, OpReveal, from, msg, workGas(params))
		if err != nil {
			return fail(msg, err)
		}
		if refusal == nil && types.VoteCounts(vote) {
			p.CountedReveals++
		}
		return p.result(OpReveal, msg, refusal, nil, nil)
	}
}

// Disputes.

func (p *Pipeline) disputeAny(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgDisputeVerdict{}
	if len(p.jobs) == 0 {
		return p.skip(OpDispute, msg, "no job")
	}
	start := r.Intn(len(p.jobs))
	for i := range p.jobs {
		id := p.jobs[(start+i)%len(p.jobs)]
		job, err := p.k.Job.Get(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		if disputable(job) {
			return p.disputeJob(id)(r, app, ctx, accs, chainID)
		}
	}
	return p.skip(OpDispute, msg, "no disputable job")
}

// disputable is the state DisputeVerdict accepts (msg_server_dispute.go): paid, neither disputed nor
// resolved.
func disputable(job types.Job) bool {
	return (strings.Contains(job.State, "paid") || strings.Contains(job.State, "settled")) &&
		!strings.Contains(job.State, "disputed") && !strings.Contains(job.State, "resolved")
}

func (p *Pipeline) disputeJob(id string) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgDisputeVerdict{}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		job, err := p.k.Job.Get(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		if !disputable(job) {
			return p.skip(OpDispute, msg, "job no longer disputable")
		}
		from, ok := p.funded(r, ctx, accs, params.DisputeBond)
		if !ok {
			return p.skip(OpDispute, msg, "no account can post the bond")
		}
		msg = &types.MsgDisputeVerdict{Creator: from.Address.String(), JobId: id}
		refusal, err := p.deliver(r, app, ctx, chainID, OpDispute, from, msg, clientGas)
		if err != nil {
			return fail(msg, err)
		}
		future := []simtypes.FutureOperation{{BlockHeight: int(ctx.BlockHeight() + 1), Op: p.summon(id, types.JuryKind_JURY_KIND_REDO)}}
		return p.result(OpDispute, msg, refusal, nil, future)
	}
}

// adjudicate asks AdjudicateDispute on a job under a jury. Inside dispute_window the handler refuses
// whatever the juries say (keeper/msg_server_adjudicate.go::AdjudicateDispute, the window check comes
// before the juries are read): there the window is the only refusal expected, and an acceptance stops the
// simulation. Outside it the window refusal is the one not expected.
func (p *Pipeline) adjudicate(id string) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
	) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg := &types.MsgAdjudicateDispute{}
		params, err := p.k.Params.Get(ctx)
		if err != nil {
			return fail(msg, err)
		}
		job, err := p.k.Job.Get(ctx, id)
		if err != nil {
			return fail(msg, err)
		}
		from, _ := simtypes.RandomAcc(r, accs)
		msg = &types.MsgAdjudicateDispute{Creator: from.Address.String(), JobId: id}
		refusal, err := p.deliver(r, app, ctx, chainID, OpAdjudicate, from, msg, clientGas)
		if err != nil {
			return fail(msg, err)
		}
		h := ctx.BlockHeight()
		inWindow := params.DisputeWindow > 0 && h < job.DisputeHeight+signed(params.DisputeWindow)
		if inWindow {
			if refusal == nil {
				return fail(msg, fmt.Errorf("adjudication of %s accepted at %d, inside the dispute window opened at %d for %d blocks",
					id, h, job.DisputeHeight, params.DisputeWindow))
			}
			p.InWindowAttempts++
			return p.result(OpAdjudicate, msg, refusal, []string{refusalDisputeWindow}, nil)
		}
		if refusal == nil {
			p.Adjudications = append(p.Adjudications, Adjudication{JobId: id, Height: h, DisputeHeight: job.DisputeHeight})
		}
		return p.result(OpAdjudicate, msg, refusal,
			[]string{refusalStillVoting, refusalBelowFloor, refusalAlreadyDecided, refusalBelowBar}, nil)
	}
}

// Stake.

// stakeTarget draws a miner whose creator is a simulation account, a seat of an open sealed jury when
// there is one, with ok() deciding which miners qualify. seated reports which kind it found.
func (p *Pipeline) stakeTarget(r *rand.Rand, ctx sdk.Context, accs []simtypes.Account, ok func(types.Miner) bool) (m types.Miner, from simtypes.Account, seated, found bool, err error) {
	try := func(id string) bool {
		got, gErr := p.k.Miner.Get(ctx, id)
		if gErr != nil || !ok(got) {
			return false
		}
		a, has := p.account(accs, got.Creator)
		if !has {
			return false
		}
		m, from = got, a
		return true
	}
	if n := len(p.juries); n > 0 {
		start := r.Intn(n)
		for i := 0; i < n; i++ {
			key := p.juries[(start+i)%n]
			open, hErr := p.k.VerdictRounds.Has(ctx, key)
			if hErr != nil {
				return m, from, false, false, hErr
			}
			if !open {
				continue
			}
			seats, sErr := p.members(ctx, key)
			if sErr != nil {
				continue
			}
			if len(seats) == 0 {
				continue
			}
			off := r.Intn(len(seats))
			for j := range seats {
				if try(seats[(off+j)%len(seats)]) {
					return m, from, true, true, nil
				}
			}
		}
	}
	var ids []string
	if wErr := p.k.Miner.Walk(ctx, nil, func(id string, _ types.Miner) (bool, error) {
		ids = append(ids, id)
		return false, nil
	}); wErr != nil {
		return m, from, false, false, wErr
	}
	if len(ids) == 0 {
		return m, from, false, false, nil
	}
	off := r.Intn(len(ids))
	for j := range ids {
		if try(ids[(off+j)%len(ids)]) {
			return m, from, false, true, nil
		}
	}
	return m, from, false, false, nil
}

func (p *Pipeline) addStake(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgAddStake{}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return fail(msg, err)
	}
	amount := max(params.MinStake/10, 1) * nonNegative(int64(1+r.Intn(5)))
	m, from, seated, found, err := p.stakeTarget(r, ctx, accs, func(types.Miner) bool { return true })
	if err != nil {
		return fail(msg, err)
	}
	if !found {
		return p.skip(OpAddStake, msg, "no miner")
	}
	if p.bk.SpendableCoins(ctx, from.Address).AmountOf("udndr").Uint64() < amount {
		return p.skip(OpAddStake, msg, "creator cannot fund the stake")
	}
	msg = &types.MsgAddStake{Creator: m.Creator, MinerId: m.MinerId, Amount: amount}
	refusal, err := p.deliver(r, app, ctx, chainID, OpAddStake, from, msg, clientGas)
	if err != nil {
		return fail(msg, err)
	}
	if refusal == nil {
		p.Bonded[m.MinerId] += amount
	}
	if refusal == nil && seated {
		p.SeatedStakeMoves++
	}
	return p.result(OpAddStake, msg, refusal, nil, nil)
}

// unbondStake withdraws part of the stake above min_stake, so that a seated juror keeps the jury floor.
func (p *Pipeline) unbondStake(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accs []simtypes.Account, chainID string,
) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
	msg := &types.MsgUnbondStake{}
	params, err := p.k.Params.Get(ctx)
	if err != nil {
		return fail(msg, err)
	}
	m, from, seated, found, err := p.stakeTarget(r, ctx, accs, func(m types.Miner) bool { return m.Stake > params.MinStake })
	if err != nil {
		return fail(msg, err)
	}
	if !found {
		return p.skip(OpUnbondStake, msg, "no miner above min_stake")
	}
	amount := 1 + nonNegative(r.Int63n(signed(m.Stake-params.MinStake)))
	msg = &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: amount}
	refusal, err := p.deliver(r, app, ctx, chainID, OpUnbondStake, from, msg, clientGas)
	if err != nil {
		return fail(msg, err)
	}
	if refusal == nil && seated {
		p.SeatedStakeMoves++
	}
	return p.result(OpUnbondStake, msg, refusal, []string{refusalUnbondingEntries}, nil)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// nonNegative converts a draw or a height that cannot be negative; a negative value is a driver
// bug, and it stops the run rather than wrapping into a huge amount.
func nonNegative(v int64) uint64 {
	if v < 0 {
		panic(fmt.Sprintf("jobs simulation: negative value %d", v))
	}
	return uint64(v)
}

// signed converts a parameter or an amount that the genesis keeps far below 2^63; a larger value
// stops the run rather than wrapping into a negative draw bound.
func signed(v uint64) int64 {
	if v > math.MaxInt64 {
		panic(fmt.Sprintf("jobs simulation: %d does not fit an int64", v))
	}
	return int64(v)
}
