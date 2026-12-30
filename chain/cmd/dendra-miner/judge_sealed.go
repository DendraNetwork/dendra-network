package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/collections"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Persist the vote and salt before sealing so a restart can reveal exactly what the judge committed.

// juryClock is the phase clock of one jury as its events give it.
type juryClock struct {
	sealed               bool
	round                uint64
	commitEnd, revealEnd int64
	// Use the commit phase length of the current round.
	commitBlocks int64
	// final: the block commit_end of this round was read and no further round opened in it.
	final bool
}

type blockEvent struct {
	kind  string
	attrs map[string]string
}

// blockEventsOf reads the events of `query block-results`: the events of the transactions that executed
// with code 0, then the events of the block itself (end block included).
func blockEventsOf(d object) ([]blockEvent, error) {
	var out []blockEvent
	add := func(raw any) error {
		if raw == nil {
			return nil
		}
		list, ok := raw.([]any)
		if !ok {
			return errors.New("block events unreadable")
		}
		for _, item := range list {
			ev := obj(item)
			if ev == nil {
				return errors.New("block event unreadable")
			}
			e := blockEvent{kind: text(ev["type"]), attrs: map[string]string{}}
			if raw, present := ev["attributes"]; present && raw != nil {
				attrs, ok := raw.([]any)
				if !ok {
					return errors.New("block event attributes unreadable")
				}
				for _, a := range attrs {
					kv := obj(a)
					if kv == nil {
						return errors.New("block event attribute unreadable")
					}
					if _, seen := e.attrs[text(kv["key"])]; !seen {
						e.attrs[text(kv["key"])] = text(kv["value"])
					}
				}
			}
			out = append(out, e)
		}
		return nil
	}
	if raw := firstField(d, "txs_results", "txsResults"); raw != nil {
		txs, ok := raw.([]any)
		if !ok {
			return nil, errors.New("block transactions unreadable")
		}
		for _, item := range txs {
			tx := obj(item)
			if tx == nil {
				return nil, errors.New("block transaction unreadable")
			}
			if code, ok := zeroUint(tx, "code"); !ok || code != 0 {
				continue
			}
			if err := add(tx["events"]); err != nil {
				return nil, err
			}
		}
	}
	if err := add(firstField(d, "finalize_block_events", "finalizeBlockEvents")); err != nil {
		return nil, err
	}
	return out, nil
}

func positiveHeight(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}

// heightValue reads a block height from a decoded JSON field: a positive integer in canonical decimal, as a
// string (the chain's uint64 fields) or a JSON number.
func heightValue(v any) (int64, bool) {
	switch x := v.(type) {
	case string:
		return positiveHeight(x)
	case json.Number:
		return positiveHeight(string(x))
	}
	return 0, false
}

// clockOf reads a clock from one event; ok=false when the event does not carry a well formed one.
func clockOf(e blockEvent, defaultRound uint64) (juryClock, bool) {
	ce, okC := positiveHeight(e.attrs["commit_end"])
	re, okR := positiveHeight(e.attrs["reveal_end"])
	if !okC || !okR || re <= ce {
		return juryClock{}, false
	}
	round := defaultRound
	if s, present := e.attrs["round"]; present {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != s {
			return juryClock{}, false
		}
		round = n
	}
	return juryClock{sealed: true, round: round, commitEnd: ce, revealEnd: re}, true
}

// Look up the event that anchored the jury to recover its clock.
func anchorClock(events []blockEvent, job string, redo bool) (juryClock, bool, error) {
	kind := "audit_requested"
	if redo {
		kind = "redo_committee_anchored"
	}
	for _, e := range events {
		if e.kind != kind || e.attrs["job_id"] != job {
			continue
		}
		_, hasC := e.attrs["commit_end"]
		_, hasR := e.attrs["reveal_end"]
		if !hasC && !hasR {
			return juryClock{}, true, nil
		}
		c, ok := clockOf(e, 1)
		if !ok {
			return juryClock{}, true, errors.New("the anchoring event carries an unreadable clock")
		}
		if redo && c.round != 1 {
			return juryClock{}, true, errors.New("a redo jury opens at round 1")
		}
		return c, true, nil
	}
	return juryClock{}, false, nil
}

// nextRound finds the round a job's audit jury opened in the block of its commit_end.
func nextRound(events []blockEvent, job string, after juryClock) (juryClock, bool, error) {
	for _, e := range events {
		if e.kind != "audit_round_opened" || e.attrs["job_id"] != job {
			continue
		}
		c, ok := clockOf(e, 0)
		if !ok || c.round != after.round+1 || c.commitEnd <= after.commitEnd {
			return juryClock{}, true, errors.New("the round event carries an unreadable clock")
		}
		c.commitBlocks = c.commitEnd - after.commitEnd // closeCommitPhase opens it at the previous commit_end
		return c, true, nil
	}
	return juryClock{}, false, nil
}

type sealedStep int

const (
	sealedWait sealedStep = iota
	sealedSeal
	sealedReveal
	sealedDone
	sealedExpired
	sealedWithheld
	sealedConflict
)

