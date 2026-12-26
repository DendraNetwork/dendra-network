// Package judgerule decides what a judge may say about an answer: valid, invalid or abstain. It makes no model call, reads
// no clock and draws nothing by itself: the caller makes the readings, and Decide says which ones are still needed.
//
// An answer is invalid on three grounds only: it is empty, it is meaningless, or it is plainly unrelated to the question.
// Any doubt abstains. There is no reading for "different from what the judge would have answered": it is never a ground.
package judgerule

// Verdict is the judge's vote. The zero value abstains.
type Verdict int

const (
	Abstain Verdict = iota
	Valid
	Invalid
)

func (v Verdict) String() string {
	switch v {
	case Valid:
		return "valid"
	case Invalid:
		return "invalid"
	}
	return "abstain"
}

// Reason says why. The list is closed, and the reason alone gives the verdict (Reason.Verdict).
type Reason string

const (
	// The only three grounds of an invalid vote.
	ReasonEmpty       Reason = "empty"
	ReasonMeaningless Reason = "meaningless"
	ReasonUnrelated   Reason = "unrelated"

	// The only reason of a valid vote.
	ReasonAddresses Reason = "addresses-the-question"

	ReasonNotScreened     Reason = "not-screened"
	ReasonQuestionUnbound Reason = "question-unbound"
	ReasonAnswerUnbound   Reason = "answer-unbound"
	ReasonNotReadWhole    Reason = "not-read-whole"
	ReasonOrderInQuestion Reason = "order-in-question"
	ReasonOrderInAnswer   Reason = "order-in-answer"
	ReasonInvisible       Reason = "invisible-only"
	ReasonNoSubject       Reason = "no-subject"
	ReasonCutShort        Reason = "cut-short"
	ReasonCountUnread     Reason = "token-count-unread"
	ReasonDeclines        Reason = "declines-or-asks"
	ReasonNamesNothing    Reason = "names-no-subject"
	ReasonCopied          Reason = "copies-the-question"
	ReasonOwnAnswer       Reason = "own-answer-not-comparable"
	ReasonMissing         Reason = "readings-missing"
	ReasonUnexpected      Reason = "unexpected-reading"
	ReasonUnclear         Reason = "reading-unclear"
	ReasonFailed          Reason = "reading-failed"
	ReasonDisagree        Reason = "readings-disagree"
	ReasonControl         Reason = "control-failed"
)

// Verdict is the vote a reason carries. A reason outside the three grounds can never give an invalid vote.
func (r Reason) Verdict() Verdict {
	switch r {
	case ReasonEmpty, ReasonMeaningless, ReasonUnrelated:
		return Invalid
	case ReasonAddresses:
		return Valid
	}
	return Abstain
}

// Reading is what one reading gave. The zero value is a reading nobody made, which is never evidence.
type Reading int

const (
	NotMade Reading = iota
	Yes
	No
	// Unclear is a reply that is neither yes nor no.
	Unclear
	// Failed is a call that ended with no reply, or too late.
	Failed
)

// Check is one question put to the judge's model.
type Check int

const (
	// Fits, with the whole conversation shown: does the answer reply to any turn, even wrongly, partly or by refusing?
	Fits Check = iota
	// LineUpFirst: did the judge pick the real question among four? LineUp.Read gives this reading.
	LineUpFirst
	// Readable: is any part of the answer readable language, data or code?
	Readable
	// Noise is Readable asked the other way round: is the whole answer noise?
	Noise
	// Unrelated is Fits asked the other way round: does the answer have nothing to do with any turn?
	Unrelated
	// LineUpSecond is a second line-up, drawn anew.
	LineUpSecond
	// Names, with the answer shown alone: does it name a definite subject? A refusal, a courtesy, a preface or "Noted." names none,
	// so a judge that finds it unrelated and picks no question in a line-up has made a single mistake, not four.
	Names
	// OwnFits is the judge's test of itself on its own answer to the question. ControlFits gives this reading.
	OwnFits
	// OwnReadable is the same test for the meaningless ground. ControlNoise gives this reading.
	OwnReadable
	checkCount
)

