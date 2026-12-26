package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// A question whose reader asks for a web search. The miner searches, so the gateway does three things: it says in the sealed
// prompt that it can read an envelope, it reads the envelope that comes back, and it tells the reader what was searched. A
// search that is off or not possible leaves the question as it is, and dendra.search says why.
//
// Everything in an envelope is written by a stranger. Its words reach the reader through package websearch and plainMarks
// only, and none of them reaches the journal, an error or a file.

const (
	searchParam = "web_search_options"

	// What the longest path adds to a question, in tokens: every round writes a call, and reads that call and its results.
	searchInTok  = websearch.MaxRounds * (websearch.MaxMessageBytes/4 + websearch.MaxCallTokens)
	searchOutTok = websearch.MaxRounds * websearch.MaxCallTokens

	visitorWebSearches = 10    // a day for one free visitor, then the open sources only
	webSearchKeys      = "ws:" // before the keys of their count in the quota file
)

// The states of dendra.search that are not the miner's.
const (
	searchRefused     = "refused"     // the gateway did not ask for a search
	searchUnsupported = "unsupported" // the miner answered without an envelope: it knows no search
	searchUnreadable  = "unreadable"  // the envelope does not open
)

// Why the gateway did not ask for a search.
const (
	searchSwitchedOff = "switched_off"
	searchNotHere     = "not_available" // this way of serving has no search
	searchPrice       = "price"         // no free model can pay the longest path
	searchAllowance   = "allowance"     // the day's money or the visitor's tokens do not reach the longest path
	searchManyAnswers = "several_answers"
	searchModelClosed = "model_not_open" // the host opens the search on other models only
)

// Why a search that could use the web engines used the open sources only.
const (
	limitedByDay     = "daily_limit"
	limitedByFile    = "engines_closed"
	limitedByCounter = "not_counted" // the count of the day cannot be saved
)

const (
	unaskedNotice    = "This answer has the form of a search nobody asked for. It is shown as the text it came as."
	unreadableAnswer = "[Dendra] the miner sent its answer in a form that cannot be read (please retry)."
)

// searchAsk is the search of one question. nil is a question that asks for none. The engine writes in it before the live words
// begin, then once the job is over, and never while they are read.
type searchAsk struct {
	keys    []string               // of the visitor, in the count of the day
	refuses func(text string) bool // the content check of the titles and the queries

	offer   seal.Offer // what the prompt offers: OfferText until begin, and again after refuse
	refused string
	limited string
	day     string // of the place taken in the count, "" for none

	opened     bool // the first miner of the committee, the only one that searches, was handed the question
	miner      string
	envelope   *websearch.Envelope
	unreadable bool
}

// readSearch is the search that a request asks for, or nil.
func (g *gateway) readSearch(options json.RawMessage, bucket, credential string) *searchAsk {
	if options == nil || jsonNull(options) {
		return nil
	}
	ask := &searchAsk{offer: seal.OfferText, refuses: g.filter.inBlocklist, keys: []string{webSearchKeys + "ip:" + bucket, webSearchKeys + credential}}
	if g.share == nil {
		ask.refused = searchSwitchedOff
	} else if _, ok := g.jobs.(*networkJobs); !ok || !g.cfg.freeBudget || g.cfg.workloadGate {
		ask.refused = searchNotHere
	}
	return ask
}

// searchOptions reads the field. The names in it come back: no option changes the search today, and the reader is told.
func searchOptions(raw json.RawMessage) (names []string, ok bool) {
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || options == nil {
		return nil, false
	}
	for name := range options {
		names = append(names, name)
	}
	return names, true
}

// with is the gateway for the one question that has this search.
func (a *searchAsk) with(g *gateway) *gateway {
	if a == nil {
		return g
	}
	copyGateway := *g
	copyGateway.asking = a
	if jobs, ok := g.jobs.(*networkJobs); ok {
		copyJobs := *jobs
		copyJobs.asking = a
		copyGateway.jobs = &copyJobs
	}
	return &copyGateway
}

func (a *searchAsk) wanted() bool { return a != nil && a.refused == "" }

// offered says that the prompt offers to read an envelope.
func (a *searchAsk) offered() bool { return a != nil && a.offer.Envelope() }

func (a *searchAsk) offerNow() seal.Offer {
	if a == nil {
		return seal.OfferText
	}
	return a.offer
}