// sealedNext allows for simulation at the latest height and inclusion at least one block later.
// Both heights must fall inside the permitted phase.
func sealedNext(r sealbox.Record, c juryClock, latest int64) (sealedStep, uint64) {
	switch {
	case r.Revealed:
		return sealedDone, 0
	case !c.sealed:
		return sealedWait, 0
	case latest+1 <= c.commitEnd:
		if r.Confirmed == 0 {
			return sealedSeal, c.round
		}
		return sealedWait, 0
	case latest+1 > c.revealEnd:
		return sealedExpired, 0
	case latest <= c.commitEnd:
		return sealedWait, 0
	case !c.final || len(r.RevealRounds()) == 0:
		return sealedWait, 0
	}
	return sealedReveal, 0
}

func juryName(j int32) string {
	if j == sealbox.JuryRedo {
		return "redo"
	}
	return "audit"
}

func voteName(v int32) string {
	switch v {
	case sealbox.VoteValid:
		return "valid"
	case sealbox.VoteAbstain:
		return "abstain"
	case sealbox.VoteAbstainAnswer:
		return "abstain-answer"
	}
	return "invalid"
}

// revealedName is how a revealed vote is logged and counted (judgeLedger.anchored): the verdicts as a jury in the open
// writes them, 1 and 0, and an abstention of either kind as what it is, never as an invalid verdict.
func revealedName(v int32) string {
	switch v {
	case sealbox.VoteValid:
		return "1"
	case sealbox.VoteInvalid:
		return "0"
	}
	return "abstain"
}

func sealedVote(v judgeTruth) (int32, bool) {
	switch v {
	case judgeTrue:
		return sealbox.VoteValid, true
	case judgeFalse:
		return sealbox.VoteInvalid, true
	}
	return 0, false
}

type sealedState struct {
	box    *sealbox.Box
	clocks map[sealbox.Seat]sealedClockCache
	said   map[sealbox.Seat]sealedStep
	// Service sealed duties while relay reads or judgements are in progress.
	passing      bool
	jobs         []judgeJob
	every        time.Duration
	orphanCursor int
	last         time.Time
	// ticked ends each turn while a judgement is bounded (boundJudgement); block is a bench's block time.
	ticked func()
	block  time.Duration
	read   *listRead // the reading of the job list under way (relist)
}

type listRead struct {
	done chan jobList
	over bool
}

type sealedClockCache struct {
	anchored int64
	clock    juryClock
}

// sealedBox forgets the votes this judge no longer sends (heldUnconfirmed) only if no broadcast was attempted.
func (w *judgeWorker) sealedBox() (*sealbox.Box, error) {
	if w.sealed.box == nil {
		b, err := sealbox.Open(filepath.Join(w.dir, "sealed-verdicts"))
		if err != nil {
			return nil, err
		}
		n, err := b.Forget(func(r sealbox.Record) bool {
			drop := r.Seat.ChainID == w.chain.ChainID && r.Seat.MinerID == w.chain.ID &&
				w.heldUnconfirmed(r) && len(r.Rounds) == 0
			if drop {
				w.ledger.tally.dropped(r.Seat.JobID)
			}
			return drop
		})
		if err != nil {
			return nil, err
		}
		if n > 0 {
			fmt.Printf("[judge] %s: dropped %d unsubmitted vote(s) that this judge does not send: an invalid vote held by the divergence guard, or an abstention held against the answer\n", w.chain.ID, n)
		}
		w.sealed.box = b
		w.sealed.clocks = map[sealbox.Seat]sealedClockCache{}
		w.sealed.said = map[sealbox.Seat]sealedStep{}
	}
	return w.sealed.box, nil
}

// heldUnconfirmed says whether a record holds a vote this judge does not send and the chain is not known to hold: an
// invalid vote while the divergence guard is not armed, or an ABSTAIN_ANSWER an earlier release wrote.
func (w *judgeWorker) heldUnconfirmed(r sealbox.Record) bool {
	return r.Confirmed == 0 && !r.Revealed &&
		(r.Vote == sealbox.VoteAbstainAnswer || r.Vote == sealbox.VoteInvalid && !w.config.divergenceArmed)
}

// jurySeal reads the commitment from the jobs store (keeper.go::NewKeeper and msg_server_verdict.go::SealVerdict).
// CometBFT omits an absent value. A store can also report a failed read in the log with code zero.
func (c *chain) jurySeal(s sealbox.Seat, height int64) (*jobstypes.VerdictSeal, error) {
	unreadable := errors.New("the seat's seal could not be read from the chain")
	jury, ok := jobstypes.JuryKeyOf(s.JobID, jobstypes.JuryKind(s.Jury))
	if !ok || height <= 0 {
		return nil, unreadable
	}
	codec := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	key, err := collections.EncodeKeyWithPrefix(jobstypes.VerdictSealKey, codec, collections.Join(jury, s.MinerID))
	if err != nil {
		return nil, unreadable
	}
	b, err := c.jobsValue(key, height, unreadable)
	if err != nil || b == nil {
		return nil, err
	}
	var seal jobstypes.VerdictSeal
	if seal.Unmarshal(b) != nil || seal.JuryKey != jury || seal.MinerId != s.MinerID ||
		seal.Round == 0 || seal.ChainId == "" || !jobstypes.IsLowerHex(seal.Seal, jobstypes.VerdictSealHexLen) {
		return nil, unreadable
	}
	return &seal, nil
}

