package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The time a search takes from the questions that wait, and what stays of a search when the work begins again.

// writesAt says how many words a second this machine writes.
func (b *loopBench) writesAt(words int) {
	b.t.Helper()
	speeds := filepath.Join(b.t.TempDir(), "speed.json")
	b.t.Setenv(hwsend.SpeedFileEnv, speeds)
	b.speed(speeds, words)
}

// silent holds a request to the engine until the miner leaves, or for long enough to be noticed.
func silent(r *http.Request) bool {
	select {
	case <-r.Context().Done():
	case <-time.After(40 * time.Second):
	}
	return true
}

func isWriting(body object) bool { return body["messages"] != nil && !hasTool(body) }

// again makes a job that failed due now.
func (b *loopBench) again(jid string) {
	b.t.Helper()
	fails := b.m.failures()
	entry := obj(fails[jid+"__m1"])
	if entry == nil {
		b.t.Fatalf("%s did not fail", jid)
	}
	entry["next_at"] = 0
	if err := b.m.writeFailures(fails); err != nil {
		b.t.Fatal(err)
	}
}

// A model that does not answer a request with the tool is given the time of a call, not all that is left. It is not asked
// again for a while, and the miner says meanwhile that it cannot search.
func TestACallThatNeverEnds(t *testing.T) {
	b := newLoopBench(t)
	b.writesAt(1000)
	b.stream = func(_ http.ResponseWriter, r *http.Request, body object) bool { return hasTool(body) && silent(r) }
	jid := b.ask(3*time.Second, seal.OfferSearch)
	began := time.Now()
	b.serve()
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("the miner was held for %s", took)
	}
	a := b.status(jid, websearch.StatusFailed, websearch.ReasonEngine, 0, loopPlain)
	next := b.ask(3*time.Second, seal.OfferSearch)
	b.serve()
	b.status(next, websearch.StatusOff, "", 0, loopPlain)
	b.counts(1, 2, 0)
	for _, a := range []servedAnswer{a, b.answer(next)} {
		if obj(a.entry["sealed"])["web_search"] != nil {
			t.Error("the deposit still says that this miner can search")
		}
	}
	b.m.search.now = func() time.Time { return time.Now().Add(searchRest + time.Second) }
	b.m.search.check(context.Background())
	if !b.m.search.can(loopModel) {
		t.Error("the rest does not end")
	}
}

// A writing that never ends is cut while the usual path can still answer in time, and that path does not reason then.
func TestAWritingThatNeverEnds(t *testing.T) {
	b := newLoopBench(t)
	b.writesAt(1000)
	b.stream = func(_ http.ResponseWriter, r *http.Request, body object) bool { return isWriting(body) && silent(r) }
	b.m.search.wait = 3 * time.Second
	asked := time.Now().Add(-185 * time.Second)
	jid := b.askThis(185*time.Second, seal.OfferSearch, loopQuestion, 100)
	b.serve()
	if late := time.Since(asked) - searchedBy; late > time.Second {
		t.Errorf("the answer came %s after its time", late)
	}
	b.status(jid, websearch.StatusFailed, websearch.ReasonEngine, 1, loopPlain)
	if len(b.generated) != 1 || b.generated[0]["think"] != false {
		t.Errorf("the usual path was asked %v", b.generated)
	}
	if b.m.search.can(loopModel) {
		t.Error("the miner goes on searching with an engine that does not write")
	}
}

// Two answers lost in a row, and the model is left alone for a while. One that is written starts the count again.
func TestAModelThatLosesItsAnswersRests(t *testing.T) {
	b := newLoopBench(t)
	lost, fine := chatWords("x", "</think>"), chatWords(loopWritten)
	for i, c := range []struct {
		writes string
		want   websearch.Status
	}{{lost, websearch.StatusFailed}, {fine, websearch.StatusSearched}, {lost, websearch.StatusFailed}, {lost, websearch.StatusFailed}, {fine, websearch.StatusOff}} {
		b.writes(c.writes)
		b.chat = func(chat func(int, object) string) func(int, object) string {
			return func(_ int, body object) string { return chat(0, body) }
		}(b.chat)
		jid := b.ask(3*time.Second, seal.OfferSearch)
		b.serve()
		if a := b.answer(jid); a.Status != c.want {
			t.Errorf("question %d: status %q, reason %q, want %q", i+1, a.Status, a.Reason, c.want)
		}
	}
}

