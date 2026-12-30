package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// One question, from this device to a miner and back, paid from the device's own key.
//
// Order, and what each step costs if the run stops after it:
//
//  1. read the network, the node, the prices, the balance        nothing spent
//  2. simulate and sign open-job; broadcast                      the escrow is locked at inclusion
//  3. read the committee the chain drew; read each member's      the escrow is locked, nothing sent
//     encryption key as the miner anchored it on chain
//  4. seal the prompts, save the sessions, then deposit at the relay
//  5. read the answers, open them (AES-GCM under the session key)
//  6. check each answering miner's commitment on chain           an answer without one is not used
//  7. settle (only when an answer was verified); read the job back
//
// The escrow is paid whole to the committee at settlement. The bound the user gave (--max-dndr) is one
// budget: the escrow plus every fee of every transaction, the settlement attempts included. Each
// signature is given what is left of it and refuses to sign beyond (signAndSend), the opening keeps
// back the fee of one settlement, and the balance must cover the escrow plus the worst fees that
// budget allows. A broadcast whose reply is lost is looked for by its hash and recorded in the
// journal before it is sent, and a new opening waits until the fate of the earlier one is read.

const (
	settleThresholdBps = 7000 // the gateway's threshold: the share of members that must agree
	maxSettleTries     = 3
	openTxWait         = 60 * time.Second
	// openTimeoutBlocks is how many blocks past the height read an open-job stays valid: the
	// transaction carries that timeout height, which the chain's ante handler enforces, so past it
	// the opening can no longer be included, whoever holds it. 2000 blocks is about 2 h 45 at the
	// chain's 5 s cadence (timeout_commit, app/unbonding_floor.go): far more than the few blocks an
	// honest inclusion takes, short enough that a lost opening frees the account the same evening.
	openTimeoutBlocks = 2000
)

// errOverBudget is a transaction the client will not sign because its fee would pass what is left
// of the bound the user gave.
var errOverBudget = errors.New("the fee is above what is left of --max-dndr")

// errOpenFailedInBlock is an open-job that was included and failed: its fee was paid, nothing is escrowed.
var errOpenFailedInBlock = errors.New("open-job failed in its block")

// options are the user's choices; every duration has a default in defaultOptions.
type options struct {
	Prompt        string
	Model         string
	MaxTokens     int64
	MaxCost       uint64 // udndr the whole question may cost
	Fee           uint64 // udndr, only where the chain publishes no model price
	CommitteeK    int
	GasPrice      string // overrides the node's minimum gas price
	CommitteeWait time.Duration
	AnswerWait    time.Duration
	CommitWait    time.Duration
	TxWait        time.Duration
	Poll          time.Duration
	RawOutput     bool
}

func defaultOptions() options {
	return options{
		MaxTokens: defaultMaxTokens, CommitteeK: defaultCommitteeK,
		CommitteeWait: 45 * time.Second, AnswerWait: 240 * time.Second, CommitWait: 180 * time.Second,
		TxWait: openTxWait, Poll: 3 * time.Second,
	}
}

// outcome is what a run came to, for the caller to print and for the tests to read.
type outcome struct {
	JobID      string
	Model      string
	Committee  []string
	Answer     string // "" when none
	Verified   []string
	OtherWords []string // the miners that sent Answer and committed to another one
	Settled    bool
	Escrow     uint64
	OpenFee    uint64
	SettleFee  uint64
	SettleNote string
}

// device is the client engine: the three services it talks to, the key, and the journal.
type device struct {
	net              *network
	node             *node
	relay            *relay
	key              *secp256k1.PrivKey
	addr             string
	journal          *journal
	logf             func(string, ...any)
	answer           func(string) error
	answerOnTerminal bool
	// jerr is the first journal write that failed in the run under way. The journal is the memory of
	// the escrows: once it cannot be written the run signs and sends nothing more (signAndSend).
	jerr error
}

// journal is an append-only line file of what the client did with money, written before each
// step that can spend: a run that dies after the escrow leaves the job id and the amounts behind.
// It holds no key, no prompt and no answer. A journal that cannot be written stops the run before
// anything is spent.
type journal struct {
	path string
	now  func() time.Time
}

// say tells the user what is happening; with no log function it says nothing.
func (d *device) say(format string, args ...any) {
	if d.logf != nil {
		d.logf(format, args...)
	}
}