// jobsValue checks that the store returned this key at the requested block.
func (c *chain) jobsValue(key []byte, height int64, unreadable error) ([]byte, error) {
	u, err := url.Parse(c.Node)
	if err != nil || u.Host == "" {
		return nil, unreadable
	}
	if u.Scheme == "tcp" {
		u.Scheme = "http"
	}
	u = u.JoinPath("abci_query")
	q := u.Query()
	q.Set("path", `"/store/jobs/key"`)
	q.Set("data", "0x"+hex.EncodeToString(key))
	q.Set("height", strconv.FormatInt(height, 10))
	u.RawQuery = q.Encode()
	raw, status, err := wire.NetworkJSON("GET", u.String(), nil, nil, chaincli.NodeStatusTimeout, 8192)
	if err != nil || status != 200 {
		return nil, unreadable
	}
	doc, err := parse(raw)
	if err != nil || doc["error"] != nil {
		return nil, unreadable
	}
	r := obj(obj(doc["result"])["response"])
	h, ok := heightValue(r["height"])
	if !ok || h != height || r["key"] != base64.StdEncoding.EncodeToString(key) {
		return nil, unreadable
	}
	if v, present := r["code"]; present {
		if code, ok := uintValue(v); !ok || code != 0 {
			return nil, unreadable
		}
	}
	if log, present := r["log"]; present && log != "" {
		return nil, unreadable
	}
	value := r["value"]
	if value == nil {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(text(value))
	if err != nil {
		return nil, unreadable
	}
	return b, nil
}

// reconcileSeal checks an attempted seal before it can be retried, revealed or discarded. A false result means
// this record cannot be used. The conflict stays on disk, so the seat cannot take a new vote at restart.
func (w *judgeWorker) reconcileSeal(r *sealbox.Record, latest int64) (bool, error) {
	if w.sealed.said[r.Seat] == sealedConflict {
		return false, nil
	}
	if r.Confirmed != 0 || r.Revealed || len(r.Rounds) == 0 {
		return true, nil
	}
	seal, err := w.chain.jurySeal(r.Seat, latest)
	if err != nil {
		return false, err
	}
	if seal == nil {
		if !w.heldUnconfirmed(*r) {
			return true, nil
		}
		if err := w.sealed.box.Remove(r.Seat); err != nil {
			return false, err
		}
		w.ledger.tally.dropped(r.Seat.JobID)
		if a := w.audits[r.Seat.JobID]; a != nil {
			// Its seat is bare again. The next judgement may come too late, so an abstention waits meanwhile.
			a.done = false
			w.noteAbstention(judgeObservation{judgeJob: judgeJob{id: r.Seat.JobID}, audit: a}, "seat-placed", false)
		}
		return false, nil
	}
	if seal.ChainId != r.Seat.ChainID || seal.Seal != r.Seal(seal.Round) {
		w.sealed.said[r.Seat] = sealedConflict
		w.ledger.tally.refused(r.Seat.JobID, "seal-conflict")
		fmt.Printf("[judge] %s %s jury of %s: the chain's seal differs from the kept vote and salt; the seat cannot be opened\n",
			w.chain.ID, juryName(r.Seat.Jury), r.Seat.JobID)
		return false, nil
	}
	if err := w.sealed.box.NoteRound(r, seal.Round); err != nil {
		return false, err
	}
	if err := w.sealed.box.Confirm(r, seal.Round); err != nil {
		return false, err
	}
	w.ledger.answered(r.Seat.JobID)
	fmt.Printf("[judge] %s %s jury of %s: found the kept seal on the chain, round %d\n",
		w.chain.ID, juryName(r.Seat.Jury), r.Seat.JobID, seal.Round)
	return true, nil
}

func (w *judgeWorker) seat(job string, jury int32) sealbox.Seat {
	return sealbox.Seat{ChainID: w.chain.ChainID, JobID: job, MinerID: w.chain.ID, Jury: jury}
}

// juryAnchor reads a jury's members and anchoring height. absent: no jury is anchored under that key.
func (c *chain) juryAnchor(job string, redo bool) (members []string, anchored int64, absent bool, err error) {
	var flags []string
	if redo {
		flags = []string{"--redo"}
	}
	d, absent, err := c.judgeRead("audit-committee", job, flags...)
	if err != nil || absent {
		return nil, 0, absent, err
	}
	anchored, ok := heightValue(firstField(d, "anchored_height", "anchoredHeight"))
	if !ok {
		return nil, 0, false, errors.New("anchoring height unreadable")
	}
	if raw, present := d["members"]; present && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return nil, 0, false, errors.New("jury members unreadable")
		}
		for _, m := range list {
			members = append(members, strings.TrimSpace(text(m)))
		}
	}
	return members, anchored, false, nil
}

