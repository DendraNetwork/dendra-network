package websearch

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// EnvelopeLine is the first line of an envelope, before one JSON object. It names the fields that follow: another field,
// another order or another value is another line and another offer (package seal), never a change here.
const EnvelopeLine = "dendra/answer/v2"

// ErrEnvelope is all a reader is told. The bytes come from a stranger and may hold the reader's question.
var ErrEnvelope = errors.New("the envelope of the answer is not well formed")

// Status says what became of the search the requester allowed.
type Status string

const (
	StatusSearched     Status = "searched"      // the last round found results, and the model read them
	StatusNothingFound Status = "nothing_found" // a source answered, and had nothing
	StatusNotNeeded    Status = "not_needed"    // the model answered without a search
	StatusFailed       Status = "failed"        // a search was wanted and none was done: Reason says why
	StatusOff          Status = "off"           // this miner does not search
)

// Reason comes with StatusFailed only.
type Reason string

const (
	ReasonUnavailable Reason = "unavailable"
	ReasonTimeout     Reason = "timeout"
	ReasonRefused     Reason = "refused"
	ReasonFiltered    Reason = "filtered"
	ReasonTooLong     Reason = "too_long"
	ReasonEngine      Reason = "engine"
	ReasonPace        Reason = "pace"
	ReasonBusy        Reason = "busy"
	ReasonResting     Reason = "resting" // every source that could answer waits after a refusal
)

// Outcome is how one round ended.
type Outcome string

const (
	OutcomeFound        Outcome = "found"
	OutcomeNothingFound Outcome = "nothing_found"
	OutcomeFailed       Outcome = "failed"
)

// WebState is what the web engines did in one round, apart from the open sources. A round can find something while they failed:
// Outcome alone would then pass for a full search.
type WebState string

const (
	WebNotAsked     WebState = "" // not wanted, not allowed or not needed
	WebFound        WebState = "found"
	WebNothingFound WebState = "nothing_found"
	WebFailed       WebState = "failed"
)

// Road is how a miner reached a page.
type Road string

const (
	RoadDirect  Road = "direct"
	RoadDisk    Road = "disk"    // a copy the miner keeps
	RoadMachine Road = "machine" // another machine read it for him
)

func (w WebState) valid() bool {
	return slices.Contains([]WebState{WebNotAsked, WebFound, WebNothingFound, WebFailed}, w)
}

// Kind is what the model asked to look for. KindAny is a call that did not say.
type Kind string

const (
	KindAny     Kind = ""
	KindFacts   Kind = "facts"
	KindNews    Kind = "news"
	KindWeather Kind = "weather"
	KindCode    Kind = "code"
)

func (k Kind) Valid() bool {
	return slices.Contains([]Kind{KindAny, KindFacts, KindNews, KindWeather, KindCode}, k)
}

// ValidLang accepts "", a call that named no language, and a code of two or three small letters: it becomes part of the
// name of a site.
func ValidLang(lang string) bool {
	if lang == "" {
		return true
	}
	return (len(lang) == 2 || len(lang) == 3) && strings.Trim(lang, "abcdefghijklmnopqrstuvwxyz") == ""
}

func (r Reason) valid() bool {
	return slices.Contains([]Reason{ReasonUnavailable, ReasonTimeout, ReasonRefused, ReasonFiltered, ReasonTooLong, ReasonEngine, ReasonPace, ReasonBusy, ReasonResting}, r)
}

// Round is one search that left the miner.
type Round struct {
	Query   string // what Query returned
	Kind    Kind
	Lang    string
	At      time.Time // when the search was done, to the second
	Outcome Outcome
	Web     WebState
	Asked   []Asked  // the web engines asked, in order: none under WebFailed when all of them rest
	Results []Result // what CleanResults returned
}

// Asked is a web engine that a round asked, under the name Via has, and what it did: found, nothing_found or failed.
type Asked struct {
	Engine string
	State  WebState
}

// Page is a page that a miner opened and read. The hashes are SHA-256, in small hexadecimal figures: of the bytes that came,
// and of the text they gave once cleaned.
type Page struct {
	Address  string
	At       time.Time // when it was read, to the second
	Road     Road
	Received string
	Cleaned  string
	Passages []string // what the model was given of it
}