func (j *journal) note(jid, step, detail string) error {
	if j == nil || j.path == "" {
		return nil
	}
	line := fmt.Sprintf("%s %s %s %s\n", j.now().UTC().Format(time.RFC3339), jid, step, strings.ReplaceAll(detail, "\n", " "))
	if err := os.MkdirAll(filepath.Dir(j.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

// record writes a journal line and fails closed: a write that fails is kept in d.jerr, and every
// caller stops its run with the error it returns. What the line was about stays as the journal last
// showed it, which is the safe side: an opening without a proof is pending, and pending blocks.
func (d *device) record(jid, step, detail string) error {
	if d.jerr != nil { // a journal that failed once is not written to again in this run
		return d.jerr
	}
	if err := d.journal.note(jid, step, detail); err != nil {
		d.jerr = fmt.Errorf("the journal cannot be written (step %s of job %s): %w", step, jid, err)
		return d.jerr
	}
	return nil
}

func (d *device) readChain(ctx context.Context, o options) (jobsParams, []workModel, int64, error) {
	id, err := d.node.chainID(ctx)
	if err != nil {
		return jobsParams{}, nil, 0, err
	}
	if id != d.net.ChainID {
		return jobsParams{}, nil, 0, fmt.Errorf("the network declares chain %q but its node serves %q: refused", d.net.ChainID, id)
	}
	params, err := d.node.jobsParams(ctx)
	if err != nil {
		return jobsParams{}, nil, 0, err
	}
	var models []workModel
	if params.Enforced {
		if models, err = d.node.workModels(ctx); err != nil {
			return jobsParams{}, nil, 0, err
		}
	}
	rp, err := d.relay.requestPrice(ctx)
	if err != nil {
		return jobsParams{}, nil, 0, err
	}
	return params, models, rp, nil
}

// quoteOnly is the price of a question, without a key: what `price` prints.
func (d *device) quoteOnly(ctx context.Context, o options) (*quote, error) {
	params, models, rp, err := d.readChain(ctx, o)
	if err != nil {
		return nil, err
	}
	q, err := priceQuestion(o.Prompt, o.MaxTokens, params, models, o.Model, rp, d.net.RequestPrice, o.Fee)
	if err != nil {
		return nil, err
	}
	q.ChainID = d.net.ChainID
	q.K = committeeSize(params, o)
	return q, nil
}

func committeeSize(p jobsParams, o options) int {
	if p.Optimistic {
		return 1
	}
	if o.CommitteeK > 0 {
		return o.CommitteeK
	}
	return defaultCommitteeK
}

// sentTx is what became of one transaction the client built.
type sentTx struct {
	Fee      uint64 // the fee the transaction carries
	Hash     string // sha256 of the signed bytes, known before the node is asked anything
	Sequence uint64
	Limit    uint64 // the timeout height signed into it, 0 for none
	// Attempted is true once the transaction may have left this machine: from then on its fate is
	// the chain's, whatever the answer was (or was not).
	Attempted bool
	Result    txResult // the node's CheckTx verdict, when it gave one
}

// charged says whether the fee is, or may be, taken: every transaction that was signed and sent,
// whatever the node answered. A node that says "refused at CheckTx" may relay the transaction all
// the same, and a fee is the chain's to take once any block holds it; counting it is the only
// answer that keeps the total under the bound.
func (t sentTx) charged() bool {
	return t.Attempted
}

// signAndSend simulates the messages for the gas they need, signs them at that gas and the node's
// price, notes the transaction in the journal, and broadcasts. It never signs a fee above limit,
// the budget left of --max-dndr: the node chooses both the simulated gas and the price, so the
// bound is held here, at the signature, and not only before the first spend. The sequence is read
// now: the transactions of one key go one at a time. With a pin, the sequence must be that one:
// see resolveEarlier.
func (d *device) signAndSend(ctx context.Context, jid, label string, msgs []sdk.Msg, gasPrice string, limit uint64, pin *uint64, withTimeout bool) (sentTx, error) {
	var st sentTx
	if d.jerr != nil {
		return st, fmt.Errorf("nothing is signed or sent after a journal failure: %w", d.jerr)
	}
	acct, err := d.node.account(ctx, d.addr)
	if err != nil {
		return st, fmt.Errorf("the account could not be read: %w", err)
	}
	if pin != nil && acct.Sequence != *pin {
		// An earlier open-job was let go on the strength of this sequence: signed at another, the
		// two could both be included.
		return st, fmt.Errorf("the account's sequence is %d and an earlier opening was let go at %d: it may have landed. Nothing is sent; run again to read what became of it", acct.Sequence, *pin)
	}
	var timeout uint64
	if withTimeout {
		h, err := d.node.height(ctx)
		if err != nil {
			return st, err
		}
		timeout = h + openTimeoutBlocks
	}
	pub := d.key.PubKey().(*secp256k1.PubKey)
	simBytes, err := buildTx(msgs, maxGas, nil, pub, nil, d.net.ChainID, acct, 0)
	if err != nil {
		return st, err
	}
	used, err := d.node.simulate(ctx, simBytes)
	if err != nil {
		return st, err
	}
	gas, err := widenGas(used)
	if err != nil {
		return st, err
	}
	fee, err := gasFee(gas, gasPrice)
	if err != nil {
		return st, err
	}
	if fee > limit {
		return st, fmt.Errorf("%w: the %s transaction would pay %s and %s is left", errOverBudget, label, formatDNDR(fee), formatDNDR(limit))
	}
	var coins sdk.Coins
	if fee > 0 {
		coins = sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(fee)))
	}
	raw, err := buildTx(msgs, gas, coins, pub, d.key, d.net.ChainID, acct, timeout)
	if err != nil {
		return st, err
	}
	sum := sha256.Sum256(raw)
	st = sentTx{Fee: fee, Hash: strings.ToUpper(hex.EncodeToString(sum[:])), Sequence: acct.Sequence, Limit: timeout}
	// Written before the transaction leaves: a run that dies from here on leaves the hash and the
	// sequence behind, which is what the next run reads to find what became of it.
	if err := d.record(jid, label+"-signed", fmt.Sprintf("tx=%s seq=%d fee_udndr=%d limit=%d", st.Hash, st.Sequence, fee, timeout)); err != nil {
		return sentTx{}, fmt.Errorf("the journal cannot be written, so nothing is sent: %w", err)
	}
	st.Attempted = true
	res, err := d.node.broadcast(ctx, raw)
	if err != nil {
		return st, err
	}
	if !strings.EqualFold(res.Hash, st.Hash) {
		return st, errors.New("the node answered about another transaction than the one sent")
	}
	st.Result = res
	return st, nil
}

func newJobID() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "dev" + hex.EncodeToString(b), nil
}

// ask runs one question end to end.
func (d *device) ask(ctx context.Context, o options) (*outcome, error) {
	d.jerr = nil
	if strings.TrimSpace(o.Prompt) == "" {
		return nil, errors.New("the prompt is empty")
	}
	if o.MaxCost == 0 {
		return nil, errors.New("name what the question may cost with --max-dndr: nothing is spent without a bound")
	}
	q, err := d.quoteForOpening(ctx, o)
	if err != nil {
		return nil, err
	}
	fees, err := d.openingBudget(ctx, o, q.Escrow)
	if err != nil {
		return nil, err
	}
	// An open-job of an earlier run whose fate was never read could be an escrow in the mempool:
	// nothing new is sent until it is known.
	pin, err := d.resolveEarlier(ctx)
	if err != nil {
		return nil, err
	}

	jid, err := newJobID()
	if err != nil {
		return nil, err
	}
	out := &outcome{JobID: jid, Model: q.Model, Escrow: q.Escrow}
	if err := d.record(jid, "opening", fmt.Sprintf("escrow_udndr=%d model=%s chain=%s max_udndr=%d client=%s", q.Escrow, q.Model, q.ChainID, o.MaxCost, d.addr)); err != nil {
		return nil, fmt.Errorf("the journal cannot be written, so nothing is spent: %w", err)
	}

	left := o.MaxCost - q.Escrow
	fee, escrowed, err := d.openEscrow(ctx, jid, q, fees.price, left-min(left, fees.settlement), pin, o)
	out.OpenFee = fee
	if err != nil {
		if escrowed || fee > 0 {
			return out, err
		}
		return nil, err
	}
	left -= min(left, fee)

	if err := d.confirmOpening(ctx, jid, q.Model, q.Escrow); err != nil {
		return out, err
	}

	members, err := d.waitCommittee(ctx, jid, q.K, o)
	if err != nil {
		return out, fmt.Errorf("job %s is open and escrowed: %w", jid, err)
	}
	out.Committee = members

	pubs, err := d.committeeKeys(ctx, jid, members)
	if err != nil {
		return out, err
	}

	sessions, delivered, err := d.deliver(ctx, jid, q, members, pubs, o)
	if err != nil {
		return out, fmt.Errorf("job %s is open and escrowed: %w", jid, err)
	}
	if err := d.record(jid, "delivered", strings.Join(delivered, ",")); err != nil {
		return out, fmt.Errorf("job %s is open and escrowed: %w. Restore journal access and run settle %s", jid, err, jid)
	}

	answers := d.collect(ctx, jid, delivered, sessions, o)
	verified := d.verifyEngagement(ctx, jid, q, members, answers, o)
	out.Verified, out.OtherWords = verified.verified(), verified.doubted
	if len(verified.members) == 0 {
		if err := d.record(jid, "unverified", "no answer opened with an anchored commitment"); err != nil {
			return out, fmt.Errorf("job %s is open and escrowed: %w. Nothing more is sent", jid, err)
		}
		return out, fmt.Errorf("job %s: no answer arrived that opens under the miner's key and is backed by its on-chain commitment (%s). "+
			"To recover a late answer, run settle %s with the original relay. Read the escrow with `dendrad query jobs get-job %s`", jid, verified.why, jid, jid)
	}
	out.Answer = verified.answer

	printErr, err := d.saveAndDisplay(jid, verified)
	if err != nil {
		return out, err
	}

	reward := uint64(1)
	if share := q.Escrow / uint64(max(1, len(members))); share > 1 {
		reward = share
	}
	settled, sfee, note := d.settle(ctx, jid, reward, fees.price, left, o)
	out.Settled, out.SettleFee, out.SettleNote = settled, sfee, note
	if err := d.record(jid, map[bool]string{true: "settled", false: "settle-pending"}[settled], note); err != nil {
		return out, errors.Join(fmt.Errorf("job %s: %w. Nothing more is sent. Restore journal access and run settle %s to check the settlement", jid, err, jid), printErr)
	}
	return out, printErr
}