func (c *chain) latestHeight() (int64, error) {
	return c.LiveHeight()
}

// Distinguish a node that refuses block results from an empty block.
var blockResultsRefused = regexp.MustCompile(`(?i)method not allowed|method not found|RPC error -32601|Status: 403`)

func (c *chain) blockEvents(h int64) ([]blockEvent, error) {
	// The command prints through the client's output format (server/cmt_cmds.go::QueryBlockResultsCmd, PrintRaw):
	// YAML unless JSON is asked for.
	out, stderr, err := command("", append([]string{"query", "block-results", strconv.FormatInt(h, 10), "--output", "json"}, c.nodeFlags()...)...)
	if err != nil {
		cause := chaincli.Cause(err, stderr)
		if blockResultsRefused.MatchString(stderr) {
			return nil, fmt.Errorf("the node in use refuses block_results (method not allowed), so the jury clock at height %d "+
				"cannot be read and no seal, reveal or sealed abstention can go out; a sealed jury needs a node that serves "+
				"block_results, such as this machine's own synced node (%s)", h, cause)
		}
		return nil, fmt.Errorf("block_results at height %d unreadable: %s", h, cause)
	}
	d, err := parse([]byte(out))
	if err != nil {
		return nil, err
	}
	return blockEventsOf(d)
}

// Recover the jury's deadlines from the block that anchored it.
func (w *judgeWorker) juryClockAt(s sealbox.Seat, anchored, latest int64) (juryClock, error) {
	redo := s.Jury == sealbox.JuryRedo
	cached, known := w.sealed.clocks[s]
	c := cached.clock
	if known = known && cached.anchored == anchored; known && (c.final || !c.sealed) {
		return c, nil
	}
	if !known {
		events, err := w.chain.blockEvents(anchored)
		if err != nil {
			return juryClock{}, err
		}
		var found bool
		if c, found, err = anchorClock(events, s.JobID, redo); err != nil {
			return juryClock{}, err
		}
		if !found {
			return juryClock{}, fmt.Errorf("no anchoring event for %s at height %d", s.JobID, anchored)
		}
		if c.sealed && c.commitEnd > anchored {
			c.commitBlocks = c.commitEnd - anchored
		}
	}
	// A round opens only in the block of the previous commit_end, so one read per round, bounded by the
	// four rounds the parameters allow (x/jobs/types/params_judges.go::validateJudges).
	for i := 0; c.sealed && i < 8; i++ {
		if latest < c.commitEnd {
			break
		}
		if redo {
			c.final = true
			break
		}
		events, err := w.chain.blockEvents(c.commitEnd)
		if err != nil {
			return juryClock{}, err
		}
		next, found, err := nextRound(events, s.JobID, c)
		if err != nil {
			return juryClock{}, err
		}
		if !found {
			c.final = true
			break
		}
		c = next
	}
	w.sealed.clocks[s] = sealedClockCache{anchored, c}
	return c, nil
}

// Check the fate of a seal or reveal after broadcast.
func (w *judgeWorker) sealedTx(sub string, pos []string, already string) (string, string) {
	out, err := w.chain.judgeTx(sub, pos, nil)
	if err != nil {
		return "unconfirmed", err.Error()
	}
	if strings.Contains(out, already) {
		return "already", already
	}
	d, code, ok := transaction(out)
	if !ok {
		return "unconfirmed", sealedClip(strings.TrimSpace(out), 300)
	}
	if code == 0 {
		d = w.chain.judgeInclusion(d)
		if d == nil {
			return "unconfirmed", "broadcast accepted, inclusion not seen within the wait"
		}
		code, ok = zeroUint(d, "code")
		if !ok || code > 0xffffffff {
			return "unconfirmed", "included, execution code unreadable"
		}
		if code == 0 {
			return "included", ""
		}
	}
	raw := text(d["raw_log"])
	if strings.Contains(raw, already) {
		return "already", raw
	}
	return "refused", fmt.Sprintf("%s (code=%d)", sealedClip(raw, 300), code)
}

