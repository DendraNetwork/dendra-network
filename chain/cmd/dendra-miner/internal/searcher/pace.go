package searcher

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The pace of the whole machine. The figure of each engine comes from the network file, with the request.
const (
	searchesAnHour = 60 // all kinds together

	webAnHour    = 10
	webADay      = 40
	webAnAccount = 10 // a day, for one account other than the site's
	webGap       = 10 * time.Second
	webGapMax    = time.Hour
	siteHour     = 18 // UTC: until then, half of the web searches of the day is kept for the site

	topFigure     = 40 // a larger figure of the network file counts as this one
	addressFigure = 3  // one internet address may send this many times the figure of one machine
	fewMachines   = 3  // behind one address: above it, an engine's refusal is not tested again with a query of our own

	clockSlack = time.Hour // a record written further ahead of the clock than this cannot be trusted
)

// No machine ran this program before that day. A clock that says so is wrong, as after a start with a flat battery.
var firstDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// clockError is what a clock says that cannot be right. Nothing is counted then, and nothing leaves.
type clockError struct{ says time.Time }

func (e clockError) Error() string {
	return fmt.Sprintf("the clock of this machine says %s and must be later than %s: set it to the right time (on Linux, sudo timedatectl set-ntp true). The search starts by itself after that",
		e.says.Format(time.RFC3339), firstDay.Format(time.DateOnly))
}

// webEngines are the engines this kit can ask. A later network file can name others: they stay closed here, and leave nothing
// in the record.
var webEngines = []string{"brave", "bing", "duckduckgo"}

// WebEngines gives their names.
func WebEngines() []string { return slices.Clone(webEngines) }

// OpenSources gives the names of the open sources.
func OpenSources() []string {
	var names []string
	for _, s := range openSources {
		names = append(names, s.name)
	}
	return names
}

// source is an open source: the time between two requests, and how many it takes in a minute. Each is asked one request at a
// time by the whole machine.
type source struct {
	name    string
	gap     time.Duration
	aMinute int
}

// The names of the open sources, in sources_off, in the receipts and in the status.
var (
	wikipedia    = source{"wikipedia", 250 * time.Millisecond, 100} // under 5 a second, 200 a minute with an honest name
	globalVoices = source{"globalvoices", time.Second, 10}
	metNorway    = source{"metno", 250 * time.Millisecond, 60}
	github       = source{"github", time.Second, 10} // its own limit
	hackerNews   = source{"hackernews", 250 * time.Millisecond, 60}

	openSources = []source{wikipedia, globalVoices, metNorway, github, hackerNews}
)

// engineRecord is what is kept of one web engine. Its figure has two parts: the whole part is a count of the day, and the rest
// is a slow meter that takes a request each time it is full.
type engineRecord struct {
	Asked  int // today
	Whole  int // of them, out of the whole part of the figure
	Level  float64
	Filled int64 // when Level was last read
	Last   int64

	Rest int64
	Why  string // restRefused, restFailed or restBroken
	Step int    // how many refusals in a row, as steps of longer rests

	Silent, Odd, Unread, Empty int  // in a row
	Test                       bool // the next request is a harmless query of our own
}

const (
	restRefused = "refused"
	restFailed  = "failed"
	restBroken  = "broken"
)

// pace counts what leaves the machine and says when it must wait. Every count is on disk before the request leaves.
type pace struct {
	path     string
	receipts receipts
	cards    int
	machines int // behind the internet address, as the miner said; 0 if he did not
	pod      bool
	now      func() time.Time
	random   func() float64

	mu     sync.Mutex
	r      *record    // nil until the clock can be right
	at     time.Time  // the time of the last tick
	clock  time.Time  // and what the clock said then
	asking sync.Mutex // held during one web search

	// The queries of the day that an engine refused, and their questions, as refusedWords and refusedJob write them: no engine has
	// them again. They hold words, so they are in memory only, and a restart forgets them. The rests of the engines stay.
	refused map[string]bool
}

