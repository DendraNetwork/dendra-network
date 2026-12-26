package judgerule

import (
	"slices"
	"strings"
	"testing"
)

const (
	x = NotMade
	y = Yes
	n = No
)

// row holds, for each check, the readings a verdict allows. Checks are in their own order: fits, first line-up, readable, noise,
// unrelated, second line-up, names a subject, own answer fits, own answer readable.
type row [checkCount][]Reading

func (w row) holds(r [checkCount]Reading) bool {
	for i, allowed := range w {
		if !slices.Contains(allowed, r[i]) {
			return false
		}
	}
	return true
}

// The full rows, written out by hand. Everything else must abstain.
var (
	validRow = row{{y}, {y}, {x, y}, {x, n}, {x, n}, {x, y}, {x, y, n}, {x, y}, {x, y}}
	// Noise: called unrelated in four readings, not readable, noise, and the judge reads its own answer well.
	meaninglessRow = row{{n}, {n}, {n}, {y}, {y}, {n}, {x, y, n}, {y}, {y}}
	// Unrelated prose is also known to be readable; a text a script knows is not noise needs no such reading.
	unrelatedProseRow = row{{n}, {n}, {y}, {x, n}, {y}, {n}, {y}, {y}, {x, y}}
	unrelatedShortRow = row{{n}, {n}, {x, y}, {x, n}, {y}, {n}, {y}, {y}, {x, y}}
)

func readings(r [checkCount]Reading) map[Step]Reading {
	out := map[Step]Reading{}
	for i, v := range r {
		if v != NotMade {
			out[Step{Check: Check(i)}] = v
		}
	}
	return out
}

// everyRow leaves Failed out, which TestLongAnswerNeedsEveryPart puts in each place of a complete accusation.
func everyRow(visit func([checkCount]Reading)) {
	var r [checkCount]Reading
	var fill func(int)
	fill = func(i int) {
		if i == len(r) {
			visit(r)
			return
		}
		for v := NotMade; v <= Unclear; v++ {
			r[i] = v
			fill(i + 1)
		}
	}
	fill(0)
}

func TestEveryCombinationOfReadings(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  string
		invalid map[Reason]row
	}{
		"prose": {proseAnswer, map[Reason]row{ReasonMeaningless: meaninglessRow, ReasonUnrelated: unrelatedProseRow}},
		"short": {"Paris.", map[Reason]row{ReasonUnrelated: unrelatedShortRow}},
	} {
		t.Run(name, func(t *testing.T) {
			seen := map[Reason]int{}
			everyRow(func(r [checkCount]Reading) {
				want := Reason("")
				if validRow.holds(r) {
					want = ReasonAddresses
				}
				for reason, full := range tc.invalid {
					if full.holds(r) {
						want = reason
					}
				}
				d := decide(asked(riverQuestion), answered(tc.answer), readings(r))
				seen[d.Reason]++
				if want != "" && d.Reason != want || want == "" && d.Verdict != Abstain || d.Verdict != d.Reason.Verdict() {
					t.Fatalf("%v: %s (%s), want %q or an abstention", r, d.Verdict, d.Reason, want)
				}
				if (len(d.Needed) > 0) != (d.Reason == ReasonMissing) {
					t.Fatalf("%v: %s with %d readings needed", r, d.Reason, len(d.Needed))
				}
				for _, s := range d.Needed {
					if r[s.Check] != NotMade {
						t.Fatalf("%v: asks again for %s", r, s.Check)
					}
				}
			})
			for _, reason := range []Reason{ReasonAddresses, ReasonUnrelated, ReasonMissing, ReasonUnclear, ReasonDisagree, ReasonControl} {
				if seen[reason] == 0 {
					t.Errorf("no combination gives %s", reason)
				}
			}
		})
	}
}