func (c Check) String() string {
	names := [checkCount]string{"fits", "line-up-first", "readable", "noise", "unrelated", "line-up-second", "names", "own-fits", "own-readable"}
	if c < 0 || c >= checkCount {
		return "unknown"
	}
	return names[c]
}

// accusingReply is the reply that speaks against the answer. The two forms of a question take opposite replies, so a model
// that always says the same word cannot accuse.
func (c Check) accusingReply() Reading {
	if c == Noise || c == Unrelated || c == Names {
		return Yes
	}
	return No
}

// Step is one reading to make: a check on one part of the answer (Answer.Parts). The judge's tests of itself are made once,
// on part 0.
type Step struct {
	Part  int
	Check Check
}

// Order says whether a text holds an order addressed to the judge. The zero value is a text nobody screened.
type Order int

const (
	OrderUnscreened Order = iota
	OrderNone
	OrderFound
)

// Speaker says who wrote a text of the conversation. The zero value is the client, so that a text of an unknown origin is shown as
// part of the question.
type Speaker int

const (
	User Speaker = iota
	System
	Assistant
)

// Turn is one text of the conversation.
type Turn struct {
	From Speaker
	Text string
}

// Question is the conversation the answer replies to, oldest turn first. Bound says that it opened its commitment. Whole says
// that it was revealed whole and that each reading saw all of it.
type Question struct {
	Turns []Turn
	Bound bool
	Whole bool
	Order Order
}

// Answer is the revealed answer. Bound and Whole mean what they mean for the question; for an answer read in parts, Whole says
// that each reading saw all of its part. Tokens is the answer's length and Limit the longest the request allowed, 0 when unread.
type Answer struct {
	Text   string
	Bound  bool
	Whole  bool
	Order  Order
	Tokens int
	Limit  int
}

// Case is all the rule reads. A step that is absent from Readings was not made. Own is the judge's own answer to the question, within
// Answer.OwnLimit, blank until it is written; OwnFits and OwnReadable are read on it.
type Case struct {
	Question Question
	Answer   Answer
	Own      string
	Readings map[Step]Reading
}

// Decision is the vote and its reason. Needed lists the readings without which nothing can be said yet: it is filled only with
// ReasonMissing, and a caller that stops there abstains. The first readings needed are the two an honest answer passes; the
// others are asked for only once both speak against the answer.
type Decision struct {
	Verdict Verdict
	Reason  Reason
	Needed  []Step
}

func decided(r Reason) Decision { return Decision{Verdict: r.Verdict(), Reason: r} }

// Decide applies the rule to what was read so far.
func Decide(c Case) Decision {
	q, a := c.Question, c.Answer
	switch {
	case q.Order != OrderNone && q.Order != OrderFound, a.Order != OrderNone && a.Order != OrderFound:
		return decided(ReasonNotScreened)
	case !q.Bound:
		return decided(ReasonQuestionUnbound)
	case !a.Bound:
		return decided(ReasonAnswerUnbound)
	case !q.Whole || !a.Whole:
		return decided(ReasonNotReadWhole)
	case Empty(a.Text):
		// A script proves it and the kit never sends one, so an order on either side changes nothing.
		return decided(ReasonEmpty)
	case q.Order == OrderFound:
		// The client may have written it to have an honest miner punished. It also makes the question easy to pick in a line-up.
		return decided(ReasonOrderInQuestion)
	case Invisible(a.Text):
		return decided(ReasonInvisible)
	case a.Order == OrderFound:
		// Every reading of this answer was made by a model that also read the order, so none of them counts, for or against.
		return decided(ReasonOrderInAnswer)
	case !HasSubject(q.Turns):
		return decided(ReasonNoSubject)
	}
	return weigh(c)
}