func (d *device) quoteForOpening(ctx context.Context, o options) (*quote, error) {
	params, models, rp, err := d.readChain(ctx, o)
	if err != nil {
		return nil, err
	}
	// The chain settles a question for its payer in verification_mode 1 only (x/jobs/keeper/
	// msg_server_settle_semantic.go): in mode 0 the escrow would stay locked until it expires.
	if !params.Optimistic {
		return nil, errors.New("the chain is not in verification_mode 1, the only mode in which this client can have a question settled: nothing is escrowed")
	}
	q, err := priceQuestion(o.Prompt, o.MaxTokens, params, models, o.Model, rp, d.net.RequestPrice, o.Fee)
	if err != nil {
		return nil, err
	}
	q.ChainID = d.net.ChainID
	q.K = committeeSize(params, o)

	// A miner must exist to be drawn: refuse before the escrow rather than lock it on an empty set.
	n, err := d.node.minersWithKey(ctx)
	if err != nil {
		return nil, err
	}
	if n < q.K {
		return nil, fmt.Errorf("only %d miner(s) anchor an encryption key, %d needed: nothing is escrowed", n, q.K)
	}

	return q, nil
}

type openingFees struct {
	price      string
	settlement uint64
}

func (d *device) openingBudget(ctx context.Context, o options, escrow uint64) (openingFees, error) {
	gp, err := d.gasPrice(ctx, o.GasPrice)
	if err != nil {
		return openingFees{}, err
	}
	// The bound is a budget. Before opening, it must hold the escrow and the planned fees; then each
	// transaction is signed only if its fee fits what is left (signAndSend), so that whatever the
	// node simulates and whatever price it states, the total never passes --max-dndr.
	settleFee, err := gasFee(settleGasReserve, gp)
	if err != nil {
		return openingFees{}, err
	}
	reserve, err := gasFee(maxGas/5+settleGasReserve, gp) // the open-job budget plus the settlement's
	if err != nil {
		return openingFees{}, err
	}
	if escrow > o.MaxCost || o.MaxCost-escrow < reserve {
		return openingFees{}, fmt.Errorf("the question costs about %s (escrow %s, fees up to %s): above --max-dndr %s, nothing is escrowed",
			formatDNDR(escrow+reserve), formatDNDR(escrow), formatDNDR(reserve), formatDNDR(o.MaxCost))
	}
	left := o.MaxCost - escrow // what the fees may still take
	// The balance must cover the worst the two transactions can cost within the budget: one
	// transaction at the gas ceiling, and the settlement's share kept back.
	oneTx, err := gasFee(maxGas, gp)
	if err != nil {
		return openingFees{}, err
	}
	need := escrow + min(left, oneTx+settleFee)

	if err := d.requireBalance(ctx, need); err != nil {
		return openingFees{}, err
	}
	return openingFees{price: gp, settlement: settleFee}, nil
}

func (d *device) requireBalance(ctx context.Context, need uint64) error {
	bal, err := d.node.balance(ctx, d.addr)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return d.unfunded()
		}
		return err
	}
	if bal < need {
		return fmt.Errorf("the balance of %s is %s and the question needs up to %s: fund the address first",
			d.addr, formatDNDR(bal), formatDNDR(need))
	}
	if _, err := d.node.account(ctx, d.addr); err != nil {
		if errors.Is(err, errNotFound) {
			return d.unfunded()
		}
		return err
	}

	return nil
}

func (d *device) confirmOpening(ctx context.Context, jid, model string, escrow uint64) error {
	rec, err := d.node.job(ctx, jid)
	if err != nil {
		return fmt.Errorf("job %s: the chain's record could not be read after opening: %w", jid, err)
	}
	if rec.Client != d.addr || rec.ModelID != model || rec.Fee != escrow || !rec.open() {
		return fmt.Errorf("job %s: the chain's record (client %s, model %q, fee %d, state %q) is not the escrow that was sent",
			jid, rec.Client, rec.ModelID, rec.Fee, rec.State)
	}
	if err := d.record(jid, "opened", fmt.Sprintf("fee_udndr=%d", rec.Fee)); err != nil {
		return fmt.Errorf("job %s is open and escrowed: %w. Nothing more is sent", jid, err)
	}
	d.say("job %s opened, escrow %s", jid, formatDNDR(escrow))

	return nil
}

func (d *device) committeeKeys(ctx context.Context, jid string, members []string) (map[string][]byte, error) {
	pubs := make(map[string][]byte, len(members))
	for _, mid := range members {
		m, err := d.node.minerRecord(ctx, mid)
		if err != nil {
			return nil, fmt.Errorf("job %s is open and escrowed, the prompt was not sealed: %w", jid, err)
		}
		raw, err := hex.DecodeString(m.EncPub)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("job %s is open and escrowed, the prompt was not sealed: miner %s has no usable anchored encryption key", jid, mid)
		}
		pubs[mid] = raw
	}

	return pubs, nil
}

// A print error alone still permits settlement of a saved answer.
func (d *device) saveAndDisplay(jid string, verified verdict) (printErr, errorToStop error) {
	saved, keepErr := d.keepAnswer(jid, verified)

	if d.answer != nil {
		printErr = d.answer(verified.answer)
	}
	if keepErr != nil {
		if printErr != nil {
			if !saved {
				return nil, fmt.Errorf("%w. Writing the verified answer to standard output also failed (%v). Restore answer file write access and retry with a writable output and the original relay", keepErr, printErr)
			}
			return nil, fmt.Errorf("%w. Writing the verified answer to standard output also failed (%v). Use a writable output when you retry", keepErr, printErr)
		}
		if !saved && d.answer != nil {
			if !d.answerOnTerminal {
				return nil, fmt.Errorf("%w. Standard output is not a terminal. Restore write access to %q before retrying with the original relay",
					keepErr, d.journal.jobFile(jid, ".answer"))
			}
			if err := d.record(jid, "verified-terminal", strings.Join(verified.members, ",")); err != nil {
				return nil, fmt.Errorf("%w. Recording the displayed answer also failed (%w). Restore journal write access and retry with the original relay", keepErr, err)
			}
		}
		return nil, keepErr
	}
	if printErr != nil {
		printErr = fmt.Errorf("job %s: writing the verified answer to standard output failed (%w). Read the saved answer in %q or run settle %s with a writable output",
			jid, printErr, d.journal.jobFile(jid, ".answer"), jid)
	}

	return printErr, nil
}

func (d *device) gasPrice(ctx context.Context, price string) (string, error) {
	if price == "" {
		var err error
		price, err = d.node.minGasPrice(ctx)
		if err != nil {
			return "", err
		}
	}
	return validGasPrice(d.net.ChainID, price)
}

func (d *device) unfunded() error {
	return fmt.Errorf("the account %s does not exist on this chain yet: send it DNDR first", d.addr)
}

// waitCommittee polls the committee the chain drew until the seed is revealed. There is no local
// draw: a draw that differed from the chain's would send the work to a miner the chain never pays.
func (d *device) waitCommittee(ctx context.Context, jid string, k int, o options) ([]string, error) {
	deadline := time.Now().Add(o.CommitteeWait)
	last := "no members yet"
	for {
		members, err := d.node.committee(ctx, jid)
		if err == nil && len(members) > 0 {
			if len(members) < k {
				return nil, fmt.Errorf("the chain drew %d member(s), %d needed", len(members), k)
			}
			members = members[:k]
			seen := map[string]bool{}
			for _, m := range members {
				if m == "" || seen[m] || strings.Contains(m, "__") {
					return nil, errors.New("the committee the node returned is not usable")
				}
				seen[m] = true
			}
			return members, nil
		}
		if err != nil {
			last = clipText(err.Error(), 200)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("the chain returned no committee within %s (%s)", o.CommitteeWait, last)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(o.Poll):
		}
	}
}