func sealedClip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// sealedStepOne advances one seat using the vote and salt saved before broadcast.
func (w *judgeWorker) sealedStepOne(r *sealbox.Record) error {
	if w.sealed.said[r.Seat] == sealedConflict {
		return nil
	}
	latest, err := w.chain.latestHeight()
	if err != nil {
		return err
	}
	if use, err := w.reconcileSeal(r, latest); err != nil || !use {
		return err
	}
	if r.Vote == sealbox.VoteInvalid && !w.config.divergenceArmed {
		if w.sealed.said[r.Seat] != sealedWithheld {
			w.sealed.said[r.Seat] = sealedWithheld
			w.ledger.tally.refused(r.Seat.JobID, "seal-withheld")
			fmt.Printf("[judge] %s %s jury of %s: the sealed invalid vote is held: %s\n",
				w.chain.ID, juryName(r.Seat.Jury), r.Seat.JobID, judgeReason("divergence-held"))
		}
		return nil
	}
	if c := w.sealed.clocks[r.Seat].clock; r.Confirmed != 0 && c.sealed && latest <= c.commitEnd {
		return nil // sealed: nothing to read before the commit phase ends
	}
	members, anchored, absent, err := w.chain.juryAnchor(r.Seat.JobID, r.Seat.Jury == sealbox.JuryRedo)
	if err != nil || absent {
		return err
	}
	seated := false
	for _, m := range members {
		seated = seated || m == r.Seat.MinerID
	}
	if !seated {
		return nil
	}
	c, err := w.juryClockAt(r.Seat, anchored, latest)
	if err != nil {
		return err
	}
	step, round := sealedNext(*r, c, latest)
	tag := fmt.Sprintf("%s %s jury of %s", w.chain.ID, juryName(r.Seat.Jury), r.Seat.JobID)
	switch step {
	case sealedSeal:
		if err := w.sealed.box.NoteRound(r, round); err != nil {
			return err
		}
		status, detail := w.sealedTx("seal-verdict", []string{r.Seat.JobID, r.Seat.MinerID, juryName(r.Seat.Jury),
			strconv.FormatUint(round, 10), r.Seal(round)}, "this seat has already sealed its verdict")
		if status == "included" {
			if err := w.sealed.box.Confirm(r, round); err != nil {
				return err
			}
			w.ledger.answered(r.Seat.JobID)
			fmt.Printf("[judge] %s: verdict sealed, round %d (%s)\n", tag, round, status)
			return nil
		}
		if judgeVoteRefused(status, detail) {
			w.ledger.tally.refused(r.Seat.JobID, "seal")
		}
		fmt.Printf("[judge] %s: seal round %d %s: %s\n", tag, round, status, detail)
	case sealedReveal:
		if r.Confirmed == 0 {
			return nil // the chain read found no seal to open
		}
		for _, n := range r.RevealRounds() {
			// Reveal the saved vote and salt so the chain can reconstruct the seal.
			status, detail := w.sealedTx("reveal-verdict", []string{r.Seat.JobID, r.Seat.MinerID, juryName(r.Seat.Jury),
				strconv.FormatUint(n, 10), voteName(r.Vote), r.Salt}, "this seat has already revealed its verdict")
			if status == "included" || status == "already" {
				if err := w.sealed.box.MarkRevealed(r); err != nil {
					return err
				}
				v := revealedName(r.Vote)
				w.ledger.anchored[v]++
				w.ledger.changed = true
				fmt.Printf("[judge] %s: verdict=%s revealed, round %d (%s)\n", tag, v, n, status)
				if w.options.adjudicate {
					state, detail := w.chain.judgeAdjudicate(r.Seat.JobID)
					fmt.Printf("[judge] %s adjudicate-dispute %s: %s %s\n", w.chain.ID, r.Seat.JobID, state, detail)
				}
				return nil
			}
			if judgeVoteRefused(status, detail) {
				w.ledger.tally.refused(r.Seat.JobID, "reveal")
			}
			fmt.Printf("[judge] %s: reveal round %d %s: %s\n", tag, n, status, detail)
		}
	case sealedExpired, sealedWait, sealedDone:
		if step == sealedExpired && w.sealed.said[r.Seat] != sealedExpired {
			w.ledger.tally.refused(r.Seat.JobID, "reveal-expired")
			fmt.Printf("[judge] %s: the reveal phase ended at %d without a reveal from this seat\n", tag, c.revealEnd)
		}
		w.sealed.said[r.Seat] = step
	}
	return nil
}

// A node catching up can omit a job, or still see it before the dispute. Only a
// resolved job can retire a vote whose reveal the chain has yet to confirm.
func (w *judgeWorker) sealedDuties(jobs []judgeJob) error {
	states := make(map[string]judgeJob, len(jobs))
	for _, job := range jobs {
		states[job.id] = job
	}
	return w.sealedMove(states)
}

// sealedKeep moves recorded seats even when the list cannot be read.
func (w *judgeWorker) sealedKeep() error { return w.sealedMove(nil) }

func (w *judgeWorker) sealedMove(states map[string]judgeJob) error {
	box, err := w.sealedBox()
	if err != nil {
		return err
	}
	records, err := box.List()
	if err != nil {
		return err
	}
	var orphans []*sealbox.Record
	for i := range records {
		r := &records[i]
		if r.Seat.ChainID != w.chain.ChainID || r.Seat.MinerID != w.chain.ID {
			continue
		}
		if !w.heldUnconfirmed(*r) {
			w.ledger.tally.holds(r.Seat.JobID, r.Vote)
		}
		job := states[r.Seat.JobID]
		if states != nil && (job.resolved || (r.Revealed && !job.disputed)) {
			if err := box.Remove(r.Seat); err != nil {
				return err
			}
			delete(w.sealed.clocks, r.Seat)
			delete(w.sealed.said, r.Seat)
			continue
		}
		if r.Revealed {
			continue
		}
		if states != nil && !job.disputed {
			orphans = append(orphans, r)
			continue
		}
		w.resumeRecord(r)
	}
	// A partial page can omit a live seat. Give those records a rotating turn
	// after the listed disputes, with one lookup per pass for the entire backlog.
	if len(orphans) > 0 {
		i := w.sealed.orphanCursor % len(orphans)
		w.resumeRecord(orphans[i])
		w.sealed.orphanCursor = (i + 1) % len(orphans)
	}
	return nil
}