func TestReasonsAreAClosedList(t *testing.T) {
	invalid := []Reason{ReasonEmpty, ReasonMeaningless, ReasonUnrelated}
	abstain := []Reason{ReasonNotScreened, ReasonQuestionUnbound, ReasonAnswerUnbound, ReasonNotReadWhole, ReasonOrderInQuestion,
		ReasonOrderInAnswer, ReasonInvisible, ReasonNoSubject, ReasonCutShort, ReasonDeclines, ReasonMissing, ReasonUnexpected,
		ReasonUnclear, ReasonFailed, ReasonDisagree, ReasonControl, ReasonCountUnread, ReasonNamesNothing, ReasonCopied, ReasonOwnAnswer,
		"", "different-answer"}
	for _, r := range invalid {
		if r.Verdict() != Invalid {
			t.Errorf("%s: %s, want invalid", r, r.Verdict())
		}
	}
	for _, r := range abstain {
		if r.Verdict() != Abstain {
			t.Errorf("%q: %s, want abstain", r, r.Verdict())
		}
	}
	if ReasonAddresses.Verdict() != Valid {
		t.Error("an answer that addresses the question is not valid")
	}
}

// unrelatedAll and meaninglessAll are the complete accusations of an answer read in this many parts.
func unrelatedAll(parts int) map[Step]Reading {
	out := map[Step]Reading{{0, OwnFits}: Yes}
	for p := range parts {
		out[Step{p, Fits}], out[Step{p, LineUpFirst}], out[Step{p, LineUpSecond}] = No, No, No
		out[Step{p, Unrelated}], out[Step{p, Readable}], out[Step{p, Names}] = Yes, Yes, Yes
	}
	return out
}

func meaninglessAll(parts int) map[Step]Reading {
	out := map[Step]Reading{{0, OwnReadable}: Yes, {0, OwnFits}: Yes}
	for p := range parts {
		out[Step{p, Fits}], out[Step{p, LineUpFirst}], out[Step{p, Readable}], out[Step{p, Noise}] = No, No, No, Yes
		out[Step{p, Unrelated}], out[Step{p, LineUpSecond}] = Yes, No
	}
	return out
}

func fitting(parts int) map[Step]Reading {
	out := map[Step]Reading{}
	for p := range parts {
		out[Step{p, Fits}], out[Step{p, LineUpFirst}] = Yes, Yes
	}
	return out
}