// session is what the client keeps of one member's sealed request: the key that opens the answer,
// and the prompt's nonce, which tells the answer from the prompt handed back.
type session struct{ Key, PromptNonce []byte }

// deliver prepares every session before letting the relay accept any prompt. A missing reply
// leaves the deposit uncertain, so settle can still read answers for the whole prepared list.
func (d *device) deliver(ctx context.Context, jid string, q *quote, members []string, pubs map[string][]byte, o options) (map[string]session, []string, error) {
	sessions := map[string]session{}
	acct, err := d.node.account(ctx, d.addr)
	if err != nil {
		return nil, nil, fmt.Errorf("the account could not be read for the deposit: %w", err)
	}
	height, err := d.node.height(ctx)
	if err != nil {
		return nil, nil, err
	}
	type deposit struct {
		miner, key string
		body       []byte
		headers    map[string]string
	}
	requests := make([]deposit, 0, len(members))
	for _, mid := range members {
		sub, key, err := seal.Prompt(jid, pubs[mid], o.Prompt)
		if err != nil {
			return nil, nil, err
		}
		body, err := json.Marshal(map[string]any{
			"client_eph_pk": hex.EncodeToString(sub.ClientEphPK),
			"nonce":         hex.EncodeToString(sub.SealedPrompt.Nonce),
			"ct":            hex.EncodeToString(sub.SealedPrompt.CT),
			"max_out":       q.OutTokens,
		})
		if err != nil {
			return nil, nil, err
		}
		objKey := jid + "__" + mid
		hdr, err := relayWriteHeaders(d.key, "req", objKey, body, mid, height, acct)
		if err != nil {
			return nil, nil, err
		}
		sessions[mid] = session{Key: key, PromptNonce: sub.SealedPrompt.Nonce}
		requests = append(requests, deposit{mid, objKey, body, hdr})
	}
	if err := d.journal.saveDelivery(jid, members, sessions); err != nil {
		return nil, nil, fmt.Errorf("the recovery file could not be saved: %w. No prompt was sent. Check the escrow's expiry with `dendrad query jobs get-job %s`", err, jid)
	}
	if err := d.record(jid, "delivery-prepared", strings.Join(members, ",")); err != nil {
		return nil, nil, fmt.Errorf("%w. No prompt was sent. Check the escrow's expiry with `dendrad query jobs get-job %s`", err, jid)
	}
	var delivered, reasons []string
	for _, req := range requests {
		status, why := depositRefused, ""
		for try := 0; try < 3; try++ {
			status, why = d.relay.deposit(ctx, "req", req.key, req.body, req.headers)
			if status != depositRefused {
				break
			}
		}
		if status == depositRefused {
			reasons = append(reasons, req.miner+": "+clipText(why, 200))
			continue
		}
		delivered = append(delivered, req.miner)
	}
	if len(delivered) == 0 {
		return nil, nil, fmt.Errorf("no deposit was confirmed (%s). If the relay accepted a prompt, recover its answer with settle %s", strings.Join(reasons, "; "), jid)
	}
	if len(reasons) > 0 {
		d.say("job %s: %d of %d members were not handed the prompt (%s)", jid, len(reasons), len(members), strings.Join(reasons, "; "))
	}
	return sessions, delivered, nil
}

// openedAnswer is an answer that opened, and what its miner sent to compare it with its commitment.
type openedAnswer struct {
	text  string
	bytes []byte // as they were sealed
	salt  string // "" without a proof that opens
	why   string // there is no salt
}

func openAnswer(jid string, s session, a *sealedAnswer) (openedAnswer, error) {
	sealed := seal.Sealed{Nonce: a.Nonce, CT: a.CT}
	text, err := seal.OpenAnswer(jid, s.Key, s.PromptNonce, sealed)
	if err != nil {
		return openedAnswer{}, err
	}
	aead, err := seal.AESGCM(s.Key)
	if err != nil {
		return openedAnswer{}, err
	}
	raw, _, err := seal.OpenAnswerBytes(aead, jid, s.PromptNonce, sealed)
	if err != nil {
		return openedAnswer{}, err
	}
	opened := openedAnswer{text: text, bytes: raw}
	if opened.salt, err = a.Proof.Open(jid, s.Key, s.PromptNonce); err != nil {
		opened.why = err.Error()
	}
	return opened, nil
}

// collect polls the relay for each delivered member's sealed answer and opens it. An answer that
// does not authenticate (a relay or a miner that is not who the prompt was sealed to) is dropped.
func (d *device) collect(ctx context.Context, jid string, delivered []string, sessions map[string]session, o options) map[string]openedAnswer {
	got := map[string]openedAnswer{}
	rejected := map[string]bool{}
	deadline := time.Now().Add(o.AnswerWait)
	for {
		for _, mid := range delivered {
			if _, ok := got[mid]; ok || rejected[mid] {
				continue
			}
			a, err := d.relay.answer(ctx, jid+"__"+mid)
			if err != nil || a == nil {
				continue
			}
			opened, err := openAnswer(jid, sessions[mid], a)
			if err != nil {
				d.say("job %s: the answer filed under %s does not open under the key its prompt was sealed with, or is the prompt handed back: dropped", jid, mid)
				rejected[mid] = true
				continue
			}
			got[mid] = opened
		}
		if len(got)+len(rejected) == len(delivered) || !time.Now().Before(deadline) || ctx.Err() != nil {
			return got
		}
		select {
		case <-ctx.Done():
			return got
		case <-time.After(o.Poll):
		}
	}
}

type verdict struct {
	members []string        // the miners that answered and committed
	other   map[string]bool // those of them that committed to other words than they sent
	doubted []string        // the miners of the answer, when it is one of those
	answer  string
	why     string
}

func (v verdict) verified() []string {
	return slices.DeleteFunc(slices.Clone(v.members), func(mid string) bool { return v.other[mid] })
}