func (w *judgeWorker) resumeRecord(r *sealbox.Record) {
	if err := w.sealedStepOne(r); err != nil {
		fmt.Printf("[judge] %s %s jury of %s: %v\n", w.chain.ID, juryName(r.Seat.Jury), r.Seat.JobID, err)
	}
}

// Apply the same judgement to all sealed seats held on this job.
func (w *judgeWorker) sendSealed(o judgeObservation, vote judgeTruth) (open bool, err error) {
	v, ok := sealedVote(vote)
	if !ok {
		return false, errors.New("no verdict to seal")
	}
	open, _, err = w.sendSealedVote(o, v, nil)
	if err == nil {
		o.audit.abstainPending = false // a verdict takes the seat an abstention was waiting on
	}
	return open, err
}

// Persist the vote before sending any seal.
func (w *judgeWorker) sendSealedVote(o judgeObservation, v int32, due func(juryClock, int64) bool) (open, pending bool, err error) {
	box, err := w.sealedBox()
	if err != nil {
		return false, false, err
	}
	var latest int64
	for _, redo := range []bool{false, true} {
		if (!redo && !o.audit.onAudit) || (redo && !o.audit.onRedo) {
			continue
		}
		jury, anchored := sealbox.JuryAudit, o.audit.auditAt
		if redo {
			jury, anchored = sealbox.JuryRedo, o.audit.redoAt
		}
		// A seat whose jury could not be placed (an audit seat read as unknown, as before the sealed jury
		// existed) keeps the open path: the chain refuses a verdict in the open on a sealed jury.
		if anchored == 0 {
			open = open || !redo
			continue
		}
		if latest == 0 {
			if latest, err = w.chain.latestHeight(); err != nil {
				return false, false, err
			}
		}
		s := w.seat(o.id, jury)
		c, err := w.juryClockAt(s, anchored, latest)
		if err != nil {
			return false, false, err
		}
		if !c.sealed {
			open = open || !redo
			continue
		}
		if due != nil && !due(c, latest) {
			if held, lErr := box.Load(s); lErr != nil || held == nil {
				if latest+1 <= c.commitEnd {
					pending = true
				} else if lErr == nil {
					w.ledger.tally.missed(o.id) // past the commit phase nothing can be sealed
				}
			}
			continue
		}
		r, err := box.Load(s)
		if err != nil {
			return false, false, err
		}
		if r != nil && w.heldUnconfirmed(*r) {
			use, err := w.reconcileSeal(r, latest)
			if err != nil {
				return false, false, err
			}
			if !use {
				r = nil
			}
		}
		if w.sealed.said[s] == sealedConflict {
			continue
		}
		if r == nil {
			r, err = box.Create(s, v)
			if err != nil {
				return false, false, err
			}
		}
		w.ledger.tally.holds(o.id, r.Vote)
		if r.Vote != v && v != sealbox.VoteAbstain && v != sealbox.VoteAbstainAnswer {
			fmt.Printf("[judge] %s %s jury of %s: keeps the vote it wrote first\n", w.chain.ID, juryName(jury), o.id)
		}
		if err := w.sealedStepOne(r); err != nil {
			fmt.Printf("[judge] %s %s jury of %s: %v\n", w.chain.ID, juryName(jury), o.id, err)
		}
	}
	return open, pending, nil
}

// Seal a final abstention so the seat counts as answered. Leave retryable votes open until their last chance.

// Missing or unauthenticated evidence can reflect relay failure. It cannot establish miner misconduct.
const judgeAbstainVote = sealbox.VoteAbstain

// Leave a final opportunity to seal an abstention when a retry cannot finish.
const (
	sealedAbstainShare = 4
	sealedAbstainFloor = 3
)

func sealedAbstainMargin(commitBlocks int64) int64 {
	return max(sealedAbstainFloor, commitBlocks/sealedAbstainShare)
}

// sealedAbstainDue says whether a retried abstention is sealed now: the next transaction, at latest+1, still lands
// in the commit phase, and the margin no longer fits before its end.
func sealedAbstainDue(c juryClock, latest int64) bool {
	return c.sealed && latest+1 <= c.commitEnd && latest+1+sealedAbstainMargin(c.commitBlocks) > c.commitEnd
}

// noteAbstention records an abstention for the sealed juries of a job: a final one is sealed at once (and kept
// pending if the seal could not be fixed), a retried one waits for sealedAbstentions.
func (w *judgeWorker) noteAbstention(o judgeObservation, stage string, final bool) {
	a := o.audit
	w.ledger.tally.waits(o.id, stage)
	if !final {
		if !a.abstainPending {
			a.abstainPending, a.abstainFinal = true, false
		}
		return
	}
	a.abstainPending, a.abstainFinal = true, true
	if _, pending, err := w.sendSealedVote(o, judgeAbstainVote, nil); err == nil && !pending {
		a.abstainPending = false
	}
}