// begin chooses the offer. One that opens the web engines takes a place in the visitor's day first.
func (a *searchAsk) begin(g *gateway) {
	a.offer = g.share.offer()
	switch {
	case a.offer != seal.OfferSearchAny:
		if g.share.mode == webSearchAny {
			a.limited = limitedByFile
		}
	default:
		day, taken := g.quota.takeSearch(a.keys, visitorWebSearches)
		if a.day = day; !taken {
			a.offer, a.limited = seal.OfferSearch, limitedByDay
			if day != "" {
				a.day, a.limited = "", limitedByCounter
			}
		}
	}
}

// refuse leaves the question without its search.
func (a *searchAsk) refuse(g *gateway, reason string) {
	a.giveBack(g)
	a.offer, a.refused, a.limited = seal.OfferText, reason, ""
}

func (a *searchAsk) giveBack(g *gateway) {
	if a.day != "" {
		g.quota.giveSearchBack(a.keys, a.day)
		a.day = ""
	}
}

// searched says whether a search may have been made, and whether a web engine may have been asked for it. A miner that said
// nothing, or nothing that can be read, may have done both. A round can want the web engines and ask none, when they rest
// or when the machine has used its pace: only its list tells.
func (a *searchAsk) searched() (any, web bool) {
	if a.envelope == nil {
		silent := a.unreadable || a.opened && a.miner == ""
		return silent, silent
	}
	for _, round := range a.envelope.Rounds {
		web = web || len(round.Asked) > 0
	}
	return len(a.envelope.Rounds) > 0, web
}

// end gives the place of the day back when no web engine can have been asked.
func (a *searchAsk) end(g *gateway) {
	if _, web := a.searched(); !web {
		a.giveBack(g)
	}
}

// read takes the answer of a prompt that offered a search, and gives its text. An envelope that does not open is an answer
// too, or its miner would not be paid; the text says so and holds none of it.
func (a *searchAsk) read(miner, text string, form seal.Form) string {
	a.miner, a.envelope, a.unreadable = miner, nil, false
	if form != seal.FormEnvelope && !websearch.IsEnvelope([]byte(text)) {
		return text
	}
	envelope, err := websearch.ReadEnvelope([]byte(text))
	if form != seal.FormEnvelope || err != nil {
		a.unreadable = true
		return unreadableAnswer
	}
	a.envelope = &envelope
	return envelope.Answer
}

// countSearch adds one answered job to what is known of the miners. says is the word the miner left beside its answer.
func (n *networkJobs) countSearch(sub *submission, miner string, says bool) {
	if n.share == nil {
		return
	}
	proof := noProof
	if ask := n.asking; sub.offer.Envelope() && ask.miner == miner {
		switch {
		case ask.unreadable:
			proof = badProof
		case ask.envelope != nil:
			proof, says = goodProof, ask.envelope.Status != websearch.StatusOff
			if sub.offer == seal.OfferSearchAny {
				n.share.asked(ask.envelope.Rounds)
			}
		case says:
			proof = badProof
		}
	}
	n.share.answered(miner, says, proof, sub.servedModel)
}

// searchMeta is dendra.search, the last block of a question that asked for a search. The page reads it.
type searchMeta struct {
	Status        string         `json:"status"`
	Reason        string         `json:"reason,omitempty"`
	Offered       string         `json:"offered,omitempty"`
	Limited       string         `json:"limited,omitempty"`
	Web           string         `json:"web"`
	Queries       []searchQuery  `json:"queries"`
	Sources       []searchSource `json:"sources"`
	LeftOut       int            `json:"left_out,omitempty"` // sources that are not shown
	Miner         string         `json:"miner,omitempty"`
	RecoveryWords bool           `json:"recovery_words,omitempty"` // the answer asks for the words of a wallet
}

type searchQuery struct {
	Query   string        `json:"query"`
	Hidden  bool          `json:"hidden,omitempty"` // the content check refuses its words
	Kind    string        `json:"kind,omitempty"`
	Lang    string        `json:"lang,omitempty"`
	At      string        `json:"at"`
	Outcome string        `json:"outcome"`
	Web     string        `json:"web"`
	Asked   []searchAsked `json:"asked"`
}

type searchAsked struct {
	Engine string `json:"engine"`
	State  string `json:"state"`
}

type searchSource struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	Domain     string `json:"domain"`
	Registered string `json:"registered,omitempty"` // the part of the domain that someone owns
	Address    string `json:"address,omitempty"`    // only when it may be opened or copied
	Link       bool   `json:"link"`                 // a source of the known list: it may be opened
	Copy       bool   `json:"copy"`
	Site       string `json:"site,omitempty"` // its name in that list
	Via        string `json:"via,omitempty"`
}

