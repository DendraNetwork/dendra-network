package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"math"
	"math/big"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Waiting for the answer, settling, and the pricing of a job. Two entry points, the two the
// gateway's pricing modes name: a flat rate (quick) and pricing by real work in two phases,
// a maximal escrow then the tokens actually produced (quickMetered).
//
// Content travels only encrypted: the prompt is sealed to the committee's on-chain keys and
// deposited at the relay, the answers are opened with the session keys of the job. The chain
// only ever sees metadata and a hash.

const (
	commitWait      = 180 // seconds of commit wait before the last settlement attempt
	settleThreshBps = 7000
	openJobTimeout  = 45 // seconds the assigned-committee poll may wait for the seed reveal

	answerMax    = 600 * time.Second // the longest wait for an answer when DENDRA_TIMEOUT is not set
	answerMargin = 2                 // blocks left to a miner between its answer and the end of its job
	answerLook   = 5                 // seconds between two looks at the height of the chain
	answerStill  = time.Minute       // for a height that does not grow: such a chain pays nobody
)

// Unknown keeps an unread confirmation separate from a readable unpaid job.
type settleOut struct {
	sequenceRefused bool
	Settled         bool
	Unknown         bool
	Reason          string
	until           time.Time // set when the settlement may still enter a block, up to this time (unordered.go)
}

// jobResult is everything one completed (or refused) job carries back to the gateway. The
// zero values are the fields the flat rate leaves out; the response builder reads it with
// that in mind.
type jobResult struct {
	screened     bool // The private runner accepts the output before arranging payment.
	ServedModel  string
	BeforeEscrow bool
	Err          string // the submit refused; the message is for the operator, never the client
	JID          string
	Committee    []string
	Results      map[string]*string // mid -> the opened answer, nil when none came back
	Answer       *string            // nil when no answer came back
	Settle       *settleOut
	Beacon       string
	InTok        int64
	OutTok       int64
	Truncated    bool
	RepInTok     int64 // miner self-declared: telemetry, never the money
	RepOutTok    int64
	FeeEscrow    *int64 // the flat rate leaves both fees out; the client reads them as unknown
	FeeActual    *int64
	GasUdndr     *int64        // the fees of the free question's transactions, as read (runFree)
	queued       bool          // the settlement queue pays this job after the reply (settle_queue.go)
	opened       *openedAnswer // for the reader of this answer alone (proof.go)
	waited       time.Duration // up to the answer, or to the end of the wait; the payment is not in it
}

// jobRunner is the client engine the gateway calls, as an interface so a test can replace it
// the way the prototype's bench replaces the two entry points.
type jobRunner interface {
	quick(prompt string, fee, reward int64, client, model string, timeoutS int) (*jobResult, error)
	quickMetered(prompt string, base, perToken, outAllow int64, client, model string, timeoutS int) (*jobResult, error)
}

// modelLister is what GET /v1/models asks of the job engine, when it can answer: the work models
// the chain accepts and whether its registry is enforced. An engine that cannot (a test stub)
// leaves the gateway announcing its own alias.
type modelLister interface {
	advertisedModels() (ids []string, enforced bool, err error)
}

func (n *networkJobs) advertisedModels() ([]string, bool, error) {
	return n.chain.advertisedModels()
}

// submitError is a refusal of the submission itself: the job did not open, or the prompt was
// never sealed. It reads back as the draft's {"error": ...} return, and the gateway answers
// it as a failed job, never as a crash.
type submitError struct{ msg string }

func (e *submitError) Error() string { return e.msg }

type beforeEscrowError struct{ error }

// submission is a job that opened: its id, the committee, the session keys (kept to open the
// answers), and the members the sealed prompt never reached.
type submission struct {
	fromV105    bool // set only when resuming a v1.0.5 pending journal entry
	servedModel string
	jid         string
	height      int64 // the block that holds the opening, 0 when it was not read
	committee   []string
	keys        map[string][]byte
	promptNonce map[string][]byte // the nonce of the prompt sealed for each member
	beacon      string
	undelivered []string
	offer       seal.Offer              // of the prompts (search_answer.go)
	saysSearch  map[string]bool         // the members that left the word that they can search beside their answer
	opened      map[string]openedAnswer // for the proof of the answer (proof.go); nil keeps nothing
}