// The answer may have to be written twice. A search is made only when both fit.
func TestASlowMachineLeavesTimeForASecondAnswer(t *testing.T) {
	for rate, want := range map[int]websearch.Status{20: websearch.StatusFailed, 40: websearch.StatusSearched} {
		b := newLoopBench(t)
		b.writesAt(rate)
		jid := b.askThis(3*time.Second, seal.OfferSearch, loopQuestion, 2048)
		b.serve()
		if a := b.answer(jid); a.Status != want {
			t.Errorf("at %d tokens a second: status %q, reason %q, want %q", rate, a.Status, a.Reason, want)
		}
	}
}

// An answer that the context cuts is not passed off as a whole one.
func TestAnAnswerCutByTheContext(t *testing.T) {
	const cut = `"done":true,"done_reason":"length",`
	for _, c := range []struct {
		name    string
		context int
		written int
		status  websearch.Status
		answer  string
	}{{"below its limit", 4096, 1200, websearch.StatusFailed, loopPlain}, {"at its limit", 8192, 1500, websearch.StatusSearched, "An answer that stops"}} {
		b := newLoopBench(t)
		b.m.engine.NumCtx = c.context
		b.search = func(_ int, _ searcher.Request, conn net.Conn) {
			r := foundReply()
			r.Results[0].Text = strings.Repeat("The lighthouse reopened. ", 15)
			for len(r.Results) < websearch.MaxResults {
				r.Results = append(r.Results, r.Results[0])
			}
			reply(conn, r)
		}
		b.writes(strings.Replace(chatWords("An answer ", "that stops"), `"done":true,"done_reason":"stop","prompt_eval_count":170,"eval_count":9,`, cut+fmt.Sprintf(`"eval_count":%d,`, c.written), 1))
		jid := b.askThis(3*time.Second, seal.OfferSearch, loopQuestion, 1500)
		b.serve()
		if a := b.answer(jid); a.Status != c.status || a.Answer != c.answer {
			t.Errorf("%s: status %q, answer %q", c.name, a.Status, a.Answer)
		}
	}
}

// The questions behind are counted with their own limit, which their request says. One that cannot be read may be the longest.
func TestTheQuestionBehindHasItsOwnLimit(t *testing.T) {
	for _, c := range []struct {
		name   string
		behind time.Duration
		body   func(b *loopBench, jid string)
		want   websearch.Status
	}{
		{"a short one", 140 * time.Second, nil, websearch.StatusSearched},
		{"a long one", 140 * time.Second, func(b *loopBench, jid string) { b.change(jid, "max_out", 2048) }, websearch.StatusFailed},
		{"the default limit", 140 * time.Second, func(b *loopBench, jid string) { b.change(jid, "max_out", 0) }, websearch.StatusFailed},
		{"one that nobody can read", 100 * time.Second, func(b *loopBench, jid string) { b.relay.store(jid+"__m1", "nothing") }, websearch.StatusFailed},
		{"one that has much to read", 100 * time.Second, func(b *loopBench, jid string) { b.change(jid, "ct", strings.Repeat("00", 16000)) }, websearch.StatusFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newLoopBench(t)
			behind := b.askThis(c.behind, seal.OfferText, loopQuestion, 100)
			if c.body != nil {
				c.body(b, behind)
			}
			jid := b.askThis(3*time.Second, seal.OfferSearch, loopQuestion, 100)
			b.serve()
			if a := b.answer(jid); a.Status != c.want || c.want == websearch.StatusFailed && a.Reason != websearch.ReasonBusy {
				t.Errorf("status %q, reason %q, want %q", a.Status, a.Reason, c.want)
			}
		})
	}
}

func (b *loopBench) change(jid, field string, value any) {
	b.relay.read(func() { b.relay.req[jid+"__m1"].(map[string]any)[field] = value })
}

