package judgeseat

import (
	"fmt"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// record is a declaration this process sent back (JudgeSeat.returned) or one whose fate was not read
// (JudgeSeat.pending): the declaration height and the last verdict height it held then.
type record struct{ height, lastVerdict uint64 }

// Seat is miner.py::JudgeSeat: the judge declaration of one miner, kept in step with its role
// (Action), noted in the state document (`judge_declaration`). A declared judge the chain no longer draws is
// sent back through ret; stopped names why this process declares nothing any more.
type Seat struct {
	ID string
	// Chain reads through the CLI and signs `tx jobs declare-judge <id> <value>` through the identity's
	// signer (chaincli.Chain.TxRetry: the closed list of messages, one lock per identity).
	Chain presence.Chain
	CLI   *presence.KitCLI
	// Ready says whether this machine's judge can answer an audit now (AnswerReady).
	Relay func() (Ready, string)
	Ready func() (Ready, string)
	Note  func(name string, v map[string]any)
	Log   func(string)

	nextAt     time.Time
	stopped    string
	readSaid   string
	returnSaid string
	returned   *record
	pending    *record

	waitingForJudge  bool
	triedDeclaration bool
	// A repeated exclusion backs off while the probes look healthy.
	outage       bool
	heldInterval time.Duration
}

// Wake makes the next turn read at once: the drain or the epoch changed (JudgeSeat.wake).
func (s *Seat) Wake() { s.nextAt = time.Time{} }

// Stopped is why this process declares nothing any more, or "".
func (s *Seat) Stopped() string { return s.stopped }

func (s *Seat) log(line string) {
	if s.Log != nil {
		s.Log(line)
	}
}

func (s *Seat) note(at time.Time, fields map[string]any) {
	if s.Note == nil {
		return
	}
	v := map[string]any{"at": at.Unix()}
	for k, x := range fields {
		v[k] = x
	}
	s.Note("judge_declaration", v)
}

func (s *Seat) run(args ...string) presence.Answer { return s.Chain.Run(args...) }

func (s *Seat) sayOnce(key, line string) {
	if key != s.returnSaid {
		s.returnSaid = key
		s.log(line)
	}
}

// Turn is JudgeSeat.turn: one turn, which returns the value sent and accepted ("true" or "false"), or "".
func (s *Seat) Turn(now time.Time, acting string, roleOn, draining, registered bool) string {
	start := time.Now()
	clock := func() time.Time { return now.Add(time.Since(start)) }
	roleWord := "off"
	if roleOn {
		roleWord = "on"
	}
	with := func(fields map[string]any) map[string]any {
		fields["role"], fields["draining"] = roleWord, draining
		return fields
	}
	if acting != presence.EpochApplied {
		s.note(clock(), with(map[string]any{"state": "not_sent", "why": "the chain is not known to run epoch 15"}))
		return ""
	}
	if !registered {
		// A node outage also makes the registration task report false. Read the
		// declaration before attributing the hold to the node or clearing it.
		if s.returned != nil && !now.Before(s.nextAt) {
			state, _, _ := ReadDeclaration(s.run, s.CLI, s.Chain.NodeFlags(), s.ID)
			s.nextAt = now.Add(TurnEvery)
			if state == ReadUnknown {
				s.outage = true
				s.delayHeldProbe(now)
			}
		}
		s.note(clock(), with(map[string]any{"state": "not_sent", "why": "the chain does not record this miner with this key as operator"}))
		return ""
	}
	if s.stopped != "" {
		return ""
	}
	if now.Before(s.nextAt) {
		if !s.waitingForJudge || !roleOn || draining {
			return ""
		}
		if ready, _ := s.judgeReady(); ready != ReadyYes {
			return ""
		}
	}
	s.waitingForJudge = false
	s.nextAt = now.Add(TurnEvery)
	if s.CLI.Has([]string{"tx", "jobs"}, "declare-judge", "") == 0 {
		s.stopped = "kit_cli_predates_plan"
		s.CLI.Predates(s.ID, "`tx jobs declare-judge`")
		s.note(clock(), with(map[string]any{"state": s.stopped, "why": "the kit's dendrad predates the plan: update the kit with " + hostcmd.Update("")}))
		return ""
	}
	node := s.Chain.NodeFlags()
	state, fields, why := ReadDeclaration(s.run, s.CLI, node, s.ID)
	if state == ReadUnsupported {
		s.stopped = "no_read"
		s.note(clock(), with(map[string]any{"state": s.stopped, "why": why}))
		s.log(fmt.Sprintf("[daemon] %s: the chain runs epoch 15 and %s, the read of a miner's judge declaration: no declaration is sent, either way, since a `true` sent blind could clear the missed-draw count. The epoch 15 chain draws an undeclared miner into no jury. Said once.", s.ID, why))
		return ""
	}
	read := state == Declared || state == NotDeclared
	if !read && s.returned != nil {
		s.outage = true
		s.delayHeldProbe(now)
	}
	if s.pending != nil && read {
		s.adopt(state, fields)
	}
	if state != s.readSaid && read {
		s.readSaid = state
		held := "holds no judge declaration for this miner."
		if state == Declared {
			held = fmt.Sprintf("holds this miner's judge declaration (declared at height %d, missed draws %d).", fields.DeclaredHeight, fields.MissedDraws)
		}
		tail := "."
		if draining {
			tail = ", draining."
		}
		s.log(fmt.Sprintf("[daemon] %s: the chain %s Judge role %s%s", s.ID, held, roleWord, tail))
	}
	act := Action(acting, roleOn, draining, registered, state)
	if act == "true" {
		ready, why := s.relayReady()
		if ready == ReadyYes {
			ready, why = s.judgeReady()
			// Only bring forward the first attempt when the judge finishes starting.
			s.waitingForJudge = ready != ReadyYes && !s.triedDeclaration
		}
		if ready != ReadyYes {
			s.note(clock(), with(map[string]any{"state": state, "read": fields.doc(), "sent": nil, "why": why}))
			return ""
		}
	}
	var back map[string]any
	// Action already answered "false" for a declared judge whose role is off or that is draining.
	if act == "" && state == Declared {
		act, back = s.ret(now, acting, roleOn, draining, registered, state, fields)
	}
	n := with(map[string]any{"state": state, "read": fields.doc(), "why": why, "sent": nil})
	if back != nil {
		n["why"], n["exclusion"] = back["why"], back
	}
	if act != "" {
		n["sent"] = act
	}
	s.note(clock(), n)
	if act == "" {
		return ""
	}
	s.triedDeclaration = true
	out, _ := s.Chain.Tx("declare-judge", []string{s.ID, act}, nil)
	h, ok := s.Chain.Fate(out)
	if ok && h > 0 {
		s.readSaid = NotDeclared
		if act == "true" {
			s.readSaid = Declared
		}
		s.outage, s.heldInterval = false, 0
		s.returned = nil
		if back != nil {
			s.returned = &record{h, fields.LastVerdictHeight}
			s.returnSaid = ""
		}
		done := with(map[string]any{"state": s.readSaid, "sent": act, "height": h})
		if back != nil {
			done["why"], done["exclusion"] = back["why"], back
		}
		s.note(clock(), done)
		if act == "true" {
			s.log(fmt.Sprintf("[daemon] %s: judge declared on chain at height %d (declare-judge true): the epoch 15 chain may draw this miner into a jury, and its judge worker answers the seats it gets.", s.ID, h))
		} else {
			cause := "the judge role is off"
			if draining {
				cause = "this miner is draining"
			}
			s.log(fmt.Sprintf("[daemon] %s: judge declaration withdrawn on chain at height %d (declare-judge false, %s): no new jury seat; a seat already anchored stays until its audit concludes.", s.ID, h, cause))
		}
		return act
	}
	sentWhy := presence.TxErr(out)
	if sentWhy == "" {
		sentWhy = "its fate was not read"
	}
	if back != nil {
		// A return that landed unseen would otherwise leave no record, and its next exclusion would be sent back.
		s.pending = &record{fields.DeclaredHeight, fields.LastVerdictHeight}
	}
	s.note(clock(), with(map[string]any{"state": "not_confirmed", "sent": act, "why": sentWhy}))
	s.log(fmt.Sprintf("[daemon] %s: declare-judge %s not confirmed (%s); the declaration is read again in %d s before anything is sent.", s.ID, act, sentWhy, int(TurnEvery.Seconds())))
	return ""
}

// adopt is JudgeSeat._adopt: the first reading after a return whose fate was not read says it. A
// declaration dated past the one read before the send is that return, recorded as if it had been confirmed;
// anything else means it did not land, and the record goes.
func (s *Seat) adopt(state string, f *Fields) {
	p := s.pending
	s.pending = nil
	if state == Declared && f != nil && f.DeclaredHeight > p.height {
		s.returned = &record{f.DeclaredHeight, p.lastVerdict}
		s.outage, s.heldInterval = false, 0
		s.log(fmt.Sprintf("[daemon] %s: the declare-judge true whose fate was not read landed: the chain dates this judge's declaration at height %d.", s.ID, f.DeclaredHeight))
	}
}

func (s *Seat) relayReady() (Ready, string) {
	if s.Relay == nil {
		return ReadyUnknown, "the relay address is unknown"
	}
	return s.Relay()
}

func (s *Seat) answerReady() (Ready, string) {
	if ready, why := s.relayReady(); ready != ReadyYes {
		return ready, why
	}
	return s.judgeReady()
}

func (s *Seat) judgeReady() (Ready, string) {
	if s.Ready == nil {
		return ReadyUnknown, "no readiness reading is wired"
	}
	return s.Ready()
}

// delayHeldProbe bounds the time to observe recovery even during an extended outage.
func (s *Seat) delayHeldProbe(now time.Time) {
	s.heldInterval = max(TurnEvery, min(6*TurnEvery, 2*s.heldInterval))
	s.nextAt = now.Add(s.heldInterval)
}

// ret is JudgeSeat._return: ("true" or "", the `exclusion` note) for a declared judge Action sends nothing
// about. Exclusion on the chain's limits and height, then the readiness of the judge, then ReturnAction; the
// limits, the height and the judge are read only when the step before them asks for it. Each outcome is logged
// once, until it changes.
func (s *Seat) ret(now time.Time, acting string, roleOn, draining, registered bool, state string, f *Fields) (string, map[string]any) {
	node := s.Chain.NodeFlags()
	limits, lwhy := ReadLimits(s.run, node)
	var height *int64
	if limits != nil {
		height = ChainHeight(s.run, node)
	}
	word, ewhy := Exclusion(f, limits, height)
	cause := ewhy
	if word == ExclusionUnknown && limits == nil {
		ewhy = fmt.Sprintf("%s (%s)", ewhy, lwhy)
	}
	note := map[string]any{"state": word, "why": ewhy, "height": nil}
	if height != nil {
		note["height"] = *height
	}
	if limits != nil {
		note["missed_draws_max"], note["window_blocks"] = limits.MissedDrawsMax, limits.WindowBlocks
	}
	turn := int(TurnEvery.Seconds())
	switch word {
	case ExclusionNone:
		s.outage, s.heldInterval = false, 0
		s.returnSaid = ""
		return "", note
	case ExclusionUnknown:
		if s.returned != nil {
			s.outage = true
			s.delayHeldProbe(now)
			turn = int(s.heldInterval.Seconds())
		}
		s.sayOnce(word+":"+cause, fmt.Sprintf("[daemon] %s: whether the chain still draws this judge is not known (%s): no new declaration is sent on that. Read again in %d s. Said once until it changes.", s.ID, ewhy, turn))
		note["why"] = "whether the chain still draws this judge is not known: " + ewhy
		return "", note
	}
	// Held: the declaration is the one this process sent back, no answer moved its last verdict since, and it
	// was seated since on a concluded audit it left unanswered (the chain bills only seats drawn under the
	// declaration it holds, keeper/judge.go::recordMissedDraws).
	r := s.returned
	missed := f.MissedDraws
	held := r != nil && f.DeclaredHeight == r.height && f.LastVerdictHeight == r.lastVerdict && missed > 0
	ready, rwhy := s.answerReady()
	if held && (ready != ReadyYes || (!s.outage && s.heldInterval < 6*TurnEvery)) {
		if ready != ReadyYes {
			s.outage = true
		}
		s.delayHeldProbe(now)
		note["judge"], note["judge_why"] = "held", rwhy
		note["why"] = "the judge missed another draw and will retry after the readiness backoff"
		s.sayOnce(word+":held:"+ready.word(), fmt.Sprintf("[daemon] %s: judge declaration held (%s). Readiness will be checked again in %s.", s.ID, rwhy, s.heldInterval))
		return "", note
	}
	act := ReturnAction(acting, roleOn, draining, registered, state, word, ready, false)
	note["judge"], note["judge_why"] = ready.word(), rwhy
	if act != "" {
		note["why"] = ewhy + "; its judge can answer now: declared again"
		s.sayOnce(word+":ready", fmt.Sprintf("[daemon] %s: the chain no longer draws this judge (%s), and its judge can answer now (%s): declare-judge true, which clears its missed draws and opens its window again from the height it lands at.", s.ID, ewhy, rwhy))
		return act, note
	}
	note["why"] = fmt.Sprintf("%s; not declared again: %s", ewhy, rwhy)
	s.sayOnce(word+":"+ready.word(), fmt.Sprintf("[daemon] %s: the chain no longer draws this judge (%s), and it is not declared again: %s. This daemon declares it again by itself once its judge can answer (read every %d s). Said once until it changes.", s.ID, ewhy, rwhy, turn))
	return "", note
}
