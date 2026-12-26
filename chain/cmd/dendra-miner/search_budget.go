package main

import (
	"strconv"
	"sync"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The time of a search. The gateway waits 240 seconds for an answer (gatewayDefaultWait), from when the question was asked. A
// search must leave this answer ready well before, and every question behind it in time too. An answer may be written twice:
// once from the texts, and again by the usual path when the first one is lost. Both are counted.
const (
	searchedBy = 200 * time.Second // after the question, at the latest
	deliveryIn = 5 * time.Second   // the deposit of one answer and its commitment on the chain, before the next one begins

	callOverhead = 2 * time.Second // for each request to the engine, beside reading and writing
	callMargin   = 3 * time.Second // over the time that a call of the model should take
	reasonedIn   = 30 * time.Second
	reasonTokens = 1024 // the usual path reasons for this many tokens or that long, whichever ends first
	readsFaster  = 5    // than it writes: a machine whose reading was not measured. Most read much faster
	tokenBytes   = 2    // as in Engine.reason

	searcherWait = 12 * time.Second // for one search; the searcher ends by itself just before
)

// turn is what the pass knows of the question at hand.
type turn struct {
	seen   time.Time // when the miner first saw it, zero when that is not known
	behind []waiting // the questions that wait behind it
}

type waiting struct {
	key   string
	asked time.Time
}

// askedAt is when a question was asked: what the number of its job says, or when it was first seen if that is older. The
// clock of this machine may be late.
func askedAt(jid string, seen time.Time) time.Time {
	if parts := gatewayJobMS.FindStringSubmatch(jid); parts != nil {
		ms, _ := strconv.ParseInt(parts[1], 10, 64)
		if at := time.UnixMilli(ms); seen.IsZero() || at.Before(seen) {
			return at
		}
	}
	return seen
}

// pace is how fast this machine writes and reads, in tokens a second.
type pace struct{ writes, reads float64 }

func paceOf(e *enginepkg.Engine, now time.Time) pace {
	p := pace{e.Speed(now), e.ReadingSpeed(now)}
	if p.reads <= 0 {
		p.reads = readsFaster * p.writes
	}
	return p
}

func lasts(tokens int, rate float64) time.Duration {
	return time.Duration(min(float64(tokens)/rate, 3600) * float64(time.Second))
}

// plain is one request to the engine that writes a whole answer.
func (p pace) plain(size, limit int) time.Duration {
	return callOverhead + lasts(size/tokenBytes, p.reads) + lasts(limit, p.writes)
}

// usual is the usual path at its longest: it reasons, that fails, and it writes without reasoning.
func (p pace) usual(size, limit int) time.Duration {
	return min(reasonedIn, lasts(reasonTokens, p.writes)) + callOverhead + lasts(size/tokenBytes, p.reads) + p.plain(size, limit)
}

// call is the time given to the model to ask for a search.
func (p pace) call(size int) time.Duration {
	return p.plain(size, websearch.MaxCallTokens) + callMargin
}

// load is what one question asks of the machine: the bytes to read, and the longest answer in tokens.
type load struct {
	asked       time.Time
	size, limit int
}

// costs are the times of a question that may be searched.
type costs struct {
	search time.Duration // one search: the call of the model, then the searcher
	again  time.Duration // the usual path without reasoning, once the answer from the texts is lost
	after  time.Duration // all that may follow the last search
}

// costsOf takes the talk with the model, whose texts are still to come, beside the question itself.
func costsOf(p pace, q load, talk int, wait time.Duration) costs {
	c := costs{search: p.call(talk) + wait, again: p.plain(q.size, q.limit)}
	c.after = max(p.usual(q.size, q.limit), p.plain(talk+websearch.MaxMessageBytes, q.limit)+c.again)
	return c
}

// searchBudget is how long this question may be spent on searching, 0 for not at all. It counts from when the questions were
// asked, and takes the longest answer that each may have. A question behind that nobody waits for any more changes nothing.
func searchBudget(now time.Time, p pace, q load, c costs, behind []load) time.Duration {
	if p.writes <= 0 {
		return 0
	}
	left := searchedBy - max(0, now.Sub(q.asked)) - c.after
	before := c.after + deliveryIn
	for _, other := range behind {
		waited := max(0, now.Sub(other.asked))
		if waited >= gatewayDefaultWait {
			continue
		}
		before += p.usual(other.size, other.limit) + deliveryIn
		left = min(left, gatewayDefaultWait-waited-before)
	}
	if left < c.search {
		return 0
	}
	return left
}

// turnOf is the turn of the question key, with the listed ones that still wait for an answer of this miner behind it.
func (m *miner) turnOf(seenMS int64, behind []string, answered func(key string) bool) turn {
	t := turn{seen: time.UnixMilli(seenMS)}
	for _, key := range behind {
		if safeKey.MatchString(key) && !m.done[key] && !answered(key) {
			t.behind = append(t.behind, waiting{key, askedAt(key[:len(key)-len("__"+m.id)], time.Now())})
		}
	}
	return t
}

// least is the least that the questions behind may ask of the machine.
func least(behind []waiting) []load {
	out := make([]load, len(behind))
	for i, w := range behind {
		out[i] = load{asked: w.asked}
	}
	return out
}

const requestAnswers = 5 * time.Second // for the requests of the questions behind, read together

// loads reads the requests of the questions behind, which say how long an answer each may have. One that cannot be read in
// time may have the longest.
func (m *miner) loads(behind []waiting) []load {
	out, relay := least(behind), m.relayClient()
	for i := range out {
		out[i].limit = enginepkg.OutputLimitMax()
	}
	var mu sync.Mutex
	var all sync.WaitGroup
	for i, w := range behind {
		all.Go(func() {
			req, err := relay.ReadRequest(w.key)
			if err != nil {
				return
			}
			limit, err := pythonInt(req["max_out"])
			mu.Lock()
			defer mu.Unlock()
			out[i].size = len(text(req["ct"])) / 2 // written in hexadecimal
			if err == nil {
				out[i].limit = enginepkg.OutputLimit(limit)
			}
		})
	}
	read := make(chan struct{})
	go func() { all.Wait(); close(read) }()
	select {
	case <-read:
	case <-time.After(requestAnswers):
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]load(nil), out...)
}
