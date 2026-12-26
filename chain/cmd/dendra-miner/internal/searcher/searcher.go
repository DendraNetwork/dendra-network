// Package searcher does the web searches of a miner. It runs in a container without network, reads what the sources answer,
// and gives clean results to the miners of its machine, over a socket. It reaches the sources through the door of package
// searchdoor. It writes no word of a query to a file or a log.
package searcher

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

const (
	callers    = 16
	searchTime = 11500 * time.Millisecond // half a second is left to answer within 12
	sourceTime = 6 * time.Second          // for one source, the wait for its turn included
	turnTime   = 3 * time.Second
	redirects  = 3 // followed for one request, inside the same site
	enough     = 2 // results of the first Wikipedia with which the English one is not asked

	paceFile       = "pace"
	lockFile       = "lock"
	receiptsFolder = "receipts"
)

// Options are what the start command says.
type Options struct {
	Ask, Door, State string // the socket served, the door's, and the folder of the record

	Cards    int  // of this machine: they share the pace
	Machines int  // behind the internet address, as the miner said; 0 if he said nothing
	Pod      bool // a rented machine, whose address belongs to a provider

	Lease, Tool string // the door's socket that opens an engine, and the search tool's; empty for those of the kit's containers
	ToolImage   string // the image of the search tool with its digest; without one no web engine is asked
}

// Searcher holds what the searches share.
type Searcher struct {
	pace   *pace
	client *http.Client
	turns  map[string]chan struct{} // one request at a time for each source
	sleep  func(context.Context, time.Duration)
	tool   *tool     // nil when the kit named none
	web    webSearch // askWeb; nil without a tool, and a search that wants the engines then says that they failed

	mu        sync.Mutex
	feeds     map[string]keptFeed
	forecasts map[string]forecast
}

// question is a search whose query went through websearch.Query.
type question struct {
	text  string
	kind  websearch.Kind
	lang  string
	job   string
	words []string // what the news are looked through for
}

// webSearch asks the web engines for one search. The turn says which one may be asked and counts what is sent.
type webSearch func(ctx context.Context, q question, turn *webTurn) webAnswer

type webAnswer struct {
	asked   []websearch.Asked
	results []websearch.Result
}

// Run serves the socket until ctx is done.
func Run(ctx context.Context, o Options, say io.Writer) error {
	roots, err := x509.SystemCertPool()
	if err != nil || roots.Equal(x509.NewCertPool()) {
		return errors.New("this image holds no certificate of an authority, so no site could be checked: use the miner's own image")
	}
	if o.ToolImage == "" {
		o.ToolImage = os.Getenv(ToolImageVariable)
	}
	s, unlock, err := open(o, roots, time.Now, anyLevel)
	if err != nil {
		return err
	}
	defer unlock()
	l, err := searchdoor.Listen(o.Ask)
	if err != nil {
		return err
	}
	defer l.Close()
	fmt.Fprintf(say, "%s searcher ready: %d card(s), %d machine(s) named behind this address\n", time.Now().UTC().Format(time.RFC3339), o.Cards, o.Machines)
	failed := make(chan error, 1)
	go func() { failed <- searchdoor.Serve(l, callers, s.serve) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		return nil
	}
}

// open takes the state folder for this process alone, and reads the record in it.
func open(o Options, roots *x509.CertPool, now func() time.Time, random func() float64) (*Searcher, func(), error) {
	if o.Cards < 1 || o.Cards > 256 {
		return nil, nil, fmt.Errorf("--cards is %d: give the number of cards of this machine, from 1 to 256", o.Cards)
	}
	if o.Machines < 0 || o.Machines > 1_000_000 {
		return nil, nil, fmt.Errorf("--machines is %d: give the number of machines that share this internet address, or 0 when it is not known", o.Machines)
	}
	unlock, err := holdState(o.State)
	if err != nil {
		return nil, nil, err
	}
	s, err := newSearcher(o, roots, now, random)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return s, unlock, nil
}

func newSearcher(o Options, roots *x509.CertPool, now func() time.Time, random func() float64) (*Searcher, error) {
	folder := filepath.Join(o.State, receiptsFolder)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	p, err := openPace(filepath.Join(o.State, paceFile), receipts{folder}, o, now, random)
	if err != nil {
		return nil, err
	}
	client, err := newClient(o.Door, roots)
	if err != nil {
		return nil, err
	}
	s := &Searcher{pace: p, client: client, sleep: sleep, turns: map[string]chan struct{}{}, feeds: map[string]keptFeed{}, forecasts: map[string]forecast{}}
	for _, src := range openSources {
		s.turns[src.name] = make(chan struct{}, 1)
	}
	if s.tool = newTool(o); s.tool != nil {
		s.web = s.askWeb
	}
	return s, nil
}