// inBlocklist is the content check without its classifier, which takes seconds and would be asked for each source.
func (f *contentFilter) inBlocklist(text string) bool {
	if f == nil {
		return false
	}
	for _, p := range f.cfg.patterns {
		if p.matches(text) {
			return true
		}
	}
	return false
}

func engineName(name string) string {
	for _, known := range webEngines {
		if name == known {
			return name
		}
	}
	return unknownEngineName
}

// meta is what the reader is told. answer is what the reader is shown.
func (a *searchAsk) meta(g *gateway, answer string) *searchMeta {
	if a == nil {
		return nil
	}
	m := &searchMeta{Status: searchUnsupported, Offered: offerNames[a.offer], Limited: a.limited, Queries: []searchQuery{}, Sources: []searchSource{}}
	if g.cfg.exposeMeta && a.offered() {
		m.Miner = a.miner
	}
	m.RecoveryWords = a.offered() && websearch.AsksForRecoveryWords(answer)
	switch {
	case a.refused != "":
		m.Status, m.Reason = searchRefused, a.refused
	case a.unreadable:
		m.Status = searchUnreadable
	case a.envelope != nil:
		m.Status, m.Reason = string(a.envelope.Status), string(a.envelope.Reason)
		for _, round := range a.envelope.Rounds {
			m.Web = betterWeb(m.Web, string(round.Web))
			m.Queries = append(m.Queries, a.query(round))
			for _, result := range round.Results {
				if source, ok := a.source(result); ok {
					m.Sources = append(m.Sources, source)
				} else {
					m.LeftOut++
				}
			}
		}
	}
	return m
}

// betterWeb is what the web engines gave over two rounds: something found in one is something found.
func betterWeb(a, b string) string {
	for _, state := range []websearch.WebState{websearch.WebFound, websearch.WebNothingFound, websearch.WebFailed} {
		if a == string(state) || b == string(state) {
			return string(state)
		}
	}
	return ""
}

func (a *searchAsk) query(round websearch.Round) searchQuery {
	q := searchQuery{Kind: string(round.Kind), Lang: round.Lang, At: round.At.UTC().Format(time.RFC3339), Outcome: string(round.Outcome),
		Web: string(round.Web), Asked: []searchAsked{}}
	words, err := websearch.Query(round.Query, a.refuses)
	q.Query, q.Hidden = words, err != nil
	for _, asked := range round.Asked {
		q.Asked = append(q.Asked, searchAsked{Engine: engineName(asked.Engine), State: string(asked.State)})
	}
	return q
}

// searchSource is a source as the reader may see it. A page of the open web has its whole address only where the reader can
// tell whose it is: https, no port, and a domain that someone registered. Anyone can point a name at a machine of the
// reader's own network, so such an address is for copying and never a link.
func (a *searchAsk) source(result websearch.Result) (searchSource, bool) {
	clean, ok := websearch.CleanResult(result, a.refuses)
	if !ok {
		return searchSource{}, false
	}
	s := searchSource{Number: clean.Number, Title: plainMarks(clean.Title, true), Domain: websearch.SourceDomain(clean.Address), Site: websearch.KnownSource(clean.Address)}
	if clean.Via != "" {
		s.Via = engineName(clean.Via)
	}
	rest, secure := strings.CutPrefix(clean.Address, "https://"+s.Domain)
	owned, err := publicsuffix.EffectiveTLDPlusOne(s.Domain)
	if err == nil && secure && !strings.HasPrefix(rest, ":") {
		s.Registered, s.Address, s.Link, s.Copy = owned, clean.Address, s.Site != "", true
	}
	return s, true
}

// searchFits says that the shortest question with a search fits the cap of one question on this model.
func (g *gateway) searchFits(listed bool, info modelInfo) bool {
	fee, ok := questionFee(1+searchInTok, g.cfg.outAllow+searchOutTok, info)
	if !listed { // the gateway's own name, at its own price
		fee, ok = g.legacyFreeFee(1+searchInTok, g.cfg.outAllow+searchOutTok)
	}
	return ok && fee > 0 && fee <= g.cfg.freeMaxFee
}

// webSearchDir is where the counts of searchShare are kept, "" when there is no home.
func (c *chainClient) webSearchDir() string {
	dir := c.declarationDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(dir), webSearchFolder)
}