// networkJobs is the real engine: it speaks to the chain and to the relay.
type networkJobs struct {
	cfg    *config
	chain  *chainClient
	relay  *relayClient
	signer *relaySigner
	logf   func(string, ...any)

	settlements  *settleQueue // nil settles before the reply
	onlyAnswered bool         // settleOnlyAnswered
	reply        *liveReply   // of the one question this engine was copied for, when its reader wants the words live
	asking       *searchAsk   // of that question, when its reader wants a search
	share        *searchShare // nil counts nothing
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// submitJob opens a job (escrow), reads the committee the chain drew, seals the prompt to
// each member's on-chain key and deposits it at the relay. The authoritative encryption key
// is the one anchored on chain, signed by the miner's own key: the one announced at the relay
// is substitutable, and sealing to it would be a prompt MITM.
func (n *networkJobs) submitJob(prompt string, fee int64, client, model string, k int, maxOut int64, meter ...*txMeter) (*submission, error) {
	jid := fmt.Sprintf("job%d", time.Now().UnixMilli())
	if len(meter) > 0 && meter[0] != nil {
		// Two free questions may open in the same millisecond; the id of a metered job carries a
		// random suffix so that the second is never refused in the block as a duplicate.
		jid += "x" + randHex(4)
	}
	if len(meter) > 0 && meter[0] != nil && meter[0].workloadID != "" {
		jid = meter[0].workloadID
	}
	if !reJID.MatchString(jid) || strings.Contains(jid, "__") {
		return nil, &submitError{"invalid jid (alphanumeric/underscore, no '__')"}
	}
	var m *txMeter
	if len(meter) > 0 {
		m = meter[0]
	}
	opening := m
	if opening == nil {
		opening = &txMeter{}
	}
	served, err := n.chain.openJobModel(jid, fee, client, model, opening)
	if err != nil {
		// Keep the opening guard and whether the transaction was sent.
		var before *beforeEscrowError
		if errors.As(err, &before) || openingRefusal(err) != nil {
			return nil, err
		}
		return nil, &submitError{err.Error()}
	}
	poll := 2 * time.Second
	if n.chain.useREST() { // one local read, where the CLI starts a process
		poll = 500 * time.Millisecond
	}
	comm, err := n.chain.assignedCommittee(jid, k, openJobTimeout, poll)
	if err != nil {
		var before *beforeEscrowError
		if errors.As(err, &before) {
			return nil, err
		}
		return nil, &submitError{err.Error()}
	}
	m.reached(stageCommittee)
	if m != nil && m.workloadID != "" && len(comm) > 0 {
		at := time.Now().UTC()
		m.drawTime = &at
		m.primary = comm[0]
	}
	// The keys are read now, never remembered: an operator replaces a leaked key, and a prompt
	// sealed to the key it replaced is one its miner cannot open.
	var onchainPub map[string]string
	miners, ok := n.chain.registeredMiners()
	if ok {
		onchainPub = map[string]string{}
		for _, m := range miners {
			onchainPub[m.id] = m.encPubkey
		}
	} else {
		onchainPub = map[string]string{}
		for _, mid := range comm {
			pub, ok := n.chain.anchoredEncPubkey(mid)
			if !ok {
				return nil, &submitError{fmt.Sprintf("neither the miner registry nor the record of committee member %s "+
					"could be read: its on-chain encryption key is unknown -> the prompt was not sealed (job %s is open "+
					"on chain, its fee escrowed)", mid, jid)}
			}
			onchainPub[mid] = pub
		}
		n.logf("job %s: the miner registry could not be read -> each committee member's key was read from its own on-chain record", jid)
	}
	beacon := n.chain.getBeacon(jid)
	keys := map[string][]byte{}
	nonces := map[string][]byte{}
	var undelivered []string
	for _, mid := range comm {
		cpub := onchainPub[mid]
		var pubHex string
		if cpub != "" {
			if rp := n.relay.get("pub", mid, 10); rp != nil {
				if relayPub := strField(rp, "pub"); relayPub != "" && relayPub != cpub {
					n.logf("WARNING: relay pubkey != on-chain pubkey for %s -> relay ignored (anti-MITM)", mid)
				}
			}
			pubHex = cpub
		} else if n.cfg.requireOnchainPub {
			return nil, &submitError{fmt.Sprintf("miner %s has no on-chain anchored pubkey (strict mode) -> refused", mid)}
		} else {
			rp := n.relay.get("pub", mid, 10)
			if rp == nil {
				return nil, &submitError{fmt.Sprintf("public key of miner %s not found (neither on-chain nor at the relay)", mid)}
			}
			n.logf("WARNING: %s has no on-chain pubkey -> falling back to the relay pubkey (unauthenticated)", mid)
			pubHex = strField(rp, "pub")
		}
		pub, err := hex.DecodeString(pubHex)
		if err != nil {
			return nil, fmt.Errorf("the anchored key of %s is not hex: %w", mid, err)
		}
		sub, key, err := sealPromptOffering(jid, pub, prompt, n.cfg.sealPad, n.asking.offerNow())
		if err != nil {
			return nil, err
		}
		keys[mid] = key
		nonces[mid] = sub.sealedPrompt.nonce
		// The fee is already escrowed when this runs; this deposit is what hands the sealed
		// prompt to the miner. "exists" counts as delivered: the store is write-once, so a
		// retry after a lost response answers 409 while the sealed prompt sits there readable.
		st := "refused"
		for attempt := 0; attempt < 3; attempt++ {
			// The relay counts requests over a few seconds: a retry with no pause meets the same refusal.
			time.Sleep(time.Duration(attempt) * time.Second)
			body := map[string]any{
				"client_eph_pk": hex.EncodeToString(sub.clientEphPK),
				"nonce":         hex.EncodeToString(sub.sealedPrompt.nonce),
				"ct":            hex.EncodeToString(sub.sealedPrompt.ct),
				"max_out":       maxOut,
			}
			if n.reply != nil && mid == comm[0] { // only the primary writes for the reader
				if hash, ok := live.TokenHash(live.Token(key, jid, mid)); ok {
					body[live.BodyField] = hash
				}
			}
			st = n.relay.putStatus("req", jid+"__"+mid, body, mid, 0, n.signer)
			if st == "ok" || st == "exists" {
				break
			}
		}
		if st != "ok" && st != "exists" {
			undelivered = append(undelivered, mid)
			n.logf("the relay refused the sealed request for %s on job %s: this miner has not been handed the prompt "+
				"and cannot answer. The fee is already escrowed on chain.", mid, jid)
		}
	}
	// The keys come back even when a deposit failed: whatever did reach a miner can still be
	// decrypted, and dropping the keys would make a partially delivered job unreadable on top
	// of being partial.
	if len(undelivered) > 0 {
		n.logf("job %s: %d/%d committee member(s) were never handed the prompt -> %s",
			jid, len(undelivered), len(comm), strings.Join(undelivered, ", "))
	} else {
		m.reached(stageDeposit)
	}
	return &submission{servedModel: served, jid: jid, height: openingHeight(opening), committee: comm, keys: keys, promptNonce: nonces, beacon: beacon, undelivered: undelivered,
		offer: n.asking.offerNow(), saysSearch: map[string]bool{}, opened: map[string]openedAnswer{}}, nil
}

// jobResults opens the answers available at the relay. A missing or undecryptable answer is
// nil: the poll decides on what is really there.
func (n *networkJobs) jobResults(sub *submission, private ...*txMeter) map[string]*string {
	out, _ := n.awaitResults(sub, time.Time{}, private...)
	return out
}

// awaitResults is one look at every answer. The relay may hold it for the ones that are not there, up to the deadline;
// held says that it did.
func (n *networkJobs) awaitResults(sub *submission, deadline time.Time, private ...*txMeter) (out map[string]*string, held bool) {
	out = map[string]*string{}
	for _, mid := range sub.committee {
		out[mid] = nil
		r, proof, waited := n.relay.result(sub.jid+"__"+mid, waitUntil(deadline))
		held = held || waited
		if r == nil {
			continue
		}
		nonce, errNonce := hex.DecodeString(strField(r, "nonce"))
		ct, errCt := hex.DecodeString(strField(r, "ct"))
		if errNonce != nil || errCt != nil {
			continue
		}
		text, err := sub.openAnswer(n.asking, mid, sealed{nonce: nonce, ct: ct})
		if err != nil {
			continue
		}
		out[mid] = &text
		sub.keepOpened(mid, sealed{nonce: nonce, ct: ct}, proof)
		if can, _ := r["web_search"].(bool); can && sub.saysSearch != nil {
			sub.saysSearch[mid] = true
		}
		if len(private) > 0 && private[0] != nil && mid == private[0].primary && text != "" {
			private[0].observePrimary(r)
		}
	}
	return out, held
}

// waitResults looks until every member's answer is in, or the deadline passes. A committee
// member that never answers is a fact the caller reads in the result, never an error.
func (n *networkJobs) waitResults(sub *submission, timeoutS int, private ...*txMeter) map[string]*string {
	deadline := time.Now().Add(time.Duration(timeoutS) * time.Second)
	results := map[string]*string{}
	if timeoutS <= 0 {
		return results
	}
	for {
		var held bool
		started := time.Now()
		results, held = n.awaitResults(sub, deadline, private...)
		all := true
		for _, mid := range sub.committee {
			if results[mid] == nil {
				all = false
				break
			}
		}
		if all || !time.Now().Before(deadline) {
			return results
		}
		time.Sleep(relayPause(started, held))
	}
}

// waitAnswer is waitResults, then a longer wait while nobody has answered and the chain can still pay the job: a miner that
// answers late is paid for it, and the reader should have what was paid. An operator who set DENDRA_TIMEOUT chose the wait:
// it is not made longer.
func (n *networkJobs) waitAnswer(sub *submission, timeoutS int) map[string]*string {
	started := time.Now()
	results := n.waitResults(sub, timeoutS)
	silent := func() bool {
		for _, answer := range results {
			if answer != nil {
				return false
			}
		}
		return true
	}
	if timeoutS <= 0 || n.cfg.timeoutSet || !silent() || len(sub.undelivered) >= len(sub.committee) {
		return results
	}
	last := n.chain.payableUntil(sub.height)
	var head int64
	for grew := time.Now(); last > 0 && silent(); {
		if now := n.chain.heightNow(); now > head {
			head, grew = now, time.Now()
		}
		left := answerMax - time.Since(started)
		if left < time.Second || head >= last || time.Since(grew) >= answerStill {
			break
		}
		results = n.waitResults(sub, int(min(answerLook, left/time.Second)))
	}
	return results
}

// payableUntil is the last block up to which an answer to a job opened at this height is worth waiting for, 0 when that is
// not known. From job_early_expiry_blocks after the opening on, anybody can have a job that nobody served closed without a
// payment (x/jobs/keeper/msg_server_declare_unserved.go::DeclareUnserved).
func (c *chainClient) payableUntil(opened int64) int64 {
	params, _ := c.jobsParams()
	value, _ := gField(params, "job_early_expiry_blocks", "jobEarlyExpiryBlocks")
	blocks, ok := uintField(value)
	if !ok || opened <= 0 || blocks <= answerMargin || blocks > math.MaxInt64-opened {
		return 0
	}
	return opened + blocks - answerMargin
}

// heightNow is the height of the chain, 0 when it cannot be read.
func (c *chainClient) heightNow() int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	head, err := c.latestHeight(ctx)
	if err != nil {
		return 0
	}
	return head
}