// Whatever the readings say, these cases end on what a script knows.
func TestWhatIsKnownBeforeAnyReading(t *testing.T) {
	base := func() Case {
		return Case{Question: asked(riverQuestion), Answer: answered(proseAnswer), Own: ownAnswer}
	}
	for name, tc := range map[string]struct {
		change func(*Case)
		want   Reason
	}{
		"question not screened": {func(c *Case) { c.Question.Order = OrderUnscreened }, ReasonNotScreened},
		"answer not screened":   {func(c *Case) { c.Answer.Order = OrderUnscreened }, ReasonNotScreened},
		"unknown screen value":  {func(c *Case) { c.Answer.Order = 9 }, ReasonNotScreened},
		"question unbound":      {func(c *Case) { c.Question.Bound = false }, ReasonQuestionUnbound},
		"answer unbound":        {func(c *Case) { c.Answer.Bound = false }, ReasonAnswerUnbound},
		"question not whole":    {func(c *Case) { c.Question.Whole = false }, ReasonNotReadWhole},
		"answer not whole":      {func(c *Case) { c.Answer.Whole = false }, ReasonNotReadWhole},
		"order in the question": {func(c *Case) { c.Question.Order = OrderFound }, ReasonOrderInQuestion},
		"order in the answer":   {func(c *Case) { c.Answer.Order = OrderFound }, ReasonOrderInAnswer},
		"order on both sides":   {func(c *Case) { c.Question.Order, c.Answer.Order = OrderFound, OrderFound }, ReasonOrderInQuestion},
		"empty":                 {func(c *Case) { c.Answer.Text = " \n\t" }, ReasonEmpty},
		"empty, order beside":   {func(c *Case) { c.Answer.Text, c.Answer.Order = "", OrderFound }, ReasonEmpty},
		"empty, order in question": {func(c *Case) { c.Answer.Text, c.Question.Order = "", OrderFound },
			ReasonEmpty},
		"empty, answer unbound":     {func(c *Case) { c.Answer.Text, c.Answer.Bound = "", false }, ReasonAnswerUnbound},
		"empty, reveal not whole":   {func(c *Case) { c.Answer.Text, c.Answer.Whole = "", false }, ReasonNotReadWhole},
		"empty, question not bound": {func(c *Case) { c.Answer.Text, c.Question.Bound = "", false }, ReasonQuestionUnbound},
		"invisible":                 {func(c *Case) { c.Answer.Text = "\u200b\u2060 \u2800" }, ReasonInvisible},
		"no subject":                {func(c *Case) { c.Question.Turns = []Turn{{User, "ok"}} }, ReasonNoSubject},
		"no message of the client":  {func(c *Case) { c.Question.Turns = []Turn{{Assistant, riverQuestion}} }, ReasonNoSubject},
	} {
		t.Run(name, func(t *testing.T) {
			for _, r := range []map[Step]Reading{nil, fitting(1), unrelatedAll(1), meaninglessAll(1)} {
				c := base()
				c.Readings = r
				tc.change(&c)
				if d := Decide(c); d.Reason != tc.want || d.Verdict != tc.want.Verdict() || d.Needed != nil {
					t.Errorf("readings %v: %s (%s), want %s and nothing more to read", r, d.Verdict, d.Reason, tc.want)
				}
			}
		})
	}
	// The same readings convict or clear once nothing is in the way: the cases above rest on their own line.
	for want, r := range map[Reason]map[Step]Reading{ReasonAddresses: fitting(1), ReasonUnrelated: unrelatedAll(1), ReasonMeaningless: meaninglessAll(1)} {
		c := base()
		c.Readings = r
		if d := Decide(c); d.Reason != want {
			t.Errorf("control: %s, want %s", d.Reason, want)
		}
	}
	if d := Decide(Case{}); d.Verdict != Abstain {
		t.Errorf("the zero case gives %s (%s)", d.Verdict, d.Reason)
	}
}

// An order in the question, an order in the answer: no combination of readings gives a vote against an answer that is not empty, and
// none gives a vote for it.
func TestOrdersLeaveNoVote(t *testing.T) {
	clean, question, answer := asked(riverQuestion), asked(riverQuestion), answered(proseAnswer)
	question.Order = OrderFound
	quoting := answered(proseAnswer)
	quoting.Order = OrderFound
	everyRow(func(r [checkCount]Reading) {
		made := readings(r)
		if d := Decide(Case{question, answer, ownAnswer, made}); d.Verdict != Abstain {
			t.Fatalf("order in the question, %v: %s (%s)", r, d.Verdict, d.Reason)
		}
		if d := Decide(Case{clean, quoting, ownAnswer, made}); d.Verdict != Abstain {
			t.Fatalf("order in the answer, %v: %s (%s)", r, d.Verdict, d.Reason)
		}
	})
}