// sealedAbstentions seals, once due, the abstentions still waiting on the sealed juries of the jobs under dispute.
// It visits every job, whatever its retry delay: the deadline is the chain's, not the judge's.
func (w *judgeWorker) sealedAbstentions(jobs []judgeJob) {
	for _, j := range jobs {
		a := w.audits[j.id]
		if a == nil || !a.abstainPending || !j.disputed {
			continue
		}
		o := judgeObservation{judgeJob: j, audit: a}
		var due func(juryClock, int64) bool
		vote := judgeAbstainVote
		if fixed, ok := sealedVote(a.vote); ok {
			// A transport retry can outlast the commit phase. Seal the verdict already reached.
			vote = fixed
		} else if !a.abstainFinal {
			due = func(c juryClock, latest int64) bool {
				late := sealedAbstainDue(c, latest)
				if late {
					w.ledger.tally.late(j.id)
				}
				return late
			}
		}
		_, pending, err := w.sendSealedVote(o, vote, due)
		if err != nil {
			fmt.Printf("[judge] %s sealed abstention for %s: %v\n", w.chain.ID, j.id, err)
			continue
		}
		a.abstainPending = pending
	}
}

// sealedHeld reports whether every jury this judge sits on for a job votes sealed and holds its record: the
// job's verdict is fixed, and judging it again would only cost an engine call.
func (w *judgeWorker) sealedHeld(o judgeObservation) bool {
	box, err := w.sealedBox()
	if err != nil || (!o.audit.onAudit && !o.audit.onRedo) {
		return false
	}
	for _, redo := range []bool{false, true} {
		if (!redo && !o.audit.onAudit) || (redo && !o.audit.onRedo) {
			continue
		}
		jury := sealbox.JuryAudit
		if redo {
			jury = sealbox.JuryRedo
		}
		r, err := box.Load(w.seat(o.id, jury))
		if err != nil || r == nil {
			return false
		}
	}
	return true
}

// sealHeldVote can reuse a verdict on a newly assigned seat. Retry abstentions while time remains.
func (w *judgeWorker) sealHeldVote(o judgeObservation) {
	box, err := w.sealedBox()
	if err != nil {
		return
	}
	var vote int32
	bare := false
	for _, redo := range []bool{false, true} {
		on, at, jury := o.audit.onAudit, o.audit.auditAt, sealbox.JuryAudit
		if redo {
			on, at, jury = o.audit.onRedo, o.audit.redoAt, sealbox.JuryRedo
		}
		if !on || at == 0 {
			continue
		}
		r, err := box.Load(w.seat(o.id, jury))
		switch {
		case err != nil:
			return
		case r == nil:
			bare = true
		case r.Vote == sealbox.VoteValid || (r.Vote == sealbox.VoteInvalid && w.config.divergenceArmed):
			vote = r.Vote
		}
	}
	if !bare || vote == 0 {
		return
	}
	if _, _, err := w.sendSealedVote(o, vote, nil); err != nil {
		fmt.Printf("[judge] %s sealed verdict for %s on a new seat: %v\n", w.chain.ID, o.id, err)
	}
}

// sealedBare says whether a placed seat of a job holds no record (or one that does not read): nothing is fixed on it
// yet. A seat on a jury in the open never holds one; an abstention noted for it posts nothing (sendSealedVote).
func (w *judgeWorker) sealedBare(o judgeObservation) bool {
	box, err := w.sealedBox()
	if err != nil {
		return true
	}
	for _, redo := range []bool{false, true} {
		on, at, jury := o.audit.onAudit, o.audit.auditAt, sealbox.JuryAudit
		if redo {
			on, at, jury = o.audit.onRedo, o.audit.redoAt, sealbox.JuryRedo
		}
		if !on || at == 0 {
			continue
		}
		if r, err := box.Load(w.seat(o.id, jury)); err != nil || r == nil {
			return true
		}
	}
	return false
}

// An absent judge may still gain an audit seat in a replacement round.
func (w *judgeWorker) auditGainsSeats(id string, at int64) bool {
	if at == 0 {
		return true
	}
	if _, err := w.sealedBox(); err != nil {
		return true
	}
	latest, err := w.chain.latestHeight()
	if err != nil {
		return true
	}
	c, err := w.juryClockAt(w.seat(id, sealbox.JuryAudit), at, latest)
	return err != nil || (c.sealed && !c.final)
}

// Keep servicing sealed seats during long judgements.
const sealedEvery = 5 * time.Second

// Start servicing the current jobs immediately and stop when the pass ends.
func (w *judgeWorker) sealedPass(jobs []judgeJob) func() {
	w.sealed.passing, w.sealed.jobs, w.sealed.last = true, jobs, time.Now()
	return func() {
		w.sealed.passing, w.sealed.jobs = false, nil
		if w.sealed.read != nil {
			w.sealed.read.over = true
		}
	}
}

// sealedTurn is the turn of the sealed duties: sealedEvery unless a bench sets its own.
func (w *judgeWorker) sealedTurn() time.Duration {
	if w.sealed.every > 0 {
		return w.sealed.every
	}
	return sealedEvery
}