// canonicalAnswer is the answer given by the most members that answered at all. A tie goes
// to the answer that arrived first, as the count of the prototype does.
func canonicalAnswer(committee []string, results map[string]*string) *string {
	counts := map[string]int{}
	var order []string
	for _, mid := range committee {
		v := results[mid]
		if v == nil || *v == "" {
			continue
		}
		if _, seen := counts[*v]; !seen {
			order = append(order, *v)
		}
		counts[*v]++
	}
	best, bestN := "", 0
	for _, v := range order {
		if counts[v] > bestN {
			best, bestN = v, counts[v]
		}
	}
	if bestN == 0 {
		return nil
	}
	return &best
}

// jobTokens reads the tokens the miners reported to the relay, committee median. Telemetry
// only: the money is billed on what the client can verify, and the miner's figures travel
// outside the encryption, so a malicious committee could inflate them up to the escrow cap.
func (n *networkJobs) jobTokens(jid string, committee []string) (int64, int64) {
	var ins, outs []int64
	for _, mid := range committee {
		r := n.relay.get("res", jid+"__"+mid, 1)
		if r == nil {
			continue
		}
		in, okIn := intField(r, "in_tok")
		out, okOut := intField(r, "out_tok")
		if okIn && okOut {
			ins = append(ins, in)
			outs = append(outs, out)
		}
	}
	return median(ins), median(outs)
}