// verifyEngagement keeps the answers whose miner has committed on chain to what it answered. What
// the client can check is what it holds: the answer opened under a key only the miner that owns
// the anchored encryption key could have derived, and the miner's commit for this job is anchored,
// carries a result commitment, names the model that was asked for, and its answer hash, when it
// has one, has the form the chain requires. The answer hash is salted (x/jobs/types/answer_hash.go):
// with the salt that the miner seals beside its answer, the client recomputes it from the bytes it
// opened. An answer that is not the one committed to is given only when there is no other, with a
// warning: the chain keeps the escrow of a job whose miner committed, and a miner that sends no salt
// is paid too. Without a salt the client says that the words were not compared. Whether the answer is
// right, and which model wrote it, is for the jurors: no check here claims it.
func (d *device) verifyEngagement(ctx context.Context, jid string, q *quote, members []string, answers map[string]openedAnswer, o options) verdict {
	var v verdict
	if len(answers) == 0 {
		v.why = "no answer opened"
		return v
	}
	deadline := time.Now().Add(o.CommitWait)
	pending := map[string]bool{}
	for mid, a := range answers {
		if a.text != "" {
			pending[mid] = true
		}
	}
	if len(pending) == 0 {
		v.why = "every answer was empty"
		return v
	}
	var problems []string
	ok := map[string]string{}
	compared := map[string]string{} // what was not compared, and why
	other := map[string]bool{}      // the words are not those of the commitment
	for {
		for mid := range pending {
			c, err := d.node.commit(ctx, jid+"__"+mid)
			if err != nil || c.ResultCommit == "" {
				continue
			}
			delete(pending, mid)
			if c.AnswerHash != "" && !jobstypes.IsAnswerHash(c.AnswerHash) {
				problems = append(problems, mid+": malformed answer hash")
				continue
			}
			if q.Model != "" && c.ModelID != "" && c.ModelID != q.Model {
				problems = append(problems, mid+": committed to another model")
				continue
			}
			a := answers[mid]
			switch {
			case a.salt == "":
				compared[mid] = a.why
			case c.AnswerHash == "":
				compared[mid] = "the commitment holds no hash of an answer"
			case c.AnswerHash != jobstypes.AnswerHash(jid, mid, c.WeightsHash, a.salt, a.bytes):
				other[mid] = true
			}
			ok[mid] = a.text
		}
		if len(pending) == 0 || !time.Now().Before(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(o.Poll):
		}
	}
	for mid := range pending {
		problems = append(problems, mid+": no commitment on chain")
	}
	// The answer given is the one most verified members gave; a tie goes to the member the chain
	// drew first, which is the primary. A member that committed to other words counts when all did.
	better := len(ok) > len(other)
	counts := map[string]int{}
	order := []string{}
	for _, mid := range members {
		a, good := ok[mid]
		if !good {
			continue
		}
		v.members = append(v.members, mid)
		if better && other[mid] {
			continue
		}
		counts[a]++
		if counts[a] == 1 {
			order = append(order, a)
		}
	}
	best, n := "", 0
	for _, a := range order {
		if counts[a] > n {
			best, n = a, counts[a]
		}
	}
	v.answer, v.other = best, other
	for _, mid := range v.members {
		if other[mid] && better {
			d.say("job %s: the answer of %s is not the one it committed to on chain, and the answer of another miner is given", jid, mid)
		} else if other[mid] {
			if ok[mid] == best {
				v.doubted = append(v.doubted, mid)
			}
			d.warnOfOtherWords(jid, mid)
		} else if why := compared[mid]; why != "" {
			d.say("job %s: the words of %s were not compared with its commitment: %s", jid, mid, why)
		} else {
			d.say("job %s: the words of %s are those it committed to on chain. This does not say that they are right", jid, mid)
		}
	}
	if len(v.members) == 0 {
		v.why = strings.Join(problems, "; ")
	}
	return v
}

// otherWords is what a reader is told of an answer that its miner did not commit to.
const otherWords = "the answer of %s is not the one it committed to on chain. Do not rely on it"

func (d *device) warnOfOtherWords(jid, miners string) {
	d.say("job %s: warning: "+otherWords, jid, miners)
}

// settle asks the chain to pay the committee, at most maxSettleTries times and never for more
// in fees than budget, what is left of --max-dndr. It returns true only when the chain's own record
// of the job says it is paid: a broadcast, a block, a code of zero are not read as payment.
func (d *device) settle(ctx context.Context, jid string, reward uint64, gp string, budget uint64, o options) (bool, uint64, string) {
	var spent uint64
	note := ""
	for try := 0; try < maxSettleTries; try++ {
		st, err := d.signAndSend(ctx, jid, "settle", []sdk.Msg{settleMsg(d.addr, jid, reward, settleThresholdBps)}, gp, budget-min(budget, spent), nil, false)
		if st.charged() {
			spent += st.Fee
		}
		if d.jerr != nil { // the journal failed while the settlement was being signed or after it was sent
			return false, spent, "settlement stopped: " + clipText(d.jerr.Error(), 200)
		}
		switch {
		case !st.Attempted:
			note = "settlement not sent: " + clipText(err.Error(), 200)
			if errors.Is(err, errOverBudget) {
				// No retry can be cheaper: the node's price and simulation are what they are.
				return false, spent, note
			}
			// The simulation fails while the chain still refuses the settlement (a commit not yet
			// counted); wait and try again, bounded.
		case err == nil && st.Result.Code != 0:
			note = fmt.Sprintf("settlement refused (code %d): %s", st.Result.Code, clipText(st.Result.Log, 200))
		default:
			if err == nil {
				if jerr := d.record(jid, "settle-broadcast", "tx="+st.Hash); jerr != nil {
					// the transaction is out and may be included; no second one is signed
					return false, spent, "settlement sent, no other is signed: " + clipText(jerr.Error(), 200)
				}
			}
			inc, ierr := d.node.included(ctx, st.Hash, o.TxWait, o.Poll)
			switch {
			case errors.Is(ierr, errNotIncluded):
				note = "settlement sent but not confirmed in time"
			case errors.Is(ierr, errNoCode):
				note = "settlement is in a block but the node gave no result code for it"
			case ierr != nil:
				note = "settlement sent, its result could not be read: " + clipText(ierr.Error(), 200)
			case inc.Code != 0:
				note = fmt.Sprintf("settlement failed in its block (code %d): %s", inc.Code, clipText(inc.Log, 200))
			default:
				note = "settlement is in a block (code 0) but the chain's record of the job does not say it is paid"
			}
		}
		rec, rerr := d.node.job(ctx, jid)
		switch {
		case rerr == nil && rec.paid():
			return true, spent, "the chain's record of the job says it is paid"
		case rerr != nil && st.Attempted:
			note += "; the job's record could not be read: " + clipText(rerr.Error(), 120)
		}
		if try+1 < maxSettleTries {
			select {
			case <-ctx.Done():
				return false, spent, "stopped: " + note
			case <-time.After(o.Poll):
			}
		}
	}
	return false, spent, note
}

// openEscrow sends open-job and waits until the chain shows the job. It returns the fee the
// transaction may have cost, and whether the escrow may exist even though an error is returned
// (an unknown fate is never reported as a failure to send).
func (d *device) openEscrow(ctx context.Context, jid string, q *quote, gp string, limit uint64, pin *uint64, o options) (fee uint64, maybeEscrowed bool, err error) {
	st, err := d.signAndSend(ctx, jid, "open", []sdk.Msg{openJobMsg(d.addr, jid, q.Escrow, q.Model)}, gp, limit, pin, true)
	if !st.Attempted {
		if jerr := d.record(jid, "open-failed", clipText(err.Error(), 200)); jerr != nil {
			return 0, false, fmt.Errorf("open-job was not sent, nothing is escrowed: %w; %w", err, jerr)
		}
		return 0, false, fmt.Errorf("open-job was not sent, nothing is escrowed: %w", err)
	}
	if err == nil {
		if st.Result.Code != 0 {
			// The node says no, and the node is not trusted: it may relay the transaction and a block
			// may take it. The fee counts, the fate stays unknown, and the next run reads it.
			if jerr := d.record(jid, "refused-at-check", fmt.Sprintf("code=%d", st.Result.Code)); jerr != nil {
				return st.Fee, true, fmt.Errorf("the node refused open-job at its first check (code %d), and %w: job %s may still be opened, nothing more is sent for it", st.Result.Code, jerr, jid)
			}
			return st.Fee, true, fmt.Errorf("the node refused open-job at its first check (code %d): %s. "+
				"If it was relayed anyway job %s may still be opened; nothing more is sent for it, and the next run reads what became of it before it asks anything",
				st.Result.Code, clipText(st.Result.Log, 300), jid)
		}
		if jerr := d.record(jid, "broadcast", "tx="+st.Hash); jerr != nil {
			return st.Fee, true, fmt.Errorf("open-job was sent (tx %s) and %w: job %s may be open and escrowed, nothing more is sent for it", st.Hash, jerr, jid)
		}
	} else {
		d.say("job %s: the node's answer to open-job was not usable (%s); the transaction may be in a block, looking for it", jid, clipText(err.Error(), 120))
	}
	if aerr := d.awaitOpen(ctx, jid, st.Hash, st.Sequence, o); aerr != nil {
		return st.Fee, !errors.Is(aerr, errOpenFailedInBlock), aerr
	}
	return st.Fee, true, nil
}