func openPace(path string, receipts receipts, o Options, now func() time.Time, random func() float64) (*pace, error) {
	p := &pace{path: path, receipts: receipts, cards: o.Cards, machines: o.Machines, pod: o.Pod, now: now, random: random}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.tick(); errors.As(err, new(clockError)) {
		return p, nil // the record is read once the clock is right, and the status says so until then
	} else if err != nil {
		return nil, err
	}
	return p, p.save()
}

func (r *record) newDay() {
	r.Web.Today, r.Web.Requests = 0, 0
	r.Accounts, r.TagKey = map[string]accountRecord{}, make([]byte, 32)
	_, _ = rand.Read(r.TagKey) // it never fails: the program would stop
	for _, e := range r.Engines {
		e.Asked, e.Whole = 0, 0
	}
}

// tick is the time to count with. The clock may go back a little: the time then passes at half its speed until the clock has
// caught up. When it went back further, what was counted cannot be placed any more, and the record is given up like one that
// cannot be read.
func (p *pace) tick() (time.Time, error) {
	clock := p.now()
	now := clock.Round(0).UTC() // as the machine shows it: what Go keeps beside it does not see a clock go back
	if now.Before(firstDay) {
		return now, clockError{now}
	}
	if p.r == nil {
		r, err := openRecord(p.path, now)
		if err != nil {
			return now, err
		}
		p.r, p.at, p.clock = r, time.Unix(r.At, 0).UTC(), clock
	}
	if p.at.Sub(now) > clockSlack {
		r, err := setAside(p.path, now, append(p.r.Lost, p.at.Unix()))
		if err != nil {
			return now, err
		}
		p.r = r
	} else if slow := p.at.Add(max(0, clock.Sub(p.clock)) / 2); now.Before(slow) {
		now = slow
	}
	p.at, p.clock = now, clock
	if d := day(now); d > p.r.Day {
		p.r.Day = d
		p.r.newDay()
		p.refused = nil
	}
	hourAgo := now.Add(-time.Hour).Unix()
	past := func(t int64) bool { return t <= hourAgo }
	p.r.Searches = slices.DeleteFunc(p.r.Searches, past)
	p.r.Web.Hour = slices.DeleteFunc(p.r.Web.Hour, past)
	p.r.At = now.Unix()
	return now, nil
}

func (p *pace) save() error { return writeRecord(p.path, p.r) }

// search counts one search of any kind, or says why it must not be done.
func (p *pace) search() websearch.Reason {
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil {
		return websearch.ReasonUnavailable
	}
	if len(p.r.Searches) >= searchesAnHour {
		return websearch.ReasonPace
	}
	p.r.Searches = append(p.r.Searches, now.Unix())
	if p.save() != nil {
		return websearch.ReasonUnavailable
	}
	return ""
}

// ask counts one request to an open source and writes its receipt. It returns how long to wait first, when the last one is
// too recent: nothing is counted then.
func (p *pace) ask(s source, job string) (wait time.Duration, why websearch.Reason) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil {
		return 0, websearch.ReasonUnavailable
	}
	r := p.r.Sources[s.name]
	if r == nil {
		r = &sourceRecord{}
		p.r.Sources[s.name] = r
	}
	if now.Unix() < r.Rest {
		return 0, websearch.ReasonResting
	}
	ms := now.UnixMilli()
	r.RecentMS = slices.DeleteFunc(r.RecentMS, func(t int64) bool { return t <= ms-60_000 })
	if n := len(r.RecentMS); n >= s.aMinute {
		return 0, websearch.ReasonPace
	} else if n > 0 {
		if wait := r.RecentMS[n-1] + s.gap.Milliseconds() - ms; wait > 0 {
			return time.Duration(wait) * time.Millisecond, ""
		}
	}
	r.RecentMS = append(r.RecentMS, ms)
	if p.save() != nil || p.receipts.add(now, s.name, job) != nil {
		return 0, websearch.ReasonUnavailable
	}
	return 0, ""
}

// rest keeps an open source from being asked for a time, after it refused.
func (p *pace) rest(s source, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil {
		return
	}
	if r := p.r.Sources[s.name]; r != nil {
		r.Rest = max(r.Rest, now.Add(d).Unix())
	}
	_ = p.save() // the rest holds in memory, and the next request is refused if the disk still is
}