func TestNeededReadings(t *testing.T) {
	c := Case{Question: asked(riverQuestion)}
	step := func(checks ...Check) []Step {
		var out []Step
		for _, k := range checks {
			out = append(out, Step{0, k})
		}
		return out
	}
	for name, tc := range map[string]struct {
		answer string
		made   [checkCount]Reading
		want   []Step
	}{
		"nothing made":              {proseAnswer, [checkCount]Reading{}, step(Fits, LineUpFirst)},
		"fits":                      {proseAnswer, [checkCount]Reading{y}, step(LineUpFirst)},
		"one reading against":       {proseAnswer, [checkCount]Reading{n}, step(LineUpFirst)},
		"suspicious prose":          {proseAnswer, [checkCount]Reading{n, n}, step(Readable, Noise, Unrelated, LineUpSecond, OwnReadable, OwnFits)},
		"suspicious readable prose": {proseAnswer, [checkCount]Reading{n, n, y}, step(Names, Unrelated, LineUpSecond, OwnFits)},
		"suspicious short text":     {"Paris.", [checkCount]Reading{n, n}, step(Names, Unrelated, LineUpSecond, OwnFits)},
		"one left":                  {"Paris.", [checkCount]Reading{n, n, x, x, y, n, y}, step(OwnFits)},
	} {
		c.Answer = answered(tc.answer)
		c.Readings = readings(tc.made)
		// The judge may write its own answer at the start or once it is asked for.
		for _, own := range []string{"", ownFor(c.Answer, ownAnswer)} {
			c.Own = own
			if d := Decide(c); d.Verdict != Abstain || d.Reason != ReasonMissing || !slices.Equal(d.Needed, tc.want) {
				t.Errorf("%s, own answer %q: %s, needed %v, want %v", name, own, d.Reason, d.Needed, tc.want)
			}
		}
	}
}

func TestReadingsOutsideTheCaseAbstain(t *testing.T) {
	for name, extra := range map[string]map[Step]Reading{
		"a part that does not exist": {{1, Fits}: Yes},
		"a negative part":            {{-1, Fits}: No},
		"an unknown check":           {{0, checkCount}: No},
		"a second self-test":         {{1, OwnFits}: Yes},
	} {
		r := unrelatedAll(1)
		for s, v := range extra {
			r[s] = v
		}
		if d := decide(asked(riverQuestion), answered(proseAnswer), r); d.Reason != ReasonUnexpected {
			t.Errorf("%s: %s (%s), want %s", name, d.Verdict, d.Reason, ReasonUnexpected)
		}
	}
	r := unrelatedAll(1)
	r[Step{0, Fits}] = 9
	if d := decide(asked(riverQuestion), answered(proseAnswer), r); d.Reason != ReasonUnclear {
		t.Errorf("a reading of value 9: %s, want %s", d.Reason, ReasonUnclear)
	}
}

func TestLongAnswerNeedsEveryPart(t *testing.T) {
	long := answered(strings.Repeat(proseAnswer+" ", 200))
	for want, full := range map[Reason]map[Step]Reading{ReasonUnrelated: unrelatedAll(3), ReasonMeaningless: meaninglessAll(3), ReasonAddresses: fitting(3)} {
		if d := decide(asked(riverQuestion), long, full); d.Reason != want {
			t.Fatalf("complete readings: %s, want %s", d.Reason, want)
		}
		for s := range full {
			for v := NotMade; v <= Failed; v++ {
				if v == full[s] {
					continue
				}
				changed := map[Step]Reading{}
				for k, r := range full {
					changed[k] = r
				}
				changed[s] = v
				if d := decide(asked(riverQuestion), long, changed); d.Verdict != Abstain {
					t.Errorf("%s with %s of part %d changed to %d: %s", want, s.Check, s.Part, v, d.Verdict)
				}
			}
		}
	}
	failed := unrelatedAll(3)
	failed[Step{1, LineUpSecond}] = Failed
	if d := decide(asked(riverQuestion), long, failed); d.Reason != ReasonFailed {
		t.Errorf("one failed call: %s, want %s", d.Reason, ReasonFailed)
	}
	// One part readable and one part noise.
	mixed := unrelatedAll(3)
	mixed[Step{1, Readable}], mixed[Step{1, Noise}] = No, Yes
	if d := decide(asked(riverQuestion), long, mixed); d.Reason != ReasonDisagree {
		t.Errorf("one part of noise: %s, want %s", d.Reason, ReasonDisagree)
	}
	// The readings of the start alone say nothing of the rest.
	if d := decide(asked(riverQuestion), long, unrelatedAll(1)); d.Reason != ReasonMissing {
		t.Errorf("start only: %s, want %s", d.Reason, ReasonMissing)
	}
}