// Envelope is a sealed answer with the searches behind it. Nothing writes a page yet: the place is held so that opening
// pages later changes neither the first line nor the offers.
type Envelope struct {
	Answer string
	Status Status
	Reason Reason
	Rounds []Round
	Pages  []Page
}

// StatusOf is the status that agrees with the rounds of a search. It is not for an answer without a round.
func StatusOf(rounds []Round) Status {
	status := StatusFailed
	for _, r := range rounds {
		switch r.Outcome {
		case OutcomeFound:
			return StatusSearched
		case OutcomeNothingFound:
			status = StatusNothingFound
		}
	}
	return status
}

// WebOf is the Web that agrees with the engines a round asked. None was asked although the round wanted one, because they all
// rest or the pace is used up: that is a failure too. It is not for a round that wanted none.
func WebOf(asked []Asked) WebState {
	state := WebFailed
	for _, a := range asked {
		switch a.State {
		case WebFound:
			return WebFound
		case WebNothingFound:
			state = WebNothingFound
		}
	}
	return state
}

// check holds an envelope to its form. It does not run the filters again, because they may change after an answer was
// written: whoever shows a query or a result passes it through Query or CleanResult first.
func (e Envelope) check() bool {
	if len(e.Pages) > MaxPages || e.Status == StatusOff && len(e.Pages) > 0 {
		return false
	}
	for _, p := range e.Pages {
		if !p.check() {
			return false
		}
	}
	if !utf8.ValidString(e.Answer) || len(e.Rounds) > MaxRounds || (e.Status == StatusFailed) != (e.Reason != "") || e.Reason != "" && !e.Reason.valid() {
		return false
	}
	switch e.Status {
	case StatusOff, StatusNotNeeded:
		return len(e.Rounds) == 0
	case StatusSearched, StatusNothingFound, StatusFailed:
		// A search can fail before anything left: a refused query makes no round.
		if len(e.Rounds) == 0 && e.Status != StatusFailed || StatusOf(e.Rounds) != e.Status {
			return false
		}
	default:
		return false
	}
	for i, r := range e.Rounds {
		// The second search is there for a first one that brought nothing.
		if !r.check() || r.Outcome == OutcomeFound && i != len(e.Rounds)-1 {
			return false
		}
	}
	return true
}

func (r Round) check() bool {
	if r.Query == "" || !oneCleanLine(r.Query) || utf8.RuneCountInString(r.Query) > MaxQueryRunes || !r.Kind.Valid() || !ValidLang(r.Lang) || !r.Web.valid() {
		return false
	}
	if !validTime(r.At) || !r.checkAsked() {
		return false
	}
	if len(r.Results) > MaxResults || (r.Outcome == OutcomeFound) != (len(r.Results) > 0) {
		return false
	}
	for i, result := range r.Results {
		// A result of a web engine is one it found.
		if result.Number != i+1 || !result.check() || result.Via != "" && !slices.Contains(r.Asked, Asked{result.Via, WebFound}) {
			return false
		}
	}
	return r.Outcome == OutcomeFound || r.Outcome == OutcomeNothingFound || r.Outcome == OutcomeFailed
}

// checkAsked holds the engines asked to their form, and Web to what they did.
func (r Round) checkAsked() bool {
	for i, a := range r.Asked {
		same := func(b Asked) bool { return a.Engine == b.Engine }
		if a.Engine == "" || !validVia(a.Engine) || a.State == WebNotAsked || !a.State.valid() || slices.ContainsFunc(r.Asked[:i], same) {
			return false
		}
	}
	if r.Web == WebNotAsked {
		return len(r.Asked) == 0
	}
	return len(r.Asked) <= MaxAsked && r.Web == WebOf(r.Asked)
}

func (p Page) check() bool {
	if !canonical(p.Address) || !validTime(p.At) || !validHash(p.Received) || !validHash(p.Cleaned) || len(p.Passages) > MaxPassages {
		return false
	}
	for _, passage := range p.Passages {
		if passage == "" || !cleanLines(passage) || len(passage) > MaxPassageBytes {
			return false
		}
	}
	return p.Road == RoadDirect || p.Road == RoadDisk || p.Road == RoadMachine
}