// Engine is a web engine that the network file opens, and how many requests a day it allows one machine.
type Engine struct {
	Name   string `json:"name"`
	Figure int    `json:"figure"`
}

// behind is how many machines share the internet address: the miner's own number, or an estimate from the miners that the
// chain pays to the same account. 0 is not known, and then no engine is asked.
func (p *pace) behind(payeeMiners int) int {
	if p.machines > 0 || payeeMiners <= 0 {
		return p.machines
	}
	return (payeeMiners + p.cards - 1) / p.cards
}

// figure is how many requests a day this machine may send to an engine.
func (p *pace) figure(f, machines int) float64 {
	if f <= 0 || machines <= 0 {
		return 0
	}
	f = min(f, topFigure)
	share := min(float64(f), addressFigure*float64(f)/float64(machines))
	if p.pod { // the address belongs to a provider, and others rent machines behind it
		share /= 2
	}
	return share
}

// left is how many requests an engine can take now. It fills the slow meter first.
func (p *pace) left(name string, figure float64, now time.Time) int {
	e := p.r.Engines[name]
	if e == nil {
		// A level drawn at random: a hall of machines started together must not all search in the first hour. After a lost
		// record it starts empty.
		e = &engineRecord{Filled: now.Unix()}
		if len(p.r.Lost) == 0 {
			e.Level = p.random()
		}
		p.r.Engines[name] = e
	}
	whole, part := math.Modf(figure)
	e.Level = min(1, e.Level+part*float64(now.Unix()-e.Filled)/86400)
	e.Filled = now.Unix()
	left := max(0, int(whole)-e.Whole)
	if part > 0 && e.Level > 1-1e-6 {
		left++
	}
	return left
}

func gap(machines int) time.Duration {
	return min(webGap*time.Duration(min(machines, 1000)), webGapMax)
}