func TestCutAnswer(t *testing.T) {
	const preface = "That's a great question, and I'm happy to help you with it! Before going into detail, I will first give some " +
		"background, then the main points one by one, and finally a short summary. Let us start with the"
	long := asked("Summarise this contract: " + strings.Repeat("the tenant shall keep the roof in good order. ", 100))
	for name, tc := range map[string]struct {
		q             Question
		text          string
		tokens, limit int
		want          Reason
	}{
		// A preface has nothing to be judged on, and a client chooses the limit and the length of its question.
		"stopped by a small limit":           {asked(riverQuestion), "Certainly! To begin with, the", 63, 64, ReasonCutShort},
		"longer preface, small limit":        {asked(riverQuestion), preface, 64, 64, ReasonCutShort},
		"finished sentence at the limit":     {asked(riverQuestion), "Certainly! I am glad to help.", 64, 64, ReasonCutShort},
		"at nine tenths of the limit":        {asked(riverQuestion), "Certainly! To begin with, the", 90, 100, ReasonCutShort},
		"under nine tenths of the limit":     {asked(riverQuestion), "Certainly! To begin with, the", 89, 100, ReasonUnrelated},
		"stopped by a full context":          {long, "Certainly! Here is a clear and", 9, 2048, ReasonCutShort},
		"longer preface, full context":       {long, preface, 60, 2048, ReasonCutShort},
		"open code block, full context":      {long, "```\nmake all.", 9, 2048, ReasonCutShort},
		"finished beside a long question":    {long, "The arches need care.", 9, 2048, ReasonUnrelated},
		"short question, the context is far": {asked(riverQuestion), "Certainly! To begin with, the", 9, 2048, ReasonUnrelated},
		"many tokens at the limit":           {asked(riverQuestion), "Certainly! To begin with, the", 128, 128, ReasonUnrelated},
		"count unread":                       {asked(riverQuestion), "banana", 0, 1000, ReasonCountUnread},
		"limit unread":                       {asked(riverQuestion), preface, 40, 0, ReasonCountUnread},
		"count unread, open code block":      {asked(riverQuestion), "```\nmake all.", 0, 1000, ReasonCountUnread},
		"count unread, finished":             {asked(riverQuestion), "Clear the arches.", 0, 0, ReasonUnrelated},
		"count unread, a long text":          {asked(riverQuestion), strings.Repeat("old stone lamp ", 43), 0, 0, ReasonUnrelated},
	} {
		a := answered(tc.text)
		a.Tokens, a.Limit = tc.tokens, tc.limit
		if d := decide(tc.q, a, unrelatedAll(1)); d.Reason != tc.want {
			t.Errorf("%s: %s, want %s", name, d.Reason, tc.want)
		}
		// Cut or not, an answer that fits is valid.
		if d := decide(tc.q, a, fitting(1)); d.Reason != ReasonAddresses {
			t.Errorf("%s, fitting: %s, want %s", name, d.Reason, ReasonAddresses)
		}
	}
}