func validTime(at time.Time) bool {
	year := at.UTC().Year()
	return !at.IsZero() && year >= 1 && year <= 9999
}

func validHash(s string) bool { return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == "" }

// canonical says that an address is in the writing of WebAddress.
func canonical(address string) bool {
	clean, ok := WebAddress(address)
	return ok && clean == address
}

// cleanLines says that a text is empty, or made of clean lines without an empty one.
func cleanLines(s string) bool {
	for line := range strings.SplitSeq(s, "\n") {
		if !oneCleanLine(line) || line == "" && s != "" {
			return false
		}
	}
	return true
}

func (r Result) check() bool {
	if !canonical(r.Address) || !validVia(r.Via) || !cleanLines(r.Text) {
		return false
	}
	size := len("| [1] \n") + len(SourceDomain(r.Address))
	if r.Title != "" {
		size += len("| \n") + len(r.Title)
	}
	for line := range strings.SplitSeq(r.Text, "\n") {
		size += len("| \n") + len(line)
	}
	return r.Title+r.Text != "" && oneCleanLine(r.Title) && len(r.Title) <= MaxTitleBytes && size <= MaxResultBytes
}

func oneCleanLine(s string) bool {
	return utf8.ValidString(s) && s == strings.TrimSpace(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || r == 0x2028 || r == 0x2029
	})
}

const timeForm = "2006-01-02T15:04:05Z"

// WriteEnvelope returns the bytes the miner seals under seal.EnvelopeAAD and hashes for the chain. An envelope that
// ReadEnvelope would refuse is refused here.
func WriteEnvelope(e Envelope) ([]byte, error) {
	if !e.check() {
		return nil, ErrEnvelope
	}
	b := append(make([]byte, 0, len(e.Answer)+256), EnvelopeLine+"\n"+`{"answer":`...)
	b = appendText(b, e.Answer)
	b = appendText(append(b, `,"status":`...), string(e.Status))
	if e.Reason != "" {
		b = appendText(append(b, `,"reason":`...), string(e.Reason))
	}
	b = append(b, `,"rounds":[`...)
	for i, r := range e.Rounds {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendText(append(b, `{"query":`...), r.Query)
		b = appendText(append(b, `,"kind":`...), string(r.Kind))
		b = appendText(append(b, `,"lang":`...), r.Lang)
		b = appendText(append(b, `,"at":`...), r.At.UTC().Format(timeForm))
		b = appendText(append(b, `,"outcome":`...), string(r.Outcome))
		b = appendText(append(b, `,"web":`...), string(r.Web))
		for j, a := range r.Asked {
			if j == 0 {
				b = append(b, `,"asked":[`...)
			} else {
				b = append(b, ',')
			}
			b = appendText(append(b, `{"engine":`...), a.Engine)
			b = append(appendText(append(b, `,"state":`...), string(a.State)), '}')
			if j == len(r.Asked)-1 {
				b = append(b, ']')
			}
		}
		b = append(b, `,"results":[`...)
		for j, result := range r.Results {
			if j > 0 {
				b = append(b, ',')
			}
			b = strconv.AppendInt(append(b, `{"number":`...), int64(result.Number), 10)
			b = appendText(append(b, `,"title":`...), result.Title)
			b = appendText(append(b, `,"address":`...), result.Address)
			b = appendText(append(b, `,"text":`...), result.Text)
			b = appendText(append(b, `,"via":`...), result.Via)
			b = append(b, '}')
		}
		b = append(b, "]}"...)
	}
	b = append(b, ']')
	for i, p := range e.Pages {
		if i == 0 {
			b = append(b, `,"pages":[`...)
		} else {
			b = append(b, ',')
		}
		b = appendText(append(b, `{"address":`...), p.Address)
		b = appendText(append(b, `,"at":`...), p.At.UTC().Format(timeForm))
		b = appendText(append(b, `,"road":`...), string(p.Road))
		b = appendText(append(b, `,"received":`...), p.Received)
		b = appendText(append(b, `,"cleaned":`...), p.Cleaned)
		b = append(appendList(append(b, `,"passages":`...), p.Passages), '}')
		if i == len(e.Pages)-1 {
			b = append(b, ']')
		}
	}
	return append(b, '}'), nil
}