// Reading takes time too. It is measured, and a card that was not measured is thought slow.
func TestTheTimeOfReadingIsCounted(t *testing.T) {
	long := "User: " + strings.Repeat("some page text. ", 215) + "On which day did it reopen?\nAssistant:"
	for _, c := range []struct {
		name string
		read int  // tokens a second, as the engine says; 0 when it says nothing
		dull bool // it does not reason
		want websearch.Status
	}{{"not measured", 0, false, websearch.StatusFailed}, {"slow", 40, false, websearch.StatusFailed}, {"fast", 2000, false, websearch.StatusSearched},
		{"fast, without reasoning", 2000, true, websearch.StatusSearched}} {
		t.Run(c.name, func(t *testing.T) {
			b := newLoopBench(t)
			b.writesAt(8)
			b.stream = func(w http.ResponseWriter, _ *http.Request, body object) bool {
				if body["messages"] != nil {
					return false
				}
				if c.dull && body["think"] == true {
					w.WriteHeader(http.StatusBadRequest)
					return true
				}
				writeWords(w, "response", "I do not know.")
				end := object{"model": loopModel, "response": "", "done": true, "done_reason": "stop", "prompt_eval_count": 4000, "eval_count": 4, "eval_duration": int64(500 * time.Millisecond)}
				if c.read > 0 {
					end["prompt_eval_duration"] = int64(4000 * time.Second / time.Duration(c.read))
				}
				_ = json.NewEncoder(w).Encode(end)
				return true
			}
			b.ask(4*time.Second, seal.OfferText)
			b.serve() // the usual path is where most of the measures come from
			jid := b.askThis(3*time.Second, seal.OfferSearch, long, 100)
			b.serve()
			if a := b.answer(jid); a.Status != c.want || c.want == websearch.StatusFailed && a.Reason != websearch.ReasonBusy {
				t.Errorf("status %q, reason %q, want %q", a.Status, a.Reason, c.want)
			}
		})
	}
}

// The miner knows when it first saw a question. A clock that is late does not make it younger.
func TestALateClockDoesNotMakeAQuestionYoung(t *testing.T) {
	b := newLoopBench(t)
	jid := b.ask(3*time.Second, seal.OfferSearch)
	seen := time.Now().Add(-180 * time.Second).UnixMilli()
	if err := b.m.writeFailures(object{jid + "__m1": object{"kind": "fetch", "why": "no answer", "request_seen_at": seen, "next_at": 0}}); err != nil {
		t.Fatal(err)
	}
	b.serve()
	b.status(jid, websearch.StatusFailed, websearch.ReasonBusy, 0, loopPlain)
}

// A chain that does not answer is not waited for long.
func TestASilentChain(t *testing.T) {
	b := newLoopBench(t)
	b.says("wait-committee", "30")
	jid := b.ask(3*time.Second, seal.OfferSearch)
	began := time.Now()
	b.serve()
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("the chain was waited for %s", took)
	}
	b.status(jid, websearch.StatusFailed, websearch.ReasonUnavailable, 0, loopPlain)
	b.counts(0, 1, 0)
}

// A search that would no longer end in time is not begun: not after a slow call and a slow chain, and not a second time.
func TestTheTimeLeftIsReadBeforeEachSearch(t *testing.T) {
	young := func(b *loopBench) time.Duration { // the oldest a question may be, and still be searched
		b.writesAt(1000)
		b.m.search.wait = 3 * time.Second
		return searchedBy - b.leastTime(100) - time.Second
	}
	t.Run("before the searcher", func(t *testing.T) {
		b := newLoopBench(t)
		age := young(b)
		b.says("wait-job", "30")
		b.stream = func(_ http.ResponseWriter, _ *http.Request, body object) bool {
			if hasTool(body) {
				time.Sleep(2500 * time.Millisecond)
			}
			return false
		}
		jid := b.askThis(age, seal.OfferSearch, loopQuestion, 100)
		b.serve()
		b.status(jid, websearch.StatusFailed, websearch.ReasonBusy, 0, loopPlain)
		b.counts(1, 1, 0)
	})
	t.Run("before the second search", func(t *testing.T) {
		b := newLoopBench(t)
		age := young(b)
		b.chat = alwaysCalls
		b.search = func(_ int, _ searcher.Request, c net.Conn) {
			time.Sleep(2500 * time.Millisecond)
			reply(c, nothingReply())
		}
		jid := b.askThis(age, seal.OfferSearch, loopQuestion, 100)
		b.serve()
		b.status(jid, websearch.StatusNothingFound, "", 1, loopWritten)
		b.counts(2, 0, 1)
	})
}