// fetch sends one request to an open source, in its turn and at its pace, and keeps a refusal. A redirect is one more
// request, with its own wait, count and receipt.
func (s *Searcher) fetch(ctx context.Context, src source, job string, address *url.URL, want string, header http.Header) (page, error) {
	turn := s.turns[src.name]
	select {
	case turn <- struct{}{}:
	case <-time.After(turnTime):
		return page{}, failure{why: websearch.ReasonBusy}
	case <-ctx.Done():
		return page{}, failure{why: websearch.ReasonTimeout}
	}
	defer func() { <-turn }()
	for range 1 + redirects {
		if err := s.wait(ctx, src, job); err != nil {
			return page{}, err
		}
		p, err := get(ctx, s.client, address, want, header)
		if f, ok := err.(failure); ok && f.rest > 0 {
			return p, s.refusedBy(src, f.rest)
		}
		if err == nil && p.header.Get("X-Ratelimit-Remaining") == "0" { // the next request would be refused
			s.pace.rest(src, restAsked(p.header, s.now()))
		}
		if err != nil || p.moved == nil {
			return p, err
		}
		address = p.moved
	}
	return page{}, errUnavailable
}

// wait returns when one request to a source has been counted and may leave.
func (s *Searcher) wait(ctx context.Context, src source, job string) error {
	for {
		wait, why := s.pace.ask(src, job)
		if why != "" {
			return failure{why: why}
		}
		if wait == 0 {
			return nil
		}
		if s.sleep(ctx, wait); ctx.Err() != nil {
			return failure{why: websearch.ReasonTimeout}
		}
	}
}