func median(a []int64) int64 {
	if len(a) == 0 {
		return 0
	}
	s := append([]int64{}, a...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// settleWhenReady settles a job before its reply (settle_queue.go::settleQueue.payFirst). true: its
// miner is not paid yet, and the queue follows it.
func (n *networkJobs) settleWhenReady(sub *submission, reward int64, client string, unanswered bool, meter *txMeter, maxTries int) (*settleOut, bool, error) {
	if n.settlements == nil {
		s, err := n.chain.settleWhenReadyMetered(sub.jid, reward, sub.committee, client, meter, maxTries)
		return s, false, err
	}
	return n.settlements.payFirst(sub.jid, reward, sub.committee, client, unanswered, meter, maxTries)
}

// settleWhenReadyMetered waits until the required commits are anchored, then settles, retrying while
// the deadline holds. The threshold is mode-aware: in optimistic mode only the primary
// commits, so a threshold set on the full committee would expire on every job for nothing.
// It records its broadcasts in the meter and sends
// at most maxTries settlements (0 is no bound): every settlement included in a block pays its
// fee, whether it settled or not, and the free budget reserves the gas of a bounded number.
func (c *chainClient) settleWhenReadyMetered(jid string, reward int64, committee []string, client string, meter *txMeter, maxTries int) (*settleOut, error) {
	return c.settleWhenReadyUntil(context.Background(), commitWait*time.Second, jid, reward, committee, client, meter, maxTries)
}

// settleWhenReadyUntil is settleWhenReadyMetered with its wait for a commit, which stop also ends.
// A settlement already sent is followed to its verdict all the same.
func (c *chainClient) settleWhenReadyUntil(stop context.Context, wait time.Duration, jid string, reward int64, committee []string, client string, meter *txMeter, maxTries int) (*settleOut, error) {
	need := len(committee)
	if c.verificationMode() == 1 {
		need = 1
	}
	tries := 0
	last := &settleOut{Reason: "no settlement was sent: the bound of attempts is zero"}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) && stop.Err() == nil {
		if maxTries > 0 && tries >= maxTries {
			return last, nil
		}
		if last.Unknown { // the job was not read after the last settlement: no other is sent before it is
			paid, known := c.jobSettlementStatus(jid)
			if last.Settled, last.Unknown = paid, !known; paid {
				return last, nil
			}
		}
		if !last.Unknown && c.commitsAnchored(jid, committee, meter) >= need {
			meter.reached(stageCommit)
			tries++
			s, err := c.settleMetered(jid, reward, client, settleThreshBps, meter)
			if err != nil {
				return nil, err
			}
			if s.Settled || !s.until.IsZero() || c.cfg.workloadGate && s.Unknown {
				return s, nil
			}
			last = s
		}
		select {
		case <-stop.Done():
		case <-time.After(3 * time.Second):
		}
	}
	if stop.Err() != nil || last.Unknown || maxTries > 0 && tries >= maxTries {
		return last, nil
	}
	// The commit may have arrived at the very end: one last attempt.
	return c.settleMetered(jid, reward, client, settleThreshBps, meter)
}

// commitsAnchored counts the miners of the committee whose commit is on chain. The meter, which can be nil, sees each of them.
func (c *chainClient) commitsAnchored(jid string, committee []string, meter *txMeter) int {
	anchored := 0
	for _, mid := range committee {
		if commit, got := c.anchoredCommit(jid + "__" + mid); got == readThere {
			meter.sawCommit(c, jid, commit)
			anchored++
		}
	}
	return anchored
}

// nobodyCommitted says that the chain holds no commit of these miners, by its own answer for each.
func (c *chainClient) nobodyCommitted(jid string, committee []string) bool {
	for _, mid := range committee {
		if c.readCommit(jid+"__"+mid) != readAbsent {
			return false
		}
	}
	return true
}

func (n *networkJobs) quick(prompt string, fee, reward int64, client, model string, timeoutS int) (*jobResult, error) {
	mode := n.chain.verificationMode()
	if mode < 0 {
		return nil, &beforeEscrowError{errors.New("verification mode could not be read")}
	}
	k := n.chain.submitCommitteeK()
	sub, err := n.submitJob(prompt, fee, client, model, k, n.cfg.outputLimit())
	if err != nil {
		return submitRefused(err)
	}
	results := n.waitAnswer(sub, timeoutS)
	answer := canonicalAnswer(sub.committee, results)
	r := &jobResult{
		ServedModel: sub.servedModel, JID: sub.jid, Committee: sub.committee, Results: results,
		Answer: answer, Beacon: sub.beacon, opened: sub.openedFor(answer, results),
	}
	if r.Answer == nil && n.onlyAnswered {
		return r, nil
	}
	meter := &txMeter{}
	meter.compareLater(sub.jid, r.opened, n.chain.knownWeights(sub.servedModel))
	if r.Settle, _, err = n.settleWhenReady(sub, reward, client, r.Answer == nil, meter, workloadbudget.MaxSettlements); err != nil {
		return nil, err
	}
	return r, nil
}

// quickMetered prices by real work, in two phases: escrow the maximum
// (base + price/token x (input tokens + capped output)), then settle on the tokens actually
// produced. The miner is paid per token actually generated; the escrow covers the maximum.
func (n *networkJobs) quickMetered(prompt string, base, perToken, outAllow int64, client, model string, timeoutS int) (*jobResult, error) {
	mode := n.chain.verificationMode()
	if mode < 0 {
		return nil, &beforeEscrowError{errors.New("verification mode could not be read")}
	}
	k := n.chain.submitCommitteeK()
	inTok := max64(1, int64(runeLen(prompt))/4) // about four characters per token
	feeMax := base + perToken*(inTok+outAllow)  // escrowed upper bound
	sub, err := n.submitJob(prompt, feeMax, client, model, k, outAllow)
	if err != nil {
		return submitRefused(err)
	}
	results := n.waitAnswer(sub, timeoutS)
	answer := canonicalAnswer(sub.committee, results)
	repIn, repOut := n.jobTokens(sub.jid, sub.committee)
	// Bill on what the client can verify: it sent the prompt and opened the response.
	inTok = max64(1, int64(runeLen(prompt))/4)
	billOut := int64(1)
	if answer != nil {
		billOut = max64(1, int64(runeLen(*answer))/4)
	}
	truncated := billOut >= outAllow // a client-verifiable proxy for the cap being reached
	outTok := min64(outAllow, billOut)
	actualFee := min64(base+perToken*(inTok+outTok), feeMax) // never above the escrow
	reward := max64(1, actualFee/int64(k))
	// The chain ignores the reward argument in both modes: SettleSemantic shares the whole
	// escrow less the burn among the winners (msg_server_settle_semantic.go, `per :=
	// distributable / uint64(nWin)`, only the remainder of the division going back), and
	// settleOptimistic pays it whole. The cost is the escrow, never reward x k.
	feeActual := feeMax
	feeEscrow := feeMax
	r := &jobResult{
		ServedModel: sub.servedModel, JID: sub.jid, Committee: sub.committee, Results: results, Answer: answer,
		Beacon: sub.beacon, InTok: inTok, OutTok: outTok, Truncated: truncated,
		RepInTok: repIn, RepOutTok: repOut, FeeEscrow: &feeEscrow, FeeActual: &feeActual, opened: sub.openedFor(answer, results),
	}
	if answer == nil && n.onlyAnswered {
		return r, nil
	}
	meter := &txMeter{}
	meter.compareLater(sub.jid, r.opened, n.chain.knownWeights(sub.servedModel))
	if r.Settle, _, err = n.settleWhenReady(sub, reward, client, r.Answer == nil, meter, workloadbudget.MaxSettlements); err != nil {
		return nil, err
	}
	return r, nil
}

// freeSettleTries bounds the settlements one free question sends (settleWhenReadyMetered).
const freeSettleTries = workloadbudget.PricedSettlements

// quickPriced runs one free question at a fixed escrow, the registry price of the question
// (pricing.go::questionFee), and records every broadcast in the meter. The chain pays the whole
// escrow whatever the reward argument, in both modes (SettleSemantic, settleOptimistic), so the
// cost reported is the escrow. The settlement queue pays the job after the reply (settle_queue.go);
// when it cannot take the job, the payment comes first.
func (n *networkJobs) quickPriced(prompt string, fee, outAllow int64, client, model string, timeoutS int, meter *txMeter) (*jobResult, error) {
	asked := time.Now()
	mode := n.chain.verificationMode()
	if mode < 0 {
		return nil, &beforeEscrowError{errors.New("verification mode could not be read")}
	}
	// In optimistic mode the opening simulation runs the chain's full work draw eligibility check.
	if meter != nil && meter.workloadID != "" && mode != 1 {
		return nil, &beforeEscrowError{errors.New("the opening simulation cannot certify a drawable primary in this verification mode")}
	}
	if n.reply != nil && mode != 1 { // several answers and a vote: no single text to show before it
		plain := *n
		plain.reply = nil
		n = &plain
	}
	k := n.chain.submitCommitteeK()
	sub, err := n.submitJob(prompt, fee, client, model, k, outAllow, meter)
	if err != nil {
		return submitRefused(err)
	}
	if n.asking != nil {
		n.asking.opened = len(sub.committee) > 0 && !slices.Contains(sub.undelivered, sub.committee[0])
	}
	if meter != nil && meter.workloadID != "" {
		if len(sub.committee) == 0 {
			return nil, errors.New("missing private primary")
		}
		pending := pendingResult{
			Job: sub.jid, Model: model, Primary: sub.committee[0], Key: sub.keys[sub.committee[0]], PromptNonce: sub.promptNonce[sub.committee[0]],
			Input: promptTokens(prompt), Limit: outAllow, Fee: fee, OpenUntil: meter.openUntil,
			DrawTime: meter.drawTime, Committee: sub.committee, Beacon: sub.beacon,
		}
		meter.updateReceipt(&pending.Opening)
		if err := pending.save(n.cfg.homeDir); err != nil {
			return nil, err
		}
		primary := pending.submission()
		result := n.waitResults(primary, timeoutS, meter)
		return n.finishPrivate(&pending, result[primary.committee[0]], client, meter)
	}
	stopWords := n.reply.follow(n.relay, sub)
	results := n.waitAnswer(sub, timeoutS)
	stopWords()
	answer := canonicalAnswer(sub.committee, results)
	waited := time.Since(asked)
	for miner, text := range results {
		if text != nil && *text != "" {
			n.countSearch(sub, miner, sub.saysSearch[miner])
		}
	}
	if answer != nil {
		meter.reached(stageAnswer)
	}
	repIn, repOut := n.jobTokens(sub.jid, sub.committee)
	inTok := promptTokens(prompt)
	billOut := int64(1)
	if answer != nil {
		billOut = max64(1, int64(runeLen(*answer))/4)
	}
	truncated := billOut >= outAllow
	outTok := min64(outAllow, billOut)
	// The cost is the escrow in both modes, as in quickMetered: the chain shares it whole
	// whatever the reward argument.
	feeActual := fee
	feeEscrow := fee
	r := &jobResult{
		ServedModel: sub.servedModel, JID: sub.jid, Committee: sub.committee, Results: results, Answer: answer,
		Beacon: sub.beacon, InTok: inTok, OutTok: outTok, Truncated: truncated,
		RepInTok: repIn, RepOutTok: repOut, FeeEscrow: &feeEscrow, FeeActual: &feeActual, waited: waited, opened: sub.openedFor(answer, results),
	}
	if answer == nil && n.onlyAnswered {
		return r, nil
	}
	meter.compareLater(sub.jid, r.opened, n.chain.knownWeights(sub.servedModel))
	record := queuedSettlement{Client: client, Height: openingHeight(meter), Unanswered: answer == nil}
	if r.queued = n.settlements.add(sub.jid, sub.committee, meter, record); r.queued {
		return r, nil
	}
	reward := max64(1, fee/int64(max(1, len(sub.committee))))
	if r.Settle, r.queued, err = n.settleWhenReady(sub, reward, client, answer == nil, meter, freeSettleTries); err != nil {
		return nil, err
	}
	return r, nil
}

// submitRefused sorts a submission failure: a refusal is a failed job (the draft's
// {"error": ...} return), anything else is an exception the gateway reports as an upstream
// error.
func submitRefused(err error) (*jobResult, error) {
	var se *submitError
	if errors.As(err, &se) {
		return &jobResult{Err: se.msg}, nil
	}
	return nil, err
}

// errTypeName names the kind of a failure for the error meta, the way the prototype carries
// the exception class name: the kind of the failure, never its message.
func errTypeName(err error) string {
	if err == nil {
		return ""
	}
	return reflect.TypeOf(err).String()
}

// outcome is what runDendra hands the response builder: the answer text, the failure marker
// when the job failed, and the client result a success reads its metadata from.
type outcome struct {
	tryNextFreeModel bool
	notAdmitted      bool // the ledger refused the question before anything was sent
	fail             *failureMark
	res              *jobResult
	errName          string
}

type failureMark struct {
	http int
	code string
}

// runDendra routes one chat request through the network: the free tier reserves its quota
// before the job, the pricing mode picks the engine, and every failing path writes the
// failure marker that decides the status. A failure returned as a successful completion
// would make no client raise or retry, so the marker is written, never inferred from an
// absent field.
func (g *gateway) runDendra(msgs []chatMessage, model, ip, acct string) (string, outcome) {
	prompt := messagesToPrompt(msgs)
	outAllow := g.cfg.outAllow
	if !g.cfg.freeTier {
		outAllow = g.cfg.paidOutAllow
	}
	key := acct
	if key == "" {
		key = ip
	}
	est := max64(1, int64(runeLen(prompt))/4) + outAllow // a high estimate: what the escrow covers
	client := g.cfg.paidClient
	if g.cfg.freeTier {
		ok, why := g.quota.reserve(key, est, g.cfg.dynPricing)
		if !ok && why == quotaUnsaved {
			return "[Free tier] the gateway could not record the quota, so it serves no free request now (please retry later).",
				outcome{fail: &failureMark{http: 503, code: "quota_unavailable"}}
		}
		if !ok {
			return "[Free tier] " + why + ". Try again tomorrow (or switch to paid mode).",
				outcome{fail: &failureMark{http: 429, code: "quota_exhausted"}}
		}
		client = g.cfg.subsidyClient // the Reserve pays the miners instead of the user
	}
	var (
		r   *jobResult
		err error
	)
	if g.cfg.dynPricing {
		r, err = g.jobs.quickMetered(prompt, g.cfg.baseFee, g.cfg.perToken, outAllow, client, model, g.cfg.timeout)
	} else {
		r, err = g.jobs.quick(prompt, g.cfg.fee, g.cfg.reward, client, model, g.cfg.timeout)
	}
	if err != nil {
		var before *beforeEscrowError
		if g.cfg.freeTier && errors.As(err, &before) {
			g.quota.settle(key, est, 0, g.cfg.dynPricing)
		}
		// The caller's own model, refused before any escrow: it is the caller's to fix, so it is
		// told what to name instead of being sent to retry.
		if refused, ok := modelRefusal(err); ok {
			return "[Dendra] " + refused.msg,
				outcome{fail: &failureMark{http: 400, code: "model_not_accepted"}, errName: errTypeName(err)}
		}
		if refused := openingRefusal(err); refused != nil {
			return "[Dendra] " + refused.message, outcome{fail: &failureMark{http: 502, code: refused.code}}
		}
		// No raw error reaches the client.
		return "[Dendra] the network could not process the request (please retry).",
			outcome{fail: &failureMark{http: 502, code: "upstream_error"}, errName: errTypeName(err)}
	}
	if r == nil || r.Err != "" {
		if g.cfg.freeTier && r != nil && r.BeforeEscrow {
			g.quota.settle(key, est, 0, g.cfg.dynPricing)
		}
		return "[Dendra] the network could not process the request (please retry).",
			outcome{fail: &failureMark{http: 502, code: "no_result"}, res: r}
	}
	if r.Answer == nil || *r.Answer == "" {
		// The escrow may still be held, so its quota remains reserved.

		return "[Dendra] no committee response within the deadline (please retry).",
			outcome{fail: &failureMark{http: 504, code: "no_committee_response"}, res: r}
	}
	answer := *r.Answer
	toks := r.InTok + r.OutTok
	if toks <= 0 { // flat rate: estimate from the prompt and the response
		toks = max64(1, int64(runeLen(prompt))/4) + max64(1, int64(runeLen(answer))/4)
	}
	if g.cfg.freeTier {
		g.quota.settle(key, est, toks, g.cfg.dynPricing) // the real consumption replaces the estimate
	}
	return answer, outcome{res: r}
}

// pricedRunner is what the free budget asks of the job engine, beyond jobRunner: the registry,
// the prices of its models, the balance of the key that pays, and a question at a fixed escrow.
// An engine without it (a test stub of jobRunner alone) serves no free question.
type pricedRunner interface {
	registryEnforced() (bool, error)
	workModelInfo() ([]modelInfo, error)
	balanceUdndr(addr string) (int64, error)
	quickPriced(prompt string, fee, outAllow int64, client, model string, timeoutS int, meter *txMeter) (*jobResult, error)
}

func (n *networkJobs) registryEnforced() (bool, error)         { return n.chain.registryEnforced() }
func (n *networkJobs) workModelInfo() ([]modelInfo, error)     { return n.chain.workModelInfo() }
func (n *networkJobs) balanceUdndr(addr string) (int64, error) { return n.chain.balanceUdndr(addr) }

type freeModelPrice struct {
	model string
	fee   int64
}

// freePrices quotes one named model, or orders the advertised free models by the wait to expect from
// them (free_speed.go), then by this question's fee. A model freeAutoFeeRatio times dearer than the
// cheapest one is left out.
func (g *gateway) freePrices(engine pricedRunner, model string, inTok, outAllow int64) ([]freeModelPrice, *failureMark, string) {
	unavailable := &failureMark{http: 503, code: "models_unavailable"}
	unavailableMsg := "[Dendra] the models of this chain could not be read (please retry)."
	enforced, err := engine.registryEnforced()
	if err != nil {
		return nil, unavailable, unavailableMsg
	}
	auto := model == "" || model == "auto"
	refused := &failureMark{http: 400, code: "model_not_accepted"}
	notFree := &failureMark{http: 400, code: "model_not_free"}
	notFreeMsg := "[Free tier] the free tier cannot pay the price of this question on the model. Choose another model."
	if !enforced {
		if !auto && model != modelID {
			return nil, refused, "[Dendra] choose auto or " + modelID + "."
		}
		fee, ok := g.legacyFreeFee(inTok, outAllow)
		if !ok || fee <= 0 || fee > g.cfg.freeMaxFee {
			return nil, notFree, notFreeMsg
		}
		return []freeModelPrice{{modelID, fee}}, nil, ""
	}
	infos, err := engine.workModelInfo()
	if err != nil {
		return nil, unavailable, unavailableMsg
	}
	var prices []freeModelPrice
	for _, info := range infos {
		if info.id == "" || info.id == modelID || (!auto && info.id != model) {
			continue
		}
		fee, ok := questionFee(inTok, outAllow, info)
		if !ok || fee <= 0 || fee > g.cfg.freeMaxFee {
			if !auto {
				return nil, notFree, notFreeMsg
			}
			continue
		}
		if auto {
			maxFee, ok := g.freeModelMaxFee(info)
			if !ok || maxFee > g.cfg.freeMaxFee {
				continue
			}
		}
		prices = append(prices, freeModelPrice{info.id, fee})
	}
	if len(prices) == 0 {
		if !auto {
			return nil, refused, "[Dendra] the requested model is not accepted. Choose " + strings.Join(append([]string{"auto"}, infoIDs(infos)...), ", ") + "."
		}
		return nil, &failureMark{http: 503, code: "no_model"}, "[Free tier] no model is free right now."
	}
	if auto { // a faster model is worth paying for, up to a point
		cheapest := prices[0].fee
		for _, price := range prices {
			cheapest = min(cheapest, price.fee)
		}
		prices = slices.DeleteFunc(prices, func(p freeModelPrice) bool { return p.fee/freeAutoFeeRatio >= cheapest })
	}
	wait := map[string]float64{}
	for _, price := range prices {
		wait[price.model] = g.speed.estimate(price.model)
	}
	sort.Slice(prices, func(i, j int) bool {
		if a, b := wait[prices[i].model], wait[prices[j].model]; a != b {
			return a < b
		}
		if prices[i].fee == prices[j].fee {
			return prices[i].model < prices[j].model
		}
		return prices[i].fee < prices[j].fee
	})
	return prices, nil, ""
}

func (g *gateway) legacyFreeFee(inTok, outAllow int64) (int64, bool) {
	total := new(big.Int).Mul(big.NewInt(g.cfg.perToken), big.NewInt(inTok+outAllow))
	total.Add(total, big.NewInt(g.cfg.baseFee))
	return total.Int64(), total.IsInt64() && total.Sign() > 0
}

func (g *gateway) freeReservation(fee int64) (int64, bool) {
	reservation := new(big.Int).Mul(big.NewInt(g.cfg.gasReserve), big.NewInt(1+freeSettleTries))
	reservation.Add(reservation, big.NewInt(fee))
	return reservation.Int64(), reservation.IsInt64() && reservation.Sign() > 0
}

func infoIDs(infos []modelInfo) []string {
	ids := make([]string, 0, len(infos))
	for _, m := range infos {
		ids = append(ids, m.id)
	}
	return ids
}

// runFree tries another model only after the meter proves the opening made no escrow.
func (g *gateway) runFree(msgs []chatMessage, model, bucket, credential string, outAllow int64) (string, outcome) {
	engine, ok := g.jobs.(pricedRunner)
	if !ok || g.gwAddr == "" {
		return "[Free tier] the free tier is not available now.", outcome{fail: &failureMark{http: 503, code: "free_budget_empty"}}
	}
	prompt := messagesToPrompt(msgs)
	inTok := promptTokens(prompt)
	prices, fail, msg := g.freePrices(engine, model, inTok, outAllow)
	if fail != nil {
		return msg, outcome{fail: fail}
	}
	ask := questionAsk{
		id:      "q" + randHex(8),
		buckets: []string{"ip:" + bucket, credential},
		tokens:  inTok + outAllow,
	}
	var answer string
	var out outcome
	if g.asking.wanted() {
		var done bool
		if answer, out, prices, done = g.runFreeSearch(engine, prompt, model, inTok, outAllow, prices, &ask); done {
			return answer, out
		}
	}
	for _, price := range prices {
		answer, out = g.runFreeModel(engine, prompt, outAllow, price, &ask)
		if !out.tryNextFreeModel {
			break
		}
	}
	return answer, out
}

// runFreeSearch runs the question with its search, whose escrow and whose tokens are those of the longest path. done false
// leaves the question to be run without its search on the models it returns, at the price it then has.
func (g *gateway) runFreeSearch(engine pricedRunner, prompt, model string, inTok, outAllow int64, prices []freeModelPrice, question *questionAsk) (
	answer string, out outcome, left []freeModelPrice, done bool) {
	search := g.asking
	if jobs, ok := engine.(*networkJobs); ok && jobs.chain.verificationMode() != 1 {
		search.refuse(g, searchManyAnswers) // several miners, whose sources would differ
		return "", outcome{}, prices, false
	}
	longest, fail, _ := g.freePrices(engine, model, inTok+searchInTok, outAllow+searchOutTok)
	if fail != nil {
		search.refuse(g, searchPrice)
		return "", outcome{}, prices, false
	}
	// The names are those the jobs are opened with: a question that names none goes to a model that may search, if there is one.
	longest = slices.DeleteFunc(longest, func(p freeModelPrice) bool { return !g.share.opens(p.model) })
	if len(longest) == 0 {
		search.refuse(g, searchModelClosed)
		return "", outcome{}, prices, false
	}
	ask := *question
	ask.tokens += searchInTok + searchOutTok
	day := g.quota.today()
	search.begin(g)
	defer func() {
		search.end(g)
		if made, _ := search.searched(); !made && ask.tokensCharged { // nothing was searched: the visitor used an ordinary question
			g.quota.giveTokensBack(ask.buckets, searchInTok+searchOutTok, day)
		}
	}()
	for _, price := range longest {
		if answer, out = g.runFreeModel(engine, prompt, outAllow, price, &ask); !out.tryNextFreeModel {
			break
		}
		prices = slices.DeleteFunc(prices, func(p freeModelPrice) bool { return p.model == price.model })
	}
	question.tokensCharged = ask.tokensCharged // the question without its search does not use them again
	switch {
	case out.notAdmitted:
		search.refuse(g, searchAllowance)
	case out.tryNextFreeModel && len(prices) > 0:
		search.refuse(g, searchPrice)
	default:
		return answer, out, nil, true
	}
	return "", outcome{}, prices, false
}

func (g *gateway) runFreeModel(engine pricedRunner, prompt string, outAllow int64, price freeModelPrice, ask *questionAsk) (string, outcome) {
	fee := price.fee
	reservation, ok := g.freeReservation(fee)
	if !ok {
		return "[Free tier] the price of this question cannot be computed.", outcome{fail: &failureMark{http: 400, code: "model_not_free"}}
	}
	ask.udndr = reservation
	lim := freeLimits{maxInflight: g.cfg.freeMaxInflight, maxInflightIP: g.cfg.freeMaxInflightIP}
	if fail, msg := g.quota.admit(*ask, lim, func() (int64, error) { return engine.balanceUdndr(g.gwAddr) }); fail != nil {
		return msg, outcome{fail: fail, notAdmitted: true}
	}
	meter := &txMeter{}
	meter.startStages(price.model)
	held, books := *ask, g.books()
	meter.closed = func() { // the queue ends the payment, maybe before this function returns
		spent, paid := books.freeSpend(held, fee, meter.records())
		books.quota.book(held, spent, !paid)
		books.forgetBalance()
	}
	asked := time.Now()
	r, err := engine.quickPriced(prompt, fee, outAllow, g.cfg.subsidyClient, price.model, g.cfg.timeout, meter)
	waited := time.Since(asked)
	if r != nil && r.waited > 0 {
		waited = r.waited
	}
	recs := meter.records()
	var paid bool
	if r != nil && r.queued {
		// The reader's slot is free; the money stays held until the payment is over.
		paid = true
		g.quota.freeSlot(held)
		g.forgetBalance()
	} else {
		var spent int64
		spent, paid = g.freeSpend(held, fee, recs)
		g.quota.release(held, spent, !paid)
		if spent > 0 {
			g.forgetBalance()
		}
		if r != nil {
			meter.logStages(g.logf, r.JID)
		}
	}
	ask.tokensCharged = ask.tokensCharged || paid
	var gas int64
	for _, rec := range recs {
		if rec.class == txIncludedOK || rec.class == txIncludedFailed {
			if rec.fee >= 0 {
				gas = satAdd(gas, rec.fee)
			} else {
				gas = satAdd(gas, g.cfg.gasReserve)
			}
		}
	}
	if err != nil {
		if refused, ok := modelRefusal(err); ok {
			return "[Dendra] " + refused.msg,
				outcome{fail: &failureMark{http: 400, code: "model_not_accepted"}, errName: errTypeName(err)}
		}
		if refused := openingRefusal(err); refused != nil {
			tryNext := false
			if (refused.code == "no_covering_miner" || refused.code == "work_pool_unavailable") &&
				len(recs) == 1 && recs[0].sub == "open-job" {
				switch recs[0].class {
				case txNotSent, txCheckRefused, txIncludedFailed:
					tryNext = true
				}
			}
			return "[Dendra] " + refused.message, outcome{fail: &failureMark{http: 502, code: refused.code}, tryNextFreeModel: tryNext}
		}
		return "[Dendra] the network could not process the request (please retry).",
			outcome{fail: &failureMark{http: 502, code: "upstream_error"}, errName: errTypeName(err)}
	}
	if r != nil && !r.queued { // the gas of a payment still to come is unknown, and is left out
		r.GasUdndr = &gas
	}
	if r == nil || r.Err != "" {
		return "[Dendra] the network could not process the request (please retry).",
			outcome{fail: &failureMark{http: 502, code: "no_result"}, res: r}
	}
	if r.Answer == nil || *r.Answer == "" {
		// A search too: a model whose miners are silent would keep the first place for the readers who ask for one.
		g.speed.observe(price.model, max(waited, time.Duration(g.cfg.timeout)*time.Second))
		return "[Dendra] no committee response within the deadline (please retry).",
			outcome{fail: &failureMark{http: 504, code: "no_committee_response"}, res: r}
	}
	if g.asking.offered() { // its time is not observed: a search takes longer than the answer the next reader waits for
		if g.asking.unreadable {
			return unreadableAnswer, outcome{fail: &failureMark{http: 502, code: "answer_unreadable"}, res: r}
		}
		return plainMarks(*r.Answer, true), outcome{res: r}
	}
	g.speed.observe(price.model, waited)
	return *r.Answer, outcome{res: r}
}

// books is the gateway for the money of a question alone. Its payment can last long after the reply, and must not keep the
// words of the reply or the sources of its search, which the gateway of that one question holds (live.go::with,
// search_answer.go::with).
func (g *gateway) books() *gateway {
	return &gateway{cfg: g.cfg, logf: g.logf, quota: g.quota, status: g.status}
}

// freeSpend is what a finished question cost the ledger, with a line for what needs the operator.
func (g *gateway) freeSpend(ask questionAsk, fee int64, recs []txRecord) (spent int64, paid bool) {
	for _, rec := range recs {
		if rec.fee > g.cfg.gasReserve {
			g.logf("ledger: the %s of question %s paid a fee of %d udndr, above DENDRA_GAS_RESERVE_UDNDR (%d): raise the reserve",
				rec.sub, ask.id, rec.fee, g.cfg.gasReserve)
		}
		if rec.class == txUnknown {
			g.logf("ledger: the %s of question %s has no known outcome (tx %s): its reservation of %d udndr is spent; read it back with `dendrad query tx`",
				rec.sub, ask.id, rec.hash, ask.udndr)
		}
	}
	return questionSpend(recs, fee, g.cfg.gasReserve, ask.udndr)
}

// forgetBalance makes the next read of /v1/free/status ask the chain again.
func (g *gateway) forgetBalance() {
	g.status.mu.Lock()
	g.status.at = time.Time{}
	g.status.mu.Unlock()
}

// openingHeight is the block that holds the opening of a question, 0 when no block was read.
func openingHeight(meter *txMeter) int64 {
	for _, rec := range meter.records() {
		if rec.sub == "open-job" && rec.class == txIncludedOK {
			return rec.height
		}
	}
	return 0
}

// messagesToPrompt flattens the message list into the single prompt the miner infers.
func messagesToPrompt(msgs []chatMessage) string {
	var parts []string
	for _, m := range msgs {
		role := "user"
		if m.role != nil {
			role = *m.role
		}
		content := m.contentText()
		if content == "" {
			continue
		}
		switch role {
		case "system":
			parts = append(parts, content)
		case "assistant":
			parts = append(parts, "Assistant: "+content)
		default:
			parts = append(parts, "User: "+content)
		}
	}
	parts = append(parts, "Assistant:")
	return strings.Join(parts, "\n")
}