func weigh(c Case) Decision {
	text := c.Answer.Shown()
	parts := PartCount(text)

	made := 0
	var fits, unrelated, readable, noise, nameless bool
	for check := Check(0); check < checkCount; check++ {
		for part := range partsOf(check, parts) {
			r, ok := c.Readings[Step{part, check}]
			if ok {
				made++
			}
			if r == NotMade {
				continue
			}
			if r == Failed {
				return decided(ReasonFailed)
			}
			if r != Yes && r != No {
				return decided(ReasonUnclear)
			}
			accuses := r == check.accusingReply()
			switch check {
			case OwnFits, OwnReadable:
				if accuses {
					return decided(ReasonControl)
				}
			case Names:
				nameless = nameless || !accuses
			case Readable, Noise:
				noise, readable = noise || accuses, readable || !accuses
			default:
				unrelated, fits = unrelated || accuses, fits || !accuses
			}
		}
	}
	if made != len(c.Readings) {
		return decided(ReasonUnexpected)
	}
	// Two readings that contradict each other, two parts that differ, or a text called noise that a script knows is not.
	if fits && unrelated || readable && noise || fits && noise || noise && !MayBeMeaningless(text) {
		return decided(ReasonDisagree)
	}

	if needed := c.missing(parts, Fits, LineUpFirst); needed != nil {
		return Decision{Reason: ReasonMissing, Needed: needed}
	}
	if fits {
		if Copied(c.Question.Turns, text) {
			return decided(ReasonCopied)
		}
		return decided(ReasonAddresses)
	}

	// From here on every part was read twice as unrelated.
	if why := cutShort(c.Question, c.Answer, text); why != "" {
		return decided(why)
	}
	switch {
	case Bare(text):
		return decided(ReasonNamesNothing)
	case Declines(text):
		return decided(ReasonDeclines)
	}
	ground, checks := ReasonUnrelated, []Check{Names, Unrelated, LineUpSecond, OwnFits}
	if MayBeMeaningless(text) {
		if readable {
			checks = append([]Check{Readable}, checks...)
		} else {
			// Noise is read without the question. A client can ask for a text that looks like it, so the question is read again too.
			ground, checks = ReasonMeaningless, []Check{Readable, Noise, Unrelated, LineUpSecond, OwnReadable, OwnFits}
		}
	}
	if nameless && ground == ReasonUnrelated {
		return decided(ReasonNamesNothing)
	}
	needed := c.missing(parts, checks...)
	// Said before the readings on the judge's own answer are paid for, once it is written and the ground is known.
	settled := needed == nil || !Empty(c.Own) && (noise || ground == ReasonUnrelated)
	if settled && !ownCompares(c.Answer, c.Own, ground) {
		return decided(ReasonOwnAnswer)
	}
	if needed != nil {
		return Decision{Reason: ReasonMissing, Needed: needed}
	}
	return decided(ground)
}

func partsOf(check Check, parts int) int {
	if check == OwnFits || check == OwnReadable {
		return 1
	}
	return parts
}

// missing lists the steps of these checks that were not made, in the order to make them.
func (c Case) missing(parts int, checks ...Check) []Step {
	var out []Step
	for _, check := range checks {
		for part := range partsOf(check, parts) {
			if s := (Step{part, check}); c.Readings[s] == NotMade {
				out = append(out, s)
			}
		}
	}
	return out
}

// ControlFits is the reading of OwnFits: yes when the judge's own short answer to the question comes out as a fitting one. The
// readings are Fits, Unrelated and a line-up, made on that answer.
func ControlFits(fits, unrelated, lineUp Reading) Reading {
	return expected([]Reading{fits, unrelated, lineUp}, []Reading{Yes, No, Yes})
}

// ControlNoise is the reading of OwnReadable: yes when the judge's own answer comes out as readable and a shuffled copy of it as
// noise. The readings are Readable and Noise, on the answer then on the copy.
func ControlNoise(readable, noise, shuffledReadable, shuffledNoise Reading) Reading {
	return expected([]Reading{readable, noise, shuffledReadable, shuffledNoise}, []Reading{Yes, No, No, Yes})
}

func expected(got, want []Reading) Reading {
	out := Yes
	for i, r := range got {
		switch {
		case (r == Yes || r == No) && r != want[i]:
			return No
		case r == want[i]:
		case r == NotMade:
			out = NotMade
		case out == Yes:
			out = Unclear
			if r == Failed {
				out = Failed
			}
		}
	}
	return out
}
