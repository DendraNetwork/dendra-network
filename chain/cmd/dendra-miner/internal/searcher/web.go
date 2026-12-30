package searcher

import (
	"context"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

const (
	enginesASearch = 2               // requests to the web engines for one search, our harmless query included
	engineLeast    = 5 * time.Second // what must be left of a search to ask one: less would make a slow engine look silent

	// Apply one traffic limit across all connections in a search.
	leaseUp = 12 << 10
)

// The harmless queries, the same for every kit. They are sent to an engine whose last answers were strange, in the place of a
// reader's: an engine that works has something to say about each.
const (
	harmlessWeb  = "wikipedia" // its own site is in the list
	harmlessNews = "news"      // three stories
)

// Stop before querying web engines when public sources already provide enough results.
func openEnough(k websearch.Kind) int {
	switch k {
	case websearch.KindWeather:
		return 1
	case websearch.KindFacts, websearch.KindCode:
		return enough
	}
	return math.MaxInt // the engines are asked at once, beside the open sources
}

// Never try another engine after a refusal. The same query could trigger another refusal.
func (s *Searcher) askWeb(ctx context.Context, q question, turn *webTurn) (a webAnswer) {
	for n := range enginesASearch { // the pace leaves 10 s between two requests to one engine: it is never the same
		name := nextEngine(turn.choices(), n > 0, q.kind)
		if name == "" || !timeLeft(ctx) {
			return a
		}
		got, ok := s.askEngine(ctx, q, turn, name)
		if !ok {
			return a
		}
		kept := 0
		if !got.test && got.said != unsent {
			got.results = websearch.CleanResults(got.results, websearch.AsksForRecoveryWords)
			kept = len(got.results)
			state := websearch.WebFailed
			if kept > 0 {
				state = websearch.WebFound
			} else if got.said == answered || got.said == nothing {
				state = websearch.WebNothingFound
			}
			a.asked = append(a.asked, websearch.Asked{Engine: name, State: state})
			a.results = append(a.results, got.results...)
		}
		if got.last || !got.test && (kept >= enough || got.said == refused || got.said == tooMany) {
			return a
		}
	}
	return a
}

func timeLeft(ctx context.Context) bool {
	end, ok := ctx.Deadline()
	return !ok || time.Until(end) >= engineLeast
}

// nextEngine takes the engine that was asked least. For a second one Brave comes first: the lists of the two others are known
// to look alike.
func nextEngine(ready []string, second bool, k websearch.Kind) string {
	ready = slices.DeleteFunc(ready, func(name string) bool { return pageOf(name, k) == "" })
	switch {
	case len(ready) == 0:
		return ""
	case second && slices.Contains(ready, "brave"):
		return "brave"
	}
	return ready[0]
}

func pageOf(name string, k websearch.Kind) string {
	if k == websearch.KindNews {
		return enginePages[name].news
	}
	return enginePages[name].web
}

// engineGave is what one request to an engine gave.
type engineGave struct {
	said    answer
	test    bool // the query was our harmless one
	last    bool // no other engine can do better now
	results []websearch.Result
}

// askEngine sends one request. false: nothing was counted, and no other engine can be asked either.
func (s *Searcher) askEngine(ctx context.Context, q question, turn *webTurn, name string) (got engineGave, ok bool) {
	if s.toolState(ctx) != ToolReady {
		return got, false
	}
	lease, err := searchdoor.Let(ctx, s.tool.lease, enginePages[name].host)
	if err != nil {
		return got, false
	}
	if timeLeft(ctx) { // the tool may have taken a second of it to say which engines it has
		got.test, ok = turn.take(name)
	}
	if !ok {
		_, _ = lease.End()
		return got, false
	}
	page, text, lang := pageOf(name, q.kind), q.text, q.lang
	if got.test {
		text, lang = harmlessWeb, ""
		if q.kind == websearch.KindNews {
			text = harmlessNews
		}
	}
	reply, err := s.tool.search(ctx, text, page, market(lang, page))
	passed, unknown := lease.End()
	tooMuch := passed.Cut || passed.Up > leaseUp
	if unknown == nil {
		s.pace.passed(s.tool.digest, tooMuch)
	}
	if passed.Up > 0 {
		turn.again(name, passed.Connections-1)
	}
	if err == nil && len(reply.Failed) > 0 {
		got.said = meaning(reply.Failed[0][1])
	}
	switch {
	case got.said == refused || got.said == tooMany: // it holds whatever became of the lease
		got.last = unknown != nil || tooMuch
	case unknown != nil || tooMuch:
		got.said, got.last = ourFault, true // what came through is not used
	case err == errToolAnswer:
		got.said = odd
	case err != nil:
		got.said = silent
	case len(reply.Failed) > 0:
		got.last = got.said == unread // it may be a refusal
	default:
		found := reply.of(page, name)
		if got.said = nothing; got.test {
			if works(found, q.kind) {
				got.said = answered
			}
		} else if got.results = aboutQuestion(found, q); len(got.results) > 0 {
			got.said = answered
		}
	}
	if left := unknown != nil || passed.Up > 0; !left && got.said != silent && got.said != ourFault {
		// The tool answered by itself: it still rests this engine, or it took the query for a sum to do ("avg 1 2 3").
		got.said, got.last, got.results = unsent, len(reply.Failed) == 0, nil
	} else if left && got.said == unsent {
		got.said = ourFault
	}
	turn.heard(name, got.said)
	return got, true
}

// aboutQuestion drops what an engine gives beside the question: a list of casinos is a list too. A result holds at least half
// of the words that count.
func aboutQuestion(found []websearch.Result, q question) (out []websearch.Result) {
	words := q.words
	if q.kind != websearch.KindNews {
		if words = subject(q.text, smallWords); len(words) == 0 {
			words = subject(q.text) // "The Who"
		}
	}
	for _, r := range found {
		if 2*about(r.Title+" "+r.Text, words) >= len(words) {
			out = append(out, r)
		}
	}
	return out
}

// works says that an engine answers our harmless query as it should.
func works(found []websearch.Result, k websearch.Kind) bool {
	if k == websearch.KindNews {
		return len(found) >= 3
	}
	return slices.ContainsFunc(found, func(r websearch.Result) bool {
		u, err := url.Parse(r.Address)
		return err == nil && strings.HasSuffix("."+u.Hostname(), ".wikipedia.org")
	})
}