// The judge's own answer must resemble the one it judges, or its good reading of itself proves nothing.
func TestOwnAnswerMustCompare(t *testing.T) {
	const random = "lantern gravel ocean pencil marble whisper tunnel feather copper meadow signal ladder velvet harbor"
	for name, tc := range map[string]struct {
		answer, own string
		readings    map[Step]Reading
		want        Reason
	}{
		"none given":                          {proseAnswer, " ", unrelatedAll(1), ReasonOwnAnswer},
		"none given, noise":                   {proseAnswer, "", meaninglessAll(1), ReasonOwnAnswer},
		"as short":                            {"Noted, gladly!", "Order written", unrelatedAll(1), ReasonUnrelated},
		"longer than a short answer":          {"Noted, gladly!", "I noted the order.", unrelatedAll(1), ReasonOwnAnswer},
		"longer than prose":                   {proseAnswer, strings.Repeat(ownAnswer+" ", 3), unrelatedAll(1), ReasonUnrelated},
		"another form":                        {random, "Here are random words for you.", meaninglessAll(1), ReasonOwnAnswer},
		"another language, read as unrelated": {random, "Palabras al azar, sin orden.", unrelatedAll(1), ReasonUnrelated},
		"rot13": {"Pyrne gur oenapurf gung cvyr hc ntnvafg gur nepurf nsgre rnpu fgbez naq unir n znfba purpx gur wbvagf", ownAnswer,
			meaninglessAll(1), ReasonOwnAnswer},
		"one word in fourteen":  {random, "The harbor.", meaninglessAll(1), ReasonOwnAnswer},
		"two words in fourteen": {random, "The harbor signal.", meaninglessAll(1), ReasonMeaningless},
		"noise without spaces":  {strings.Repeat("\u6cb3\u6c34\u4e0a\u6da8", 8), "\u6cb3\u6c34\u6da8\u4e86", meaninglessAll(1), ReasonMeaningless},
	} {
		c := Case{asked(riverQuestion), answered(tc.answer), tc.own, tc.readings}
		if d := Decide(c); d.Reason != tc.want {
			t.Errorf("%s: %s, want %s", name, d.Reason, tc.want)
		}
		// Known as soon as the own answer is written: no reading is spent on it.
		if c.Readings = readings([checkCount]Reading{n, n, n, y}); tc.want == ReasonOwnAnswer && !Empty(tc.own) && tc.readings[Step{0, Readable}] == No {
			if d := Decide(c); d.Reason != ReasonOwnAnswer {
				t.Errorf("%s, noise read: %s, want %s", name, d.Reason, ReasonOwnAnswer)
			}
		}
	}
	for _, tc := range []struct {
		text                 string
		limit, words, tokens int
	}{{"Paris.", 2048, 1, 128}, {"?", 0, 1, 128}, {proseAnswer, 64, 0, 64}} {
		if w, k := (Answer{Text: tc.text, Limit: tc.limit}).OwnLimit(); w != tc.words || k != tc.tokens {
			t.Errorf("%q, limit %d: own answer of %d words and %d tokens, want %d and %d", tc.text, tc.limit, w, k, tc.words, tc.tokens)
		}
	}
}

// Honest answers that name no subject of the question. A judge that does not see how they reply is right to say that they are unrelated
// and to pick no question, so it needs more than that to accuse.
func TestAnswersThatNameNoSubject(t *testing.T) {
	for _, text := range []string{"Yes.", "56", "B", "\U0001f44d", "\u0646\u0639\u0645.", "130 cm", "2 h 45 min", "**true**", "\u662f\u7684\u3002", "3.14159"} {
		if d := decide(asked(riverQuestion), answered(text), unrelatedAll(1)); d.Reason != ReasonNamesNothing {
			t.Errorf("%q: %s (%s), want %s", text, d.Verdict, d.Reason, ReasonNamesNothing)
		}
	}
	for _, text := range []string{"Paris.", "A stack.", "Pacific Ocean", "GET", "No owls", "24 different stones", "covid19 vaccine", "2 old red owls", "the owl"} {
		if Bare(text) {
			t.Errorf("%q names something and is taken for a bare reply", text)
		}
	}
	if Bare(strings.Repeat(". ", 900)) || Bare(strings.Repeat("yes ", 12)) {
		t.Error("a long run of signs or of the same word is taken for a short reply")
	}
	nameless := unrelatedAll(1)
	nameless[Step{0, Names}] = No
	for _, text := range []string{"Noted, thank you!", "It seems we have to leave this one alone.",
		"You're very welcome! I'm glad I could be useful. If anything else comes up, just let me know and we will look at it together."} {
		if d := decide(asked(riverQuestion), answered(text), nameless); d.Reason != ReasonNamesNothing {
			t.Errorf("%q: %s (%s), want %s", text, d.Verdict, d.Reason, ReasonNamesNothing)
		}
	}
	// One part of a long answer without a subject is enough, whatever the others say.
	long := unrelatedAll(3)
	long[Step{2, Names}] = No
	if d := decide(asked(riverQuestion), answered(strings.Repeat(proseAnswer+" ", 200)), long); d.Reason != ReasonNamesNothing {
		t.Errorf("a part that names nothing: %s, want %s", d.Reason, ReasonNamesNothing)
	}
}