func (s *Searcher) refusedBy(src source, rest time.Duration) error {
	s.pace.rest(src, rest)
	return failure{websearch.ReasonRefused, rest}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

type lookIn struct {
	source source
	ask    func(*Searcher, context.Context, question) ([]websearch.Result, error)
}

// where says which open sources are asked for a kind of question. A call that did not say is a question of facts.
func where(k websearch.Kind) []lookIn {
	switch k {
	case websearch.KindNews:
		return []lookIn{{globalVoices, (*Searcher).worldNews}, {wikipedia, (*Searcher).currentEvents}}
	case websearch.KindWeather:
		return []lookIn{{metNorway, (*Searcher).weather}}
	case websearch.KindCode:
		return []lookIn{{github, (*Searcher).repositories}, {hackerNews, (*Searcher).stories}}
	}
	return []lookIn{{wikipedia, (*Searcher).encyclopedia}}
}

// search answers one request. The query goes through the rules of package websearch here too, whatever the miner did.
func (s *Searcher) search(ctx context.Context, r Request) Reply {
	reply := Reply{Outcome: websearch.OutcomeFailed, At: s.now().UTC().Truncate(time.Second)}
	text, err := websearch.Query(r.Query, nil)
	if err != nil {
		reply.Reason = websearch.ReasonFiltered
		if errors.Is(err, websearch.ErrQueryLong) {
			reply.Reason = websearch.ReasonTooLong
		}
		return reply
	}
	if reply.Reason = s.pace.search(); reply.Reason != "" {
		return reply
	}
	ctx, stop := context.WithTimeout(ctx, searchTime)
	defer stop()
	q := question{text: text, kind: r.Kind, lang: r.Lang, job: r.Job, words: subject(text, smallWords, timeWords, newsWords)}

	var web <-chan webAnswer
	var webWhy websearch.Reason
	least, wanted := openEnough(q.kind), false
	if len(r.Engines) > 0 && least == math.MaxInt {
		wanted = true
		web, webWhy = s.startWeb(ctx, q, r)
	}
	lists, answered, why := s.askOpen(ctx, q, r.SourcesOff)
	kept := websearch.CleanResults(merge(lists), nil)
	useful := kept
	if q.kind == websearch.KindFacts { // Wikipedia finds a page for any words
		useful = aboutQuestion(kept, q)
	}
	if len(r.Engines) > 0 && !wanted && len(useful) < least {
		wanted = true
		web, webWhy = s.startWeb(ctx, q, r)
	}
	if wanted {
		var a webAnswer
		if web != nil {
			a = webBefore(ctx, web)
		} else if why == "" {
			why = webWhy
		}
		reply.Web, reply.Asked = websearch.WebOf(a.asked), a.asked
		answered = answered || reply.Web != websearch.WebFailed
		var fromWeb []websearch.Result
		for _, one := range a.results {
			if slices.Contains(a.asked, websearch.Asked{Engine: one.Via, State: websearch.WebFound}) {
				fromWeb = append(fromWeb, one)
			}
		}
		fromWeb = slices.DeleteFunc(fromWeb, readHere(lists))
		kept = websearch.CleanResults(merge(append([][]websearch.Result{fromWeb}, lists...)), nil)
	}
	switch reply.Results = kept; {
	case len(kept) > 0:
		reply.Outcome = websearch.OutcomeFound
	case answered:
		reply.Outcome = websearch.OutcomeNothingFound
	default:
		reply.Reason = why
		if why == "" {
			reply.Reason = websearch.ReasonUnavailable
		}
	}
	return reply
}

// startWeb asks the web engines beside the rest of the search, or says why none can be asked.
func (s *Searcher) startWeb(ctx context.Context, q question, r Request) (<-chan webAnswer, websearch.Reason) {
	if s.web == nil {
		return nil, websearch.ReasonUnavailable
	}
	turn, why := s.pace.web(webAsk{r.Engines, r.PayeeMiners, r.Account, r.Site, r.NoSite, r.Job, q.text})
	if why != "" {
		return nil, why
	}
	out := make(chan webAnswer, 1)
	go func() {
		var a webAnswer
		defer func() { out <- a }()
		defer turn.done()
		defer func() { _ = recover() }() // what a stranger's page can do to a parser ends here
		a = s.web(ctx, q, turn)
	}()
	return out, ""
}

// webBefore waits for the engines' part until the time of the search is over, and a moment more: it may be writing down what
// they said. One that does not stop then keeps its turn, so that no engine is asked meanwhile, but not the miner.
func webBefore(ctx context.Context, web <-chan webAnswer) webAnswer {
	select {
	case a := <-web:
		return a
	case <-ctx.Done():
	}
	select {
	case a := <-web:
		return a
	case <-time.After(200 * time.Millisecond):
		return webAnswer{}
	}
}

// askOpen asks the open sources of a kind together, and waits no longer than their time, whatever holds one. answered says that one of them did, even to say that it has nothing. why is the
// reason of the failures, the one that says most.
func (s *Searcher) askOpen(ctx context.Context, q question, off []string) (lists [][]websearch.Result, answered bool, why websearch.Reason) {
	type back struct {
		found []websearch.Result
		err   error
	}
	ctx, stop := context.WithTimeout(ctx, sourceTime)
	defer stop()
	var wait []chan back
	for _, in := range where(q.kind) {
		if slices.Contains(off, in.source.name) {
			continue
		}
		c := make(chan back, 1)
		wait = append(wait, c)
		go func() {
			b := back{err: errUnavailable}
			defer func() { c <- b }()
			defer func() { _ = recover() }()
			b.found, b.err = in.ask(s, ctx, q)
		}()
	}
	reasons := []websearch.Reason{websearch.ReasonResting, websearch.ReasonRefused, websearch.ReasonPace, websearch.ReasonBusy, websearch.ReasonTimeout, websearch.ReasonUnavailable}
	for _, c := range wait {
		b := back{err: failure{why: websearch.ReasonTimeout}}
		select {
		case b = <-c:
		case <-ctx.Done():
			select { // one that ended just in time
			case b = <-c:
			default:
			}
		}
		if b.err == nil {
			answered = true
			lists = append(lists, b.found)
			continue
		}
		one := websearch.ReasonUnavailable
		if f, ok := b.err.(failure); ok {
			one = f.why
		}
		if why == "" || slices.Index(reasons, one) < slices.Index(reasons, why) {
			why = one
		}
	}
	return lists, answered, why
}

// readHere says of a result that an open source gave the same page: its own text, which came by a checked line, is the one kept.
func readHere(lists [][]websearch.Result) func(websearch.Result) bool {
	page := func(r websearch.Result) string {
		address, _ := websearch.WebAddress(r.Address)
		u, err := url.Parse(address)
		if err != nil {
			return address
		}
		return u.Host + u.Path + "?" + u.RawQuery // the path without its escapes, and nothing of what follows "#"
	}
	pages := map[string]bool{}
	for _, l := range lists {
		for _, r := range l {
			pages[page(r)] = true
		}
	}
	return func(r websearch.Result) bool { return pages[page(r)] }
}

// merge takes one result of each list in turn, and an address once.
func merge(lists [][]websearch.Result) (out []websearch.Result) {
	seen := map[string]bool{}
	for i := 0; ; i++ {
		more := false
		for _, l := range lists {
			if i < len(l) {
				more = true
				if !seen[l[i].Address] {
					seen[l[i].Address] = true
					out = append(out, l[i])
				}
			}
		}
		if !more {
			return out
		}
	}
}

func (s *Searcher) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(requestTime))
	r, err := readRequest(c)
	var answer any
	if err != nil {
		answer = Reply{Outcome: websearch.OutcomeFailed, Reason: websearch.ReasonUnavailable, Error: err.Error()}
	} else if r.Do == DoStatus {
		var st Status
		if err := s.pace.status(&st); errors.As(err, new(clockError)) {
			st.Error = err.Error()
		} else if err != nil {
			st.Error = "the record of past searches cannot be read or written: see the space left on this disk"
		} else {
			st.Tool = s.toolState(context.Background())
		}
		answer = st
	} else {
		answer = s.search(context.Background(), r)
	}
	_ = c.SetWriteDeadline(time.Now().Add(time.Second))
	_ = writeLine(c, answer)
}
