package main

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

const (
	searcherAsked   = time.Minute     // between two looks at the searcher
	searcherHeard   = 5 * time.Minute // after its last sign, the searcher counts as absent
	searcherAnswers = 5 * time.Second

	enginesHold = 3 * time.Hour // for what the network file said of the web engines

	payeesEvery = 24 * time.Hour
	payeesAgain = time.Hour // when the registry could not be read

	accountHour = 30 // searches in an hour for one account
)

// webSearch is what this miner knows of the search: who may use it, whether the searcher of the machine answers, and what the
// network file and the chain say. A nil one never searches.
type webSearch struct {
	models []allowedModel
	socket string
	kit    *uint64 // the number of this kit, nil when it could not be read
	wait   time.Duration
	now    func() time.Time

	mu      sync.Mutex
	seenAt  time.Time // the last sign of the searcher
	info    kit.SearchInfo
	infoAt  time.Time
	behind  int // miners paid to the account of this one, 0 when that was never read
	countAt time.Time

	// search_notes.go
	recalled  bool         // the searches of before this program began were read
	past      []pastSearch // the last searches, the oldest first
	kept      map[string]keptAnswer
	restUntil time.Time
	lostNow   int // answers lost in a row
}

func newWebSearch(models []allowedModel, socket string, kit *uint64) *webSearch {
	return &webSearch{models: models, socket: socket, kit: kit, wait: searcherWait, now: time.Now, kept: map[string]keptAnswer{}}
}

// allows says whether a model may search at all.
func (s *webSearch) allows(model string) bool {
	if s == nil {
		return false
	}
	for _, m := range s.models {
		if m.Model == model {
			return true
		}
	}
	return false
}

// can says whether this miner can search now with a model: its searcher answered not long ago, and the search does not rest.
func (s *webSearch) can(model string) bool {
	if !s.allows(model) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	since := s.now().Sub(s.seenAt)
	return !s.now().Before(s.restUntil) && since >= 0 && since < searcherHeard
}

// sign notes whether the searcher answered.
func (s *webSearch) sign(there bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seenAt = time.Time{}
	if there {
		s.seenAt = s.now()
	}
}

// check asks the searcher whether it is there. Another program on the socket does not say when it answers.
func (s *webSearch) check(ctx context.Context) {
	ctx, stop := context.WithTimeout(ctx, searcherAnswers)
	defer stop()
	status, err := searcher.AskStatus(ctx, s.socket)
	s.sign(err == nil && status.Error == "" && !status.At.IsZero())
}

// heard takes the text of the network file. Another text changes nothing. A source stays closed until a line that this kit
// reads whole opens it: one that is missing or damaged says nothing.
func (s *webSearch) heard(text string) {
	if s == nil {
		return
	}
	info, ok := kit.ParseSearch(text, searcher.WebEngines(), searcher.OpenSources(), s.kit)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !info.OffWhole {
		for _, name := range s.info.Off {
			if !slices.Contains(info.Off, name) {
				info.Off = append(info.Off, name)
			}
		}
	}
	s.info, s.infoAt = info, s.now()
}

// named gives the web engines that a search may ask: none unless the question allows them, and none when the network file was
// not read for a while. The open sources stay.
func (s *webSearch) named(offer seal.Offer) []searcher.Engine {
	s.mu.Lock()
	defer s.mu.Unlock()
	since := s.now().Sub(s.infoAt)
	if offer != seal.OfferSearchAny || since < 0 || since >= enginesHold {
		return nil
	}
	var out []searcher.Engine
	for _, e := range s.info.Engines {
		out = append(out, searcher.Engine{Name: e.Name, Figure: int(e.Figure)})
	}
	return out
}

// request fills what the searcher must know beside the query. A source that the network file took away stays away when the
// file is old. The searcher refuses a word that is too long, and the chain bounds none.
func (s *webSearch) request(offer seal.Offer, account, job string) searcher.Request {
	r := searcher.Request{Engines: s.named(offer)}
	if len(account) <= searcher.WordMax {
		r.Account = account
	}
	if len(job) <= searcher.WordMax {
		r.Job = job
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r.SourcesOff, r.PayeeMiners = s.info.Off, s.behind
	r.Site, r.NoSite = account != "" && account == s.info.Site, s.info.Site == ""
	return r
}

// take counts one more search of a job for an account, and says no past the pace. An account that could not be read is one like
// another, so that a chain out of reach opens nothing.
func (s *webSearch) take(job, account string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.past = slices.DeleteFunc(s.past, func(p pastSearch) bool { return now.Sub(p.at()) >= searchesHold })
	taken := 0
	for _, p := range s.past {
		if p.Account == account && now.Sub(p.at()) < time.Hour {
			taken++
		}
	}
	if taken >= accountHour {
		return false
	}
	s.past = append(s.past, pastSearch{Job: job, Account: account, At: now.Unix()})
	return true
}

func (s *webSearch) payees() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behind
}

// countPayees counts the miners behind the account of this one, once a day: together they are held to the pace of one. When
// the count cannot be made the last one stays.
func (s *webSearch) countPayees(count func() int) {
	s.mu.Lock()
	due := !s.now().Before(s.countAt)
	s.mu.Unlock()
	if !due {
		return
	}
	n := count()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.countAt = s.now().Add(payeesAgain)
	if n > 0 {
		s.behind, s.countAt = n, s.now().Add(payeesEvery)
	}
}

// searchTasks watch the searcher and count the miners behind the account. There are none for a model that may not search.
func (m *miner) searchTasks() []supervise.Task {
	if !m.search.allows(m.engine.Model) {
		return nil
	}
	return []supervise.Task{
		{Name: "web-search", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, searcherAsked, func() { m.search.check(ctx) })
		}},
		{Name: "web-search-count", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, searcherAsked, func() {
				m.search.countPayees(func() int { return reveal.PayeeMiners(&m.chain.Chain, m.id) })
			})
		}},
	}
}