// awaitOpen polls until the job is on chain under this account (it is then verified by the
// caller), or the transaction is read failed in its block, or the wait ends with the fate unknown.
func (d *device) awaitOpen(ctx context.Context, jid, hash string, seq uint64, o options) error {
	deadline := time.Now().Add(o.TxWait)
	for {
		if rec, err := d.node.job(ctx, jid); err == nil && rec.Client == d.addr && d.sequenceBeyond(ctx, seq) {
			return nil
		}
		if res, err := d.node.txByHash(ctx, hash); err == nil && res.Code != 0 && d.sequenceBeyond(ctx, seq) {
			// believed only if the job is still not there once the account has moved
			rec, jerr := d.node.job(ctx, jid)
			switch {
			case jerr == nil && rec.Client == d.addr:
				return nil
			case jerr == nil || errors.Is(jerr, errNotFound):
				if jerr := d.record(jid, "failed-in-block", fmt.Sprintf("code=%d", res.Code)); jerr != nil {
					// not the sentinel: with the entry unwritten the escrow is still counted as possible
					return fmt.Errorf("open-job failed in its block (code %d) and %w: job %s stays pending, nothing more is sent for it", res.Code, jerr, jid)
				}
				return fmt.Errorf("%w (code %d): %s. The fee of the transaction was paid, nothing is escrowed", errOpenFailedInBlock, res.Code, clipText(res.Log, 300))
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			if jerr := d.record(jid, "open-unknown", "tx="+hash); jerr != nil {
				return fmt.Errorf("open-job may have been sent (tx %s), was not seen in a block, and %w: job %s may be open and escrowed, nothing more is sent for it", hash, jerr, jid)
			}
			return fmt.Errorf("open-job may have been sent (tx %s) and was not seen in a block: job %s may be open and escrowed. "+
				"Nothing more is sent for it; the next run reads what became of it before it asks anything", hash, jid)
		}
		select {
		case <-ctx.Done():
		case <-time.After(o.Poll):
		}
	}
}

// sequenceBeyond reports whether the account, read now, shows a sequence past seq: a transaction signed
// at seq that a block took, whatever its result, has used it. It is the cross-check of every claim of a
// node about the fate of a transaction (included, failed in its block): a node that lies on that one
// value is not believed.
func (d *device) sequenceBeyond(ctx context.Context, seq uint64) bool {
	acct, err := d.node.account(ctx, d.addr)
	return err == nil && acct.Sequence > seq
}

// pendingOpen is an open-job the journal shows signed and never resolved.
type pendingOpen struct {
	jid, hash, client string
	seq               uint64
	limit             uint64 // the timeout height the transaction carries, 0 for an entry written before there was one
	chain             string
	readErr           error
	jobUnreadable     bool
	hashUnavailable   bool
	step              string // the last step the journal has for the job
}

// openSteps are the journal steps of the opening of a job: the last one a job has says whether its
// open-job is still unresolved. "open-signed" is written before the transaction leaves.
var (
	// Whatever step is written, an opening is pending until one of the proofs of resolveEarlier.
	openPendingSteps = map[string]bool{"open-signed": true, "broadcast": true, "open-unknown": true, "refused-at-check": true, "open-released": true, "open-expired": true}
	openSteps        = map[string]bool{"opening": true, "open-signed": true, "broadcast": true, "open-unknown": true,
		"opened": true, "open-failed": true, "refused-at-check": true, "failed-in-block": true, "open-abandoned": true,
		"open-released": true, "open-expired": true}
)

const maxJournalBytes = 64 << 20

type chainSequence struct {
	chain, client string
	seq           uint64
}

type sequenceEvidence struct {
	slot      chainSequence
	jid, hash string
	opened    bool
	conflict  string
	line      int // Line that supplied the recorded occupant, for a targeted journal repair.
	lineText  string
}

// merge keeps conflicting evidence unusable until the journal has been reconciled.
func (e sequenceEvidence) merge(other sequenceEvidence) sequenceEvidence {
	switch {
	case e.conflict != "" || other.hash == "":
		return e
	case other.conflict != "" || e.hash == "":
		return other
	case !strings.EqualFold(e.hash, other.hash):
		e.conflict = fmt.Sprintf("journal entries %s and %s identify different transactions at sequence %d. Check both jobs against the current chain, back up the journal and archive only the entries verified to belong to the old chain", e.jid, other.jid, e.slot.seq)
	case other.opened:
		return other
	}
	return e
}

const sequenceTakenBy = "sequence taken by tx="

// pendingOpens reads the journal and returns the open-jobs without an outcome, oldest first.
func (j *journal) pendingOpens() ([]pendingOpen, []sequenceEvidence, error) {
	if j == nil || j.path == "" {
		return nil, nil, nil
	}
	lines, err := j.lines()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	last := map[string]string{}
	signed := map[string]pendingOpen{}
	terms := map[string]map[string]string{}
	var occupants []sequenceEvidence
	var order []string
	for i, line := range lines {
		f := strings.SplitN(line, " ", 4)
		if len(f) < 3 || !openSteps[f[2]] {
			continue
		}
		jid, step := f[1], f[2]
		if _, seen := last[jid]; !seen {
			order = append(order, jid)
		}
		last[jid] = step
		if step == "opening" && len(f) == 4 {
			fields, err := journalFields(f[3])
			if err != nil {
				return nil, nil, err
			}
			if client, present := fields["client"]; present && !reAddress.MatchString(client) {
				return nil, nil, errors.New("invalid opening client in journal")
			}
			terms[jid] = fields
		}
		if p, ok := signed[jid]; ok {
			var hash string
			switch step {
			case "opened":
				hash = p.hash
			case "open-abandoned":
				if len(f) == 4 && strings.HasPrefix(f[3], sequenceTakenBy) {
					hash = strings.TrimPrefix(f[3], sequenceTakenBy)
					if !reTxHash.MatchString(hash) {
						return nil, nil, errors.New("invalid sequence occupant in the journal")
					}
				}
			}
			if hash != "" {
				slot := chainSequence{p.chain, p.client, p.seq}
				occupants = append(occupants, sequenceEvidence{slot: slot, jid: jid, hash: hash, opened: step == "opened", line: i + 1, lineText: line})
			}
		}
		if step != "open-signed" {
			continue
		}
		if len(f) != 4 {
			return nil, nil, errors.New("incomplete signed opening")
		}
		fields, err := journalFields(f[3])
		if err != nil {
			return nil, nil, err
		}
		st, err := readSigned(fields)
		if err != nil {
			return nil, nil, err
		}
		p := pendingOpen{jid: jid, hash: st.hash, seq: st.seq, chain: terms[jid]["chain"], client: terms[jid]["client"]}
		if v, ok := fields["limit"]; ok {
			p.limit, err = strconv.ParseUint(v, 10, 64)
			if err != nil {
				return nil, nil, err
			}
		}
		signed[jid] = p
	}
	var out []pendingOpen
	for _, jid := range order {
		if openPendingSteps[last[jid]] {
			p, ok := signed[jid]
			if !ok || !reTxHash.MatchString(p.hash) {
				return nil, nil, fmt.Errorf("the journal shows job %s opening with no usable transaction hash: read it by hand before asking again", jid)
			}
			p.step = last[jid]
			out = append(out, p)
		}
	}
	return out, occupants, nil
}

var errForeignOpening = errors.New("the opening is held by another key")

func (d *device) foreignOpening(jid, owner string) error {
	return fmt.Errorf("%w: this run uses key %s, but job %s points to %s. Verify ownership on a trusted node, then use the opening key or back up this journal and move all lines for %s to that key's separate journal",
		errForeignOpening, d.addr, jid, owner, jid)
}

// ownOpeningJob distinguishes a named opening whose job id was taken by another key
// from a legacy opening whose job may have been opened by the other key itself.
func (d *device) ownOpeningJob(ctx context.Context, p pendingOpen) (jobRecord, error) {
	rec, err := d.node.job(ctx, p.jid)
	if p.client == "" && err != nil && !errors.Is(err, errNotFound) {
		return jobRecord{}, fmt.Errorf("%w. Verify ownership on a trusted node before using this entry with key %s, or use the opening key's journal", err, d.addr)
	}
	if err != nil || rec.Client == d.addr {
		return rec, err
	}
	addr, err := sdk.GetFromBech32(rec.Client, addrPrefix)
	if err != nil || len(addr) == 0 || rec.Client != strings.ToLower(rec.Client) {
		return jobRecord{}, fmt.Errorf("%w under a valid client address. Verify ownership on a trusted node before using this entry with key %s", errWrongJob, d.addr)
	}
	if p.client == "" {
		return jobRecord{}, d.foreignOpening(p.jid, rec.Client)
	}
	return jobRecord{}, errNotFound
}

// resolveEarlier decides what an earlier run's open-jobs allow this run to do. One rule.
//
// An open-job the journal shows signed is pending, whatever step the journal has for it (signed,
// refused at check, unknown, released), until one of these proves it settled:
//   - included: the chain's record of its job is read, under this account;
//   - failed: its transaction is read in a block with a code other than zero, or another opening
//     of the same account sequence is proven included, or a competing transaction is identified
//     by the sequence index and its hash and signature verified from the block's bytes;
//
// Each of these is the word of a node on one value, so each is cross-checked with another: it closes
// an entry only if the account, read after it, shows a sequence strictly past the entry's (a
// transaction that a block took, whatever its result, used its sequence). Otherwise the entry stays
// pending, pinned as any other. The same holds in the run that sends the opening (awaitOpen).
//
// Expiry is not a proof and closes nothing. An opening carries a timeout height that the chain's
// ante handler enforces, so a transaction that missed its window can no longer be included later
// (a held copy cannot come back weeks after and escrow money nobody expects); but the client's
// reading of the height is a node's word, and past the limit says nothing of an inclusion before
// it, which a node can hide. So a height past the limit only changes the step written for a
// pending entry, "open-expired" instead of "open-released", and the entry stays pending, with the
// same pin, until one of the proofs above. The word of a node on a CheckTx code, on a sequence, on
// a height, on a missing record is none of them.
//
// The height is read twice in a row, before the account (an opening that lands between the reads
// cannot then look expired on a stale sequence), and only noted when the second read is not below
// the first and both are strictly past the limit; a failing or going-back height is ignored. An
// entry written before openings carried a timeout height has none and is never marked.
//
// Closed entries can disagree after a chain restarts under the same id. Report the entries
// so the operator can separate the two histories. Only pending openings at that account
// sequence require repair: neither occupant can prove which escrow belongs to this chain.
//
// With pending openings: if they share one account sequence and the account shows that sequence,
// the one opening allowed is signed at exactly that sequence (the pin: signAndSend refuses any
// other), so it cannot be a second escrow beside whichever of them lands, since one sequence admits
// one transaction; in every other case no opening is allowed. Letting an opening go ahead never
// removes the entry: only a proof does.
func (d *device) resolveEarlier(ctx context.Context) (pin *uint64, err error) {
	pend, evidence, err := d.journal.pendingOpens()
	if err != nil {
		return nil, err
	}

	occupants := d.openingEvidence(evidence)
	if len(pend) == 0 {
		return nil, nil
	}

	claims, open, err := d.readOpeningClaims(ctx, pend, occupants)
	if err != nil {
		return nil, err
	}
	var height uint64
	for _, p := range pend {
		if p.limit > 0 {
			if h, err := d.chainHeightBeyondTwice(ctx); err == nil {
				height = h
			}
			break
		}
	}
	acct, err := d.node.account(ctx, d.addr)
	if err != nil {
		return nil, pend[0].blocked("the account could not be read: " + clipText(err.Error(), 100))
	}
	for _, c := range claims {
		if acct.Sequence <= c.p.seq { // the node's word on this entry does not fit the account's sequence
			open = append(open, c.p)
			continue
		}
		if err := d.finishClaim(ctx, occupants, c); err != nil {
			return nil, err
		}
	}

	var remaining []pendingOpen
	for _, p := range open {
		resolved, err := d.resolvePending(ctx, p, acct, occupants)
		if err != nil {
			return nil, err
		}
		if !resolved {
			remaining = append(remaining, p)
		}
	}
	return d.pinOpenings(remaining, acct.Sequence, height)
}

func (p pendingOpen) blocked(why string) error {
	return fmt.Errorf("an earlier run sent open-job for job %s (tx %s) and what became of it is not known (%s): "+
		"nothing is sent until its outcome or the transaction that used its sequence is known", p.jid, p.hash, why)
}

type openingEvidence map[chainSequence]sequenceEvidence

func (d *device) openingEvidence(evidence []sequenceEvidence) openingEvidence {
	occupants := openingEvidence{}
	for _, e := range evidence {
		prior := occupants[e.slot]
		known := prior.merge(e)
		if known.conflict != "" && prior.conflict == "" {
			d.say("%s", known.conflict)
		}
		occupants[e.slot] = known
	}

	return occupants
}

func (occupants openingEvidence) lookup(p pendingOpen, client, chain string) sequenceEvidence {
	known := occupants[chainSequence{p.chain, client, p.seq}]
	if p.chain == "" {
		// A pending opening without a chain name can use local evidence from this chain.
		known = known.merge(occupants[chainSequence{chain, client, p.seq}])
	}
	return known
}

// A job or a failed receipt is only a claim until the account sequence advances.
type openingClaim struct {
	p       pendingOpen
	job     *jobRecord
	code    uint64
	indexed bool
}

func (d *device) readOpeningClaims(ctx context.Context, pend []pendingOpen, occupants openingEvidence) ([]openingClaim, []pendingOpen, error) {
	var claims []openingClaim
	var open []pendingOpen
	for _, p := range pend {
		if p.client != "" && p.client != d.addr {
			return nil, nil, p.blocked(d.foreignOpening(p.jid, p.client).Error())
		}
		if p.chain != "" && p.chain != d.net.ChainID {
			return nil, nil, p.blocked("the opening belongs to another chain")
		}
		if legacy := occupants.lookup(p, "", d.net.ChainID); legacy.hash != "" {
			d.say("Journal entry %s has no recorded client. If you verify that it belongs to another account, back up the journal and move all lines for %s together to that account's separate journal.", legacy.jid, legacy.jid)
		}
		if conflict := occupants.lookup(p, d.addr, d.net.ChainID).conflict; conflict != "" {
			return nil, nil, p.blocked(conflict)
		}
		rec, err := d.ownOpeningJob(ctx, p)
		switch {
		case err == nil:
			claims = append(claims, openingClaim{p: p, job: &rec})
			continue
		case errors.Is(err, errWrongJob), errors.Is(err, errForeignOpening):
			return nil, nil, p.blocked(err.Error())
		case !errors.Is(err, errNotFound):
			p.readErr = fmt.Errorf("the job could not be read: %w", err)
			p.jobUnreadable = true
			if p.client != "" {
				open = append(open, p)
				continue
			}
			// A legacy entry needs the hash read to distinguish unavailable
			// ownership evidence from an index proof on a readable hash route.
		}
		res, err := d.openingReceipt(ctx, p.hash, p.seq, false)
		switch {
		case err == nil && res.Code != 0:
			claims = append(claims, openingClaim{p: p, code: res.Code})
			continue
		case err == nil, errors.Is(err, errNoCode):
			return nil, nil, p.blocked("the transaction is in a block and the job is not readable")
		case errors.Is(err, errNodeUnavailable):
			p.hashUnavailable = true
			if !p.jobUnreadable {
				p.readErr = fmt.Errorf("the transaction could not be read: %w", err)
			}
		case !errors.Is(err, errNotFound):
			return nil, nil, p.blocked("the transaction could not be read: " + err.Error())
		}
		open = append(open, p)
	}

	return claims, open, nil
}

func (d *device) finishClaim(ctx context.Context, occupants openingEvidence, c openingClaim) error {
	e := sequenceEvidence{slot: chainSequence{c.p.chain, d.addr, c.p.seq}, jid: c.p.jid, hash: c.p.hash, opened: true}
	if conflict := occupants.lookup(c.p, d.addr, d.net.ChainID).merge(e).conflict; conflict != "" {
		return c.p.blocked(conflict)
	}
	if c.job == nil {
		// Read the job after the account has moved so an opening that landed between reads shows up.
		rec, err := d.ownOpeningJob(ctx, c.p)
		switch {
		case err == nil && c.indexed && c.code != 0:
			return c.p.blocked("the job conflicts with the indexed result code")
		case err == nil:
			c.job = &rec
		case !errors.Is(err, errNotFound):
			return c.p.blocked("the job could not be read: " + err.Error())
		}
	}
	if c.job == nil {
		if c.code == 0 {
			return c.p.blocked("the indexed opening succeeded but its job is not readable")
		}
		return d.record(c.p.jid, "failed-in-block", fmt.Sprintf("code=%d", c.code))
	}
	if err := d.record(c.p.jid, "opened", fmt.Sprintf("found later; fee_udndr=%d", c.job.Fee)); err != nil {
		return err
	}
	occupants[e.slot] = e
	d.say("job %s from an earlier run is open on chain with an escrow: it is not touched by this run", c.p.jid)
	return nil
}

func (d *device) resolvePending(ctx context.Context, p pendingOpen, acct account, occupants openingEvidence) (bool, error) {
	known := occupants.lookup(p, d.addr, d.net.ChainID)
	if known.conflict != "" {
		return false, p.blocked(known.conflict)
	}
	opened := known
	if opened.hash == "" {
		legacy := occupants.lookup(p, "", d.net.ChainID)
		if legacy.conflict == "" && legacy.opened {
			opened = legacy
		}
	}
	if opened.opened && !strings.EqualFold(opened.hash, p.hash) && acct.Sequence > p.seq {
		rec, err := d.ownOpeningJob(ctx, p)
		switch {
		case err == nil:
			if err := d.finishClaim(ctx, occupants, openingClaim{p: p, job: &rec}); err != nil {
				return false, err
			}
			return true, nil
		case !errors.Is(err, errNotFound):
			return false, p.blocked("the job could not be read: " + err.Error())
		}
		// A legacy entry can belong to a different account sharing the journal.
		// Two unnamed entries also occur in journals that predate the client field.
		sameAccount := opened.slot.client == d.addr
		if !sameAccount {
			owner, err := d.node.job(ctx, opened.jid)
			sameAccount = err == nil && owner.Client == d.addr || errors.Is(err, errNotFound) && p.client == ""
		}
		if sameAccount {
			if err := d.record(p.jid, "open-abandoned", sequenceTakenBy+opened.hash); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	if acct.Sequence > p.seq && p.chain != "" {
		return true, d.resolveIndexedOpening(ctx, p, acct, occupants, known)
	}
	if p.readErr != nil && (p.jobUnreadable || acct.Sequence != p.seq) {
		return false, p.blocked(p.readErr.Error())
	}

	return false, nil
}

func (d *device) resolveIndexedOpening(ctx context.Context, p pendingOpen, acct account, occupants openingEvidence, known sequenceEvidence) error {
	occupant, err := d.sequenceOccupant(ctx, p.chain, p.seq, acct.Number)
	if err != nil {
		return p.blocked("no proof for the account sequence: " + err.Error())
	}
	if known.hash != "" && !strings.EqualFold(occupant.Hash, known.hash) {
		why := fmt.Sprintf("the sequence index names %s, but the journal records %s for job %s", occupant.Hash, known.hash, known.jid)
		if known.line > 0 && !known.opened {
			why += fmt.Sprintf(". Verify job %s and both transactions on a trusted node. If the abandonment was wrong, back up %s and delete line %d only if its full content matches %q. Keep the final newline, save the journal and retry", known.jid, d.journal.path, known.line, known.lineText)
		}
		return p.blocked(why)
	}
	current, err := d.node.account(ctx, d.addr)
	if err != nil {
		return p.blocked("the account could not be read: " + err.Error())
	}
	if current.Number != acct.Number || current.Sequence < acct.Sequence {
		return p.blocked("the account changed or its sequence went back during the lookup")
	}
	if strings.EqualFold(occupant.Hash, p.hash) {
		return d.finishClaim(ctx, occupants, openingClaim{p: p, code: occupant.Code, indexed: true})
	}
	if _, err := d.ownOpeningJob(ctx, p); err == nil {
		return p.blocked("the job exists but the index names a different opening")
	} else if errors.Is(err, errWrongJob) || errors.Is(err, errForeignOpening) ||
		!errors.Is(err, errNotFound) && (!p.jobUnreadable || p.hashUnavailable) {
		return p.blocked("the job could not be read: " + err.Error())
	}
	if err := d.record(p.jid, "open-abandoned", sequenceTakenBy+occupant.Hash); err != nil {
		return err
	}

	slot := chainSequence{p.chain, d.addr, p.seq}
	occupants[slot] = sequenceEvidence{slot: slot, jid: p.jid, hash: occupant.Hash}
	return nil
}

func (d *device) pinOpenings(cand []pendingOpen, sequence, height uint64) (*uint64, error) {
	if len(cand) == 0 {
		return nil, nil
	}
	for _, p := range cand[1:] {
		if p.seq != cand[0].seq {
			return nil, p.blocked("several earlier openings are pending at different sequences")
		}
	}
	if sequence != cand[0].seq {
		return nil, cand[0].blocked(fmt.Sprintf("the account's sequence is %d, the opening was signed at %d and nothing proves what became of it", sequence, cand[0].seq))
	}
	for _, p := range cand {
		step, why := "open-released", "pending: the next open-job is signed at its sequence, and the entry stays until it is proven"
		if p.limit > 0 && height > p.limit {
			step, why = "open-expired", fmt.Sprintf("the chain is at height %d, past the timeout height %d of the transaction: not a proof, the entry stays pending and the next open-job is signed at its sequence", height, p.limit)
		}
		if p.step != step {
			if err := d.record(p.jid, step, why); err != nil {
				return nil, err
			}
		}
	}
	seq := cand[0].seq
	return &seq, nil
}

// chainHeightBeyondTwice is the chain's height as two reads in a row agree on it: the lower of the
// two, and an error when the second is below the first (a height that goes back is not one to trust).
func (d *device) chainHeightBeyondTwice(ctx context.Context) (uint64, error) {
	h1, err := d.node.height(ctx)
	if err != nil {
		return 0, err
	}
	h2, err := d.node.height(ctx)
	if err != nil {
		return 0, err
	}
	if h2 < h1 {
		return 0, fmt.Errorf("the node reported heights %d then %d", h1, h2)
	}
	return h1, nil
}