// The work can begin again after a search: the embedding fails, the engine falls, the program is killed. No second
// query leaves for it, and the first one stays told.
func TestAFailureAfterASearchSearchesNothingAgain(t *testing.T) {
	t.Run("the embedding fails once", func(t *testing.T) {
		b := newLoopBench(t)
		inner, down := b.m.engine.Endpoint, true
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/embed") {
				if down {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				fmt.Fprint(w, `{"embeddings":[[0.1,0.2,0.3]],"embedding":[0.1,0.2,0.3]}`)
				return
			}
			resp, err := http.Post(inner+r.URL.Path, "application/json", r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		defer front.Close()
		b.m.engine.Endpoint, b.m.engine.EmbedMode, b.m.engine.EmbedModel = front.URL, "api", "embedder"
		b.chat = alwaysCalls
		jid := b.ask(3*time.Second, seal.OfferSearch)
		b.serve()
		down = false
		b.again(jid)
		b.serve()
		a := b.status(jid, websearch.StatusSearched, "", 1, loopWritten)
		b.counts(2, 1, 1) // the usual generation is the probe of the engine after the failure
		if len(a.Rounds) == 1 && a.Rounds[0].Query != b.asked[0].Query {
			t.Errorf("the envelope tells %q, and %q left", a.Rounds[0].Query, b.asked[0].Query)
		}
		if b.m.search.keeps() != 0 {
			t.Error("the answer stays in memory once it is in the journal")
		}
	})
	t.Run("the engine falls while it writes", func(t *testing.T) {
		b := newLoopBench(t)
		down := true
		b.stream = func(w http.ResponseWriter, _ *http.Request, body object) bool {
			if !down || hasTool(body) {
				return false
			}
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		jid := b.ask(3*time.Second, seal.OfferSearch)
		b.serve()
		down = false
		b.again(jid)
		b.serve()
		a := b.status(jid, websearch.StatusFailed, websearch.ReasonEngine, 1, loopPlain)
		if len(b.asked) != 1 || len(a.Rounds) == 1 && a.Rounds[0].Query != b.asked[0].Query {
			t.Errorf("%d queries left, the envelope tells %+v", len(b.asked), a.Rounds)
		}
	})
	t.Run("the program is killed before the journal", func(t *testing.T) {
		b := newLoopBench(t)
		jid := b.ask(3*time.Second, seal.OfferSearch)
		if _, _, _, _, err := b.m.handle(jid, b.request(jid), ""); err != nil { // what it returns is lost
			t.Fatal(err)
		}
		b.restart()
		b.serve()
		b.status(jid, websearch.StatusFailed, websearch.ReasonUnavailable, 0, loopPlain)
		if len(b.asked) != 1 {
			t.Errorf("%d queries left", len(b.asked))
		}
	})
}

// leastTime is what a question with this limit needs from its first search to the end.
func (b *loopBench) leastTime(limit int) time.Duration {
	now := time.Now()
	chat, _ := b.m.engine.NewSearchChat(searchRules(now), loopQuestion, limit)
	c := costsOf(paceOf(&b.m.engine, now), load{size: len(loopQuestion), limit: limit}, chat.Size(), b.m.search.wait)
	return c.search + c.after
}

// restart is the same miner in a new process.
func (b *loopBench) restart() {
	again := &miner{id: "m1", relay: b.m.relay, dir: b.m.dir, sk: b.m.sk, epochAt: time.Now(), done: map[string]bool{}, engine: b.m.engine}
	again.search = newWebSearch(allowed, b.socket, &b.kit)
	again.search.check(context.Background())
	b.m = again
}

// The searches of the last hour are on the disk, with nothing of what was searched.
func TestThePaceOutlivesARestart(t *testing.T) {
	b := newLoopBench(t)
	b.chat = func(_ int, body object) string { return onceThenWrite(0, body) }
	b.ask(3*time.Second, seal.OfferSearch)
	b.serve()
	raw, err := os.ReadFile(filepath.Join(b.m.dir, searchesName))
	if err != nil || strings.Contains(strings.ToLower(string(raw)), "arlen") {
		t.Fatalf("%v: %s", err, raw)
	}
	list := func(n int, at time.Time) []byte {
		past := []pastSearch{}
		for i := range n {
			past = append(past, pastSearch{Job: fmt.Sprint("job", i), Account: loopPayer, At: at.Unix()})
		}
		raw, _ := json.Marshal(past)
		return raw
	}
	for _, c := range []struct {
		name string
		file []byte
		want websearch.Status
	}{
		{"one search", raw, websearch.StatusSearched},
		{"a full hour", list(accountHour, time.Now().Add(-time.Minute)), websearch.StatusFailed},
		{"a full hour that is over", list(accountHour, time.Now().Add(-61*time.Minute)), websearch.StatusSearched},
		{"a damaged file", []byte(`[{"job`), websearch.StatusOff},
	} {
		if err := os.WriteFile(filepath.Join(b.m.dir, searchesName), c.file, 0o600); err != nil {
			t.Fatal(err)
		}
		b.restart()
		jid := b.ask(3*time.Second, seal.OfferSearch)
		b.serve()
		if a := b.answer(jid); a.Status != c.want || c.want == websearch.StatusFailed && a.Reason != websearch.ReasonPace {
			t.Errorf("%s: status %q, reason %q, want %q", c.name, a.Status, a.Reason, c.want)
		}
	}
}

// A search that cannot be noted could be made twice: it is not made.
func TestASearchThatCannotBeNotedIsNotMade(t *testing.T) {
	b := newLoopBench(t)
	b.chat = func(_ int, body object) string { return onceThenWrite(0, body) }
	b.m.search.recall(b.m.dir)
	if err := os.MkdirAll(filepath.Join(b.m.dir, searchesName, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	jid := b.ask(3*time.Second, seal.OfferSearch)
	b.serve()
	b.status(jid, websearch.StatusFailed, websearch.ReasonUnavailable, 0, loopPlain)
	b.counts(1, 1, 0)
	b.restart() // and now the file cannot be read either
	jid = b.ask(3*time.Second, seal.OfferSearch)
	b.serve()
	b.status(jid, websearch.StatusOff, "", 0, loopPlain)
}

// A line about the closed sources that is missing or cannot be read opens none of them again. Only "none" does, or a line
// that this kit knows whole.
func TestAClosedSourceStaysClosed(t *testing.T) {
	const start = "KIT_VERSION=12\n"
	for _, c := range []struct {
		name, line string
		want       []string
	}{
		{"no line", "", []string{"github", "hackernews"}},
		{"a space", "WEB_SEARCH_OFF=github, hackernews\n", []string{"github", "hackernews"}},
		{"nothing", "WEB_SEARCH_OFF=\n", []string{"github", "hackernews"}},
		{"a cut name", "WEB_SEARCH_OFF=wikipedia,gith", []string{"github", "hackernews", "wikipedia"}},
		{"another list", "WEB_SEARCH_OFF=wikipedia\n", []string{"wikipedia"}},
		{"none", "WEB_SEARCH_OFF=none\n", nil},
	} {
		s := newWebSearch(allowed, "nowhere", nil)
		s.heard(start + "WEB_SEARCH_OFF=github,hackernews\n")
		s.heard(start + c.line)
		if got := slices.Sorted(slices.Values(s.request(seal.OfferSearch, "", "").SourcesOff)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q stay closed, want %q", c.name, got, c.want)
		}
	}
	s := newWebSearch(allowed, "nowhere", nil)
	s.heard(start + "WEB_SEARCH_OFF=github,later\n")
	if got := s.request(seal.OfferSearch, "", "").SourcesOff; !slices.Contains(got, "github") {
		t.Errorf("a source of a later kit opens the others: %q", got)
	}
}