// tag stands for an account in the record: without the key of the day, which is thrown away, it leads to no account.
func (r *record) tag(account string) string {
	h := hmac.New(sha256.New, r.TagKey)
	h.Write([]byte(account))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// webAsk is one search that wants the web engines.
type webAsk struct {
	engines     []Engine
	payeeMiners int
	account     string
	site        bool // the account is the site's: it asks for all its readers
	noSite      bool // no account is known as the site's
	job         string
	query       string
}

// refusedWords stands for a query: the same words in another order, or among small ones, are the same query.
func (a webAsk) refusedWords() string {
	words := subject(a.query, smallWords)
	if len(words) == 0 {
		words = subject(a.query)
	}
	slices.Sort(words)
	return "words " + strings.Join(words, " ")
}

func (a webAsk) refusedJob() string { return "job " + jobWord(a.job) }

// webTurn is the right to ask the web engines for one search. done gives it back.
type webTurn struct {
	p       *pace
	a       webAsk
	n       int // machines behind the address
	started bool
	whole   bool // the last request was counted in the whole part of the figure
}

// web gives the turn, or says why no engine can be asked. It never waits: the open sources answer without the engines.
func (p *pace) web(a webAsk) (*webTurn, websearch.Reason) {
	if !p.asking.TryLock() {
		return nil, websearch.ReasonPace
	}
	a.engines = slices.DeleteFunc(slices.Clone(a.engines), func(e Engine) bool { return !slices.Contains(webEngines, e.Name) })
	t := &webTurn{p: p, a: a, n: p.behind(a.payeeMiners)}
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	why := websearch.ReasonUnavailable
	if err == nil {
		why = t.closed(now)
	}
	if why == "" && len(t.ready(now)) == 0 {
		why = websearch.ReasonPace
		if t.allRest(now) {
			why = websearch.ReasonResting
		}
	}
	// The level of a new meter is kept from the start: drawn again at each restart, it would fill by chance.
	if err != nil || p.save() != nil {
		why = websearch.ReasonUnavailable
	}
	if why != "" {
		p.asking.Unlock()
		return nil, why
	}
	return t, ""
}

func (t *webTurn) done() {
	t.p.mu.Lock()
	if now, err := t.p.tick(); err == nil && t.started {
		t.p.r.Web.Ended = now.Unix()
		_ = t.p.save()
	}
	t.p.mu.Unlock()
	t.p.asking.Unlock()
}

// closed says why this search cannot ask any engine now, or "".
func (t *webTurn) closed(now time.Time) websearch.Reason {
	r := t.p.r
	if t.n == 0 || len(t.a.engines) == 0 {
		return websearch.ReasonUnavailable
	}
	if r.lostUntil(now) != 0 {
		return websearch.ReasonResting
	}
	// The two rounds of one question are one search for the time between two.
	secondRound := t.a.job != "" && jobWord(t.a.job) == r.Web.Job && r.Web.Rounds < websearch.MaxRounds
	if !secondRound && now.Unix() < r.Web.Ended+int64(webGap/time.Second) ||
		len(r.Web.Hour) >= webAnHour || r.Web.Today >= webADay {
		return websearch.ReasonPace
	}
	if t.p.refused[t.a.refusedWords()] || t.p.refused[t.a.refusedJob()] {
		return websearch.ReasonRefused
	}
	if t.a.site {
		return ""
	}
	if a := r.Accounts[r.tag(t.a.account)]; a.Closed || a.Searches >= webAnAccount {
		return websearch.ReasonPace
	}
	if t.siteHalf(now) {
		return websearch.ReasonPace
	}
	return ""
}

// siteHalf says that the ordinary accounts have used their half of the day, and that the rest is kept for the site. Requests
// are counted, not searches: one search can take two.
func (t *webTurn) siteHalf(now time.Time) bool {
	if t.a.site || t.a.noSite || now.Hour() >= siteHour {
		return false
	}
	day, midnight := 0, now.Truncate(24*time.Hour).Add(24*time.Hour).Unix()
	for _, e := range t.a.engines {
		left := t.p.left(e.Name, t.p.figure(e.Figure, t.n), now)
		if r := t.p.r.Engines[e.Name]; r.Rest < midnight {
			day += r.Asked + left
		} else {
			day += r.Asked
		}
	}
	return t.p.r.Web.Requests >= min(webADay, day)/2
}

// ready lists the engines that can be asked now, the one least asked today first. Ties are drawn at random: with a fixed
// order, every machine that searches once a day would ask the same engine.
func (t *webTurn) ready(now time.Time) []string {
	var out []string
	r := t.p.r
	if r.lostUntil(now) != 0 {
		return nil
	}
	for _, e := range t.a.engines {
		left := t.p.left(e.Name, t.p.figure(e.Figure, t.n), now)
		if x := r.Engines[e.Name]; left > 0 && now.Unix() >= x.Rest && now.Unix() >= x.Last+int64(gap(t.n)/time.Second) {
			out = append(out, e.Name)
		}
	}
	draw := map[string]float64{}
	for _, name := range out {
		draw[name] = t.p.random()
	}
	slices.SortFunc(out, func(a, b string) int {
		if d := r.Engines[a].Asked - r.Engines[b].Asked; d != 0 {
			return d
		}
		return int(math.Copysign(1, draw[a]-draw[b]))
	})
	return out
}

func (t *webTurn) allRest(now time.Time) bool {
	return !slices.ContainsFunc(t.a.engines, func(e Engine) bool { return now.Unix() >= t.p.r.Engines[e.Name].Rest })
}

// choices is ready for the caller. It is asked again before a second engine.
func (t *webTurn) choices() []string {
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	now, err := t.p.tick()
	if err != nil {
		return nil
	}
	return t.ready(now)
}

// take counts one request to an engine and writes its receipt. False: nothing may be sent. The first one of a turn counts the
// search. test says that the query must be the harmless one, and not the reader's.
func (t *webTurn) take(name string) (test, ok bool) {
	p := t.p
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil || !slices.Contains(t.ready(now), name) || !t.started && t.closed(now) != "" || t.siteHalf(now) {
		return false, false
	}
	r, e := p.r, p.r.Engines[name]
	if !t.started {
		t.started = true
		if job := jobWord(t.a.job); r.Web.Job != job || t.a.job == "" {
			r.Web.Job, r.Web.Rounds = job, 0
		}
		r.Web.Rounds++
		r.Web.Hour = append(r.Web.Hour, now.Unix())
		r.Web.Today++
		if !t.a.site {
			tag := r.tag(t.a.account)
			a := r.Accounts[tag]
			a.Searches++
			r.Accounts[tag] = a
		}
	}
	if !t.a.site && !e.Test {
		r.Web.Requests++
	}
	e.Asked++
	e.Last = now.Unix()
	whole, _ := math.Modf(p.figure(t.figureOf(name), t.n))
	if t.whole = e.Whole < int(whole); t.whole {
		e.Whole++
	} else {
		e.Level = max(0, e.Level-1)
	}
	if p.save() != nil || p.receipts.add(now, name, t.a.job) != nil {
		return false, false
	}
	return e.Test, true
}

// again counts requests that the search tool sent beyond the one it was asked for: it tries again when an engine closes the line.
// They have left already, so a day or a slow meter that has no room for them is in debt.
func (t *webTurn) again(name string, more int) {
	p := t.p
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	e := p.r.Engines[name]
	if err != nil || e == nil || more <= 0 {
		return
	}
	whole, part := math.Modf(p.figure(t.figureOf(name), t.n))
	for range more {
		e.Asked++
		if e.Whole < int(whole) || part == 0 {
			e.Whole++
		} else {
			e.Level--
		}
		if !t.a.site && !e.Test {
			p.r.Web.Requests++
		}
		_ = p.receipts.add(now, name, t.a.job)
	}
	e.Last = now.Unix()
	_ = p.save()
}

func (t *webTurn) figureOf(name string) int {
	for _, e := range t.a.engines {
		if e.Name == name {
			return e.Figure
		}
	}
	return 0
}

// answer is what came back from a web engine.
type answer int

const (
	answered answer = iota // results about the question
	nothing                // no result, or none about the question
	odd                    // a page of another shape
	silent                 // no answer
	refused                // 402, 403 or a challenge
	tooMany                // 429
	unread                 // words of the search tool that this kit does not know: they may be a refusal
	ourFault               // the door or the line: the engine did nothing wrong
	unsent                 // the search tool sent nothing
)

// heard keeps what an engine did, and how long it rests. The rests are ours, whatever the search tool does with its own.
func (t *webTurn) heard(name string, a answer) {
	p := t.p
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil || p.r.Engines[name] == nil {
		return
	}
	e := p.r.Engines[name]
	if a == unsent { // the engine and its day are as before. The receipt stays
		if e.Asked = max(0, e.Asked-1); t.whole {
			e.Whole = max(0, e.Whole-1)
		} else {
			e.Level = min(1, e.Level+1)
		}
		if !t.a.site && !e.Test {
			p.r.Web.Requests = max(0, p.r.Web.Requests-1)
		}
		_ = p.save()
		return
	}
	test := e.Test
	restFor := func(d time.Duration, why string) { e.Rest, e.Why = now.Add(d).Unix(), why }
	if a != silent && a != ourFault {
		e.Silent = 0
	}
	if a != odd && a != ourFault {
		e.Odd = 0
	}
	if a != unread && a != ourFault {
		e.Unread = 0
	}
	if a != nothing && a != ourFault {
		e.Empty = 0
	}
	if !test && (a == refused || a == tooMany || a == unread) {
		if p.refused == nil {
			p.refused = map[string]bool{}
		}
		p.refused[t.a.refusedWords()] = true
		if t.a.job != "" {
			p.refused[t.a.refusedJob()] = true
		}
	}
	switch a {
	case answered, nothing, odd:
		// Refusals are in a row until the engine has answered again for a day after its last rest.
		if a != odd && e.Step > 0 && now.Unix() >= e.Rest+86400 {
			e.Step = 0
		}
		switch {
		case test && a == answered:
			e.Test = false
		case test: // it cannot answer a query that has many answers: its page has changed
			midnight := time.Unix((day(now)+1)*86400, 0)
			restFor(midnight.Sub(now), restBroken)
		case a == nothing:
			if e.Empty++; e.Empty >= 2 {
				e.Test = true
			}
		case a == odd:
			if e.Odd++; e.Odd >= 3 {
				e.Test = true
			}
		}
	case silent:
		if e.Silent++; e.Silent >= 3 {
			e.Silent = 0
			restFor(6*time.Hour, restFailed)
		} else {
			restFor(10*time.Minute, restFailed)
		}
	case unread:
		if e.Unread++; e.Unread >= 3 {
			e.Unread = 0
			restFor(6*time.Hour, restFailed)
		}
	case refused, tooMany:
		few := t.n <= fewMachines
		switch e.Step++; {
		case e.Step == 1 && few && a == refused:
			restFor(time.Hour, restRefused)
			e.Test = true
		case e.Step <= 2:
			e.Step = 2
			restFor(24*time.Hour, restRefused)
		case e.Step == 3:
			restFor(48*time.Hour, restRefused)
		default:
			e.Step = 4
			restFor(72*time.Hour, restRefused)
		}
		if !few { // the machines of a hall must not all come back at once
			e.Test = false
			e.Rest += int64(p.random() * 86400)
		}
		if !test && !t.a.site {
			tag := p.r.tag(t.a.account)
			account := p.r.Accounts[tag]
			account.Closed = true
			p.r.Accounts[tag] = account
		}
	}
	_ = p.save()
}

// passed keeps what the door says of a lease. Twice in a row too much, and the search tool is not used until its image
// changes: a search sends 3 KB, so a tool that sends more is doing something else.
func (p *pace) passed(digest string, cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.tick(); err != nil {
		return
	}
	tool := &p.r.Tool
	if !cut {
		tool.Cuts = 0
	} else if tool.Cuts++; tool.Cuts >= 2 {
		tool.Cuts, tool.Stopped = 0, digest
	}
	_ = p.save()
}

// stopped says that the search tool with this digest must not be used.
func (p *pace) stopped(digest string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.tick()
	return err != nil || p.r.Tool.Stopped != "" && p.r.Tool.Stopped == digest
}

// SourceStatus is an open source. Resting is when it may be asked again, or absent.
type SourceStatus struct {
	Name    string     `json:"name"`
	Resting *time.Time `json:"resting_until,omitempty"`
}

// EngineStatus is a web engine that was asked at least once. Why is "refused", "failed", or "broken": it no longer answers in
// a form this kit understands.
type EngineStatus struct {
	Name    string     `json:"name"`
	Today   int        `json:"requests_today"`
	Resting *time.Time `json:"resting_until,omitempty"`
	Why     string     `json:"why,omitempty"`
}

func (p *pace) status(s *Status) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now, err := p.tick()
	if err != nil {
		return err
	}
	until := func(t int64) *time.Time {
		if t <= now.Unix() {
			return nil
		}
		at := time.Unix(t, 0).UTC()
		return &at
	}
	s.At, s.Cards, s.Machines, s.Pod = now.Truncate(time.Second), p.cards, p.machines, p.pod
	s.SearchesLastHour, s.WebSearchesToday = len(p.r.Searches), p.r.Web.Today
	s.RecordLost, s.ToolStopped = until(p.r.lostUntil(now)), p.r.Tool.Stopped
	for _, src := range openSources {
		one := SourceStatus{Name: src.name}
		if r := p.r.Sources[src.name]; r != nil {
			one.Resting = until(r.Rest)
		}
		s.Sources = append(s.Sources, one)
	}
	for name, e := range p.r.Engines {
		one := EngineStatus{Name: name, Today: e.Asked, Resting: until(e.Rest)}
		if one.Resting != nil {
			one.Why = e.Why
		}
		s.Engines = append(s.Engines, one)
	}
	slices.SortFunc(s.Engines, func(a, b EngineStatus) int { return strings.Compare(a.Name, b.Name) })
	return nil
}

func anyLevel() float64 { return randv2.Float64() }