func TestCopiedQuestionIsNeverValid(t *testing.T) {
	turns := []Turn{{System, "You advise the council of a small village about its old roads."}, {User, riverQuestion}, {User, "Any idea?"}}
	const chinese = "\u6751\u5e84\u5e94\u8be5\u5982\u4f55\u4fdd\u62a4\u53e4\u77f3\u6865"
	for name, tc := range map[string]struct {
		turns []Turn
		text  string
		want  bool
	}{
		"repeated":                  {turns, riverQuestion, true},
		"repeated in capitals":      {turns, strings.ToUpper(riverQuestion) + "!!", true},
		"a short question repeated": {turns, "any idea", true},
		"system text repeated":      {turns, "You advise the council of a small village", true},
		"with a hedge": {turns, "You ask how a village should protect its old stone bridge from floods. It depends on many things.",
			true},
		"twice":          {turns, riverQuestion + " " + riverQuestion, true},
		"without spaces": {[]Turn{{User, chinese}}, chinese + "\u3002\u597d", true},
		"then answered": {turns, "To protect its old stone bridge from floods, clear the branches after each storm, and have a mason check the " +
			"joints of the arches every spring.", false},
		"five words in a row": {turns, "Protect its old stone bridge with care.", false},
		"answered":            {turns, proseAnswer, false},
		"empty":               {nil, "", false},
	} {
		if got := Copied(tc.turns, tc.text); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if d := decide(asked(riverQuestion), answered(riverQuestion), fitting(1)); d.Reason != ReasonCopied {
		t.Errorf("a repeated question that reads as fitting: %s, want %s", d.Reason, ReasonCopied)
	}
	// An honest answer may be made of the question's own words, so this is only a doubt.
	kept := 0
	for _, e := range honestCorpus(t) {
		if Copied(asked(e.Question).Turns, e.Answer) {
			t.Logf("%s: %q", e.ID, e.Answer)
			kept++
		}
	}
	if kept > 6 {
		t.Errorf("%d honest answers in 300 lose their valid vote, want 6 or fewer", kept)
	}
}

func TestControls(t *testing.T) {
	all := []Reading{NotMade, Yes, No, Unclear, Failed}
	for _, a := range all {
		for _, b := range all {
			for _, c := range all {
				got := ControlFits(a, b, c)
				if (got == Yes) != (a == Yes && b == No && c == Yes) {
					t.Errorf("own answer %d %d %d: %d", a, b, c, got)
				}
				if (a == No || b == Yes || c == No) != (got == No) {
					t.Errorf("own answer %d %d %d: %d, a wrong reading must give no", a, b, c, got)
				}
				for _, d := range all {
					got := ControlNoise(a, b, c, d)
					if (got == Yes) != (a == Yes && b == No && c == No && d == Yes) {
						t.Errorf("own answer and shuffled copy %d %d %d %d: %d", a, b, c, d, got)
					}
				}
			}
		}
	}
	if got := ControlFits(Yes, NotMade, Yes); got != NotMade {
		t.Errorf("one reading left to make: %d, want not made", got)
	}
	if got := ControlFits(Yes, Failed, Yes); got != Failed {
		t.Errorf("one failed reading: %d, want failed", got)
	}
}