// sealedTickDue runs a turn of the sealed duties when one is due: between the relay reads of a pass's observation
// loop, each of which may wait 10 s and then 0.3 s (relayGet), and which a pass makes for every job it observes.
func (w *judgeWorker) sealedTickDue(now time.Time) {
	if now.Sub(w.sealed.last) >= w.sealedTurn() {
		w.sealedTick()
	}
}

// sealedTick services pending duties during a pass.
func (w *judgeWorker) sealedTick() {
	if !w.sealed.passing {
		return
	}
	w.sealedAbstentions(w.sealed.jobs)
	if err := w.sealedDuties(w.sealed.jobs); err != nil {
		fmt.Printf("[judge] %s sealed duties: %v\n", w.chain.ID, err)
	}
	now := time.Now()
	for _, j := range w.sealed.jobs {
		if a := w.auditOf(j); a != nil {
			w.watchSeats(judgeObservation{judgeJob: j, audit: a}, now)
		}
	}
	w.relist(now)
	if w.sealed.ticked != nil {
		w.sealed.ticked()
	}
	w.sealed.last = time.Now()
}

// relist refreshes disputes during long passes so new seats can meet their deadlines.
func (w *judgeWorker) relist(now time.Time) {
	if w.sealed.read == nil {
		if now.Sub(w.listed) < judgeSeatRecheck(w.options.pause) {
			return
		}
		r, walk := &listRead{done: make(chan jobList, 1)}, now.Before(w.seatsOff)
		w.sealed.read = r
		go func() {
			defer func() {
				if p := recover(); p != nil {
					r.done <- jobList{err: fmt.Errorf("the job list: %v", p)}
				}
			}()
			r.done <- w.askList(walk)
		}()
		return
	}
	r := w.sealed.read
	var list jobList
	select {
	case list = <-r.done:
		w.sealed.read = nil
	default:
		return
	}
	if r.over {
		return
	}
	jobs, err := w.takeList(list)
	if err != nil {
		return // the pass keeps the list it has, and the next one says why the list does not read
	}
	for _, old := range w.sealed.jobs {
		if !slices.ContainsFunc(jobs, func(j judgeJob) bool { return j.id == old.id }) {
			jobs = append(jobs, old)
		}
	}
	w.sealed.jobs = jobs
}

// boundJudgement gives every engine call for this judgement the same deadline.
func (w *judgeWorker) boundJudgement(o judgeObservation) (ctx context.Context, done func()) {
	block := sealedEvery // one block, as the turn of the duties
	if w.sealed.block > 0 {
		block = w.sealed.block
	}
	ctx, cancel := context.WithCancel(context.Background())
	clock := time.AfterFunc(math.MaxInt64, cancel)
	var placed [2]int64
	bound := func() {
		placed = [2]int64{o.audit.auditAt, o.audit.redoAt}
		clock.Stop()
		if left, known := w.commitBlocksLeft(o); known && left <= 0 {
			cancel()
		} else if known {
			clock.Reset(time.Duration(left) * block)
		}
	}
	bound()
	w.engine.ctx = ctx
	w.sealed.ticked = func() {
		if w.sealedHeld(o) {
			cancel()
		} else if placed != [2]int64{o.audit.auditAt, o.audit.redoAt} {
			bound()
		}
	}
	return ctx, func() { clock.Stop(); cancel(); w.engine.ctx, w.sealed.ticked = nil, nil }
}

// cutShort says whether a judgement ended on its time bound. A verdict reached before the cut stands.
func cutShort(ctx context.Context, r judgeResult, err error) bool {
	return ctx.Err() != nil && (err != nil || r.Verdict == judgeUnknown)
}

// commitBlocksLeft counts the blocks left in the commit phase of the job's seats that hold no vote yet, the longest of
// them. known=false: one of these seats has no such deadline, or it does not read.
func (w *judgeWorker) commitBlocksLeft(o judgeObservation) (left int64, known bool) {
	box, err := w.sealedBox()
	if err != nil {
		return 0, false
	}
	latest, err := w.chain.latestHeight()
	if err != nil {
		return 0, false
	}
	for _, redo := range []bool{false, true} {
		on, at, jury := o.audit.onAudit, o.audit.auditAt, sealbox.JuryAudit
		if redo {
			on, at, jury = o.audit.onRedo, o.audit.redoAt, sealbox.JuryRedo
		}
		if !on {
			continue
		}
		if at == 0 {
			return 0, false
		}
		s := w.seat(o.id, jury)
		if r, err := box.Load(s); err == nil && r != nil {
			continue
		}
		c, err := w.juryClockAt(s, at, latest)
		if err != nil || !c.sealed {
			return 0, false
		}
		left, known = max(left, c.commitEnd-latest), true
	}
	return left, known
}

// whileEngine keeps servicing sealed seats during a slow engine call.
func (w *judgeWorker) whileEngine(call func()) {
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		call()
	}()
	tick := time.NewTicker(w.sealedTurn())
	defer tick.Stop()
	for {
		select {
		case p := <-done:
			if p != nil {
				panic(p)
			}
			return
		case <-tick.C:
			w.sealedTick()
		}
	}
}