func appendList(b []byte, list []string) []byte {
	b = append(b, '[')
	for i, s := range list {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendText(b, s)
	}
	return append(b, ']')
}

// appendText writes a JSON string in the one form an envelope has, which must not depend on the version of Go: only the
// quote, the backslash and the control characters are escaped.
func appendText(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for _, c := range []byte(s) {
		switch {
		case c == '"' || c == '\\':
			b = append(b, '\\', c)
		case c < 0x20:
			b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
		default:
			b = append(b, c)
		}
	}
	return append(b, '"')
}

// ReadEnvelope reads what WriteEnvelope wrote and nothing else. The envelope is written again and compared, so an unknown
// field, another order, a key written twice or a space is refused, and one envelope has one hash. The caller asks for it
// only when seal said FormEnvelope: a text that looks like an envelope is a text.
func ReadEnvelope(data []byte) (Envelope, error) {
	body, ok := strings.CutPrefix(string(data), EnvelopeLine+"\n")
	if !ok {
		return Envelope{}, ErrEnvelope
	}
	// Arrays, not slices: what a stranger adds past their end is skipped and costs nothing.
	var in struct {
		Answer string
		Status Status
		Reason Reason
		Rounds [MaxRounds]struct {
			Query, Lang, At string
			Kind            Kind
			Outcome         Outcome
			Web             WebState
			Asked           [MaxAsked]Asked
			Results         [MaxResults]Result
		}
		Pages [MaxPages]struct {
			Address, At, Received, Cleaned string
			Road                           Road
			Passages                       [MaxPassages]string
		}
	}
	if json.Unmarshal([]byte(body), &in) != nil {
		return Envelope{}, ErrEnvelope
	}
	e := Envelope{Answer: in.Answer, Status: in.Status, Reason: in.Reason}
	for _, r := range in.Rounds {
		if r.Query == "" {
			break
		}
		at, err := time.Parse(timeForm, r.At)
		if err != nil {
			return Envelope{}, ErrEnvelope
		}
		var results []Result
		for _, result := range r.Results {
			if result.Number != 0 {
				results = append(results, result)
			}
		}
		var asked []Asked
		for _, a := range r.Asked {
			if a.Engine != "" {
				asked = append(asked, a)
			}
		}
		e.Rounds = append(e.Rounds, Round{Query: r.Query, Kind: r.Kind, Lang: r.Lang, At: at, Outcome: r.Outcome, Web: r.Web, Asked: asked, Results: results})
	}
	for _, p := range in.Pages {
		if p.Address == "" {
			break
		}
		at, err := time.Parse(timeForm, p.At)
		if err != nil {
			return Envelope{}, ErrEnvelope
		}
		e.Pages = append(e.Pages, Page{Address: p.Address, At: at, Road: p.Road, Received: p.Received, Cleaned: p.Cleaned, Passages: written(p.Passages[:])})
	}
	if again, err := WriteEnvelope(e); err != nil || string(again) != string(data) {
		return Envelope{}, ErrEnvelope
	}
	return e, nil
}

// written returns the texts of a list up to the first empty one, which no envelope holds.
func written(list []string) (out []string) {
	for _, s := range list {
		if s == "" {
			break
		}
		out = append(out, s)
	}
	return out
}

// IsEnvelope says that an opened answer has the first line of an envelope. The juror and the reveal worker, who may not
// hold the offer, use it with the form that opened.
func IsEnvelope(data []byte) bool { return strings.HasPrefix(string(data), EnvelopeLine+"\n") }

// PlainAnswer is a text answer that no reader takes for an envelope: one that starts with the first line of an envelope
// gets a space before it. Any other text stays as it is, byte for byte.
func PlainAnswer(text string) string {
	if strings.HasPrefix(text, EnvelopeLine) {
		return " " + text
	}
	return text
}
