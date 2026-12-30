package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Bench of an answer that waits for its reader: the live bench (live_test.go), whose reader goes away and comes back.

// resumeValue is the value that the first event of a live reply gives.
func (r *reader) resumeValue() string {
	r.t.Helper()
	if len(r.events) == 0 {
		r.until("role")
	}
	_, data, _ := strings.Cut(r.events[0], " ")
	var first struct {
		Dendra struct{ Live struct{ Resume string } }
	}
	if err := json.Unmarshal([]byte(data), &first); err != nil || len(first.Dendra.Live.Resume) != 64 {
		r.t.Fatalf("the first event gives no value to take the answer up with: %s", r.events[0])
	}
	return first.Dendra.Live.Resume
}

// resume takes the answer up from an event on, as the page does.
func (b *wordsBench) resume(value string, from int) *reader {
	b.t.Helper()
	return b.stream("/v1/chat/resume", fmt.Sprintf(`{"resume":%q,"from":%d}`, value, from), nil)
}

// A connection that dies at any moment of an answer costs nothing: the reader who comes back gets every event he has not
// seen, as it was first sent, and no other question is asked, counted or paid.
func TestACutAnswerIsTakenUpAgain(t *testing.T) {
	for name, cut := range map[string]string{
		"before the first word": "reasoning", "in the middle of the words": "words", "after the last word": "finish stop",
		"before the end": `tail live {"matches":true}`, "after the end": "done",
	} {
		t.Run(name, func(t *testing.T) {
			back := make(chan bool)
			ready := make(chan *wordsBench, 1)
			b := newWordsBench(t, nil, func(s *scribe) {
				s.status(live.StatusReasoning)
				time.Sleep(100 * time.Millisecond)
				s.write("The quick ")
				if cut == "reasoning" || cut == "words" {
					<-back
				}
				s.write("brown fox ")
				time.Sleep(600 * time.Millisecond)
				s.end()
				s.beside(s.proof(benchSalt))
				(<-ready).commits(s, "The quick brown fox jumps")
				s.answer("The quick brown fox jumps")
			})
			ready <- b
			r := b.question(askWords)
			value := r.resumeValue()
			r.until(cut)
			seen := len(r.events)
			r.leave()
			if cut == "reasoning" || cut == "words" {
				time.Sleep(200 * time.Millisecond) // the gateway sees that the connection is gone
				close(back)
			}
			rest := b.resume(value, seen+1)
			if rest.code != 200 || rest.header.Get("Content-Type") != "text/event-stream" || rest.header.Get("Cache-Control") != "no-cache" {
				t.Fatalf("HTTP %d %v", rest.code, rest.header)
			}
			rest.rest()
			whole := b.resume(value, 1)
			got := whole.rest()
			if want := `role, accepted, reasoning, writing, finish stop, tail live {"matches":true}, done`; got != want || whole.screen != "The quick brown fox jumps" {
				t.Errorf("taken up whole, the reply is\n%s with %q on the screen, want\n%s", got, whole.screen, want)
			}
			if both := append(slices.Clone(r.events[:seen]), rest.events...); !slices.Equal(both, whole.events) {
				t.Errorf("the reader who came back has\n%s\nand the whole reply is\n%s", strings.Join(both, "\n"), strings.Join(whole.events, "\n"))
			}
			for n, event := range whole.events {
				if !strings.HasPrefix(event, fmt.Sprintf("%d ", n+1)) {
					t.Errorf("event %d is %s", n+1, event)
				}
			}
			if !strings.Contains(whole.tail, `"salt":"`+benchSalt) {
				t.Errorf("the proof is not in what comes again: %s", whole.tail)
			}
			if tail := whole.tail; strings.Contains(tail, value) || strings.Contains(tail, "resume") {
				t.Errorf("the last block, which the page keeps, holds the value: %s", tail)
			}
			b.paidOnce()
			b.money("after the payment", b.fee()+openGasPaid+settleGasPaid, 0)
			for _, secret := range []string{value, "quick", benchSalt} {
				if strings.Contains(b.everything(), secret) {
					t.Errorf("the gateway wrote %q", secret)
				}
			}
		})
	}
}

// ask sends one request to the route and gives the whole reply.
func (b *wordsBench) ask(body string) (code int, reply string) {
	b.t.Helper()
	resp, err := b.client.Post(b.url+resumePath, "application/json", strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, fmt.Sprint(resp.Header["Content-Type"], resp.Header["Cache-Control"], string(raw))
}

// Whatever is wrong with a value, the reply is the same: it tells nobody whether there was an answer.
func TestAnAnswerThatIsNotKept(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
	r := b.question(askWords)
	value := r.resumeValue()
	r.rest()
	if code, _ := b.ask(`{"resume":"` + value + `"}`); code != 200 {
		t.Fatalf("HTTP %d for the right value", code)
	}
	last := byte('0')
	if value[63] == last {
		last = '1'
	}
	_, want := b.ask(`{"resume":"` + strings.Repeat("ab", 32) + `"}`)
	if !strings.Contains(want, `"answer_not_kept"`) {
		t.Fatal(want)
	}
	same := func(name, body string) {
		t.Helper()
		if code, got := b.ask(body); code != 404 || got != want {
			t.Errorf("%s: HTTP %d %s, want 404 %s", name, code, got, want)
		}
	}
	for name, wrong := range map[string]string{
		"one bit changed": `"` + value[:63] + string(last) + `"`, "cut": `"` + value[:62] + `"`, "too long": `"` + value + `00"`,
		"no hexadecimal": `"` + strings.Repeat("zz", 32) + `"`, "empty": `""`, "a number": "7", "a list": "[]", "nothing": "null",
	} {
		same(name, `{"resume":`+wrong+`,"from":1}`)
		same(name+", dropped", `{"resume":`+wrong+`,"drop":true}`)
	}
	same("no value", `{}`)

	again := newGateway(b.g.cfg, t.Logf) // a restart, in the same folder
	b.g.keeper = again.keeper
	same("after a restart", `{"resume":"`+value+`"}`)
}

func TestTheFormOfAResumption(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
	r := b.question(askWords)
	value := r.resumeValue()
	r.rest()
	for body, want := range map[string]int{
		"": 400, "7": 400, `{"resume":`: 400, `{"resume":"` + value + `","from":1.5}`: 400, `{"resume":"` + value + `","from":"1"}`: 400,
		`{"resume":"` + value + `","drop":1}`: 400, `{"x":"` + strings.Repeat("x", resumeBody) + `"}`: 413,
	} {
		if code, reply := b.ask(body); code != want {
			t.Errorf("%.40s: HTTP %d %s, want %d", body, code, reply, want)
		}
	}
	resp, err := http.Post(b.url+resumePath, "text/plain", strings.NewReader(`{"resume":"`+value+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body.Close(); resp.StatusCode != 415 {
		t.Errorf("HTTP %d for a body that a page of any site can send", resp.StatusCode)
	}
	for from, events := range map[int]int{-3: len(r.events), 0: len(r.events), 1: len(r.events), 2: len(r.events) - 1, len(r.events): 1, len(r.events) + 1: 0, 1 << 40: 0} {
		back := b.resume(value, from)
		if back.rest(); back.code != 200 || len(back.events) != events {
			t.Errorf("from %d: HTTP %d with %d events, want %d", from, back.code, len(back.events), events)
		}
	}
}

// Two pages take up one answer: the newest has it, and the connection of the one before is closed, whether it is the
// first one, whose question is still at the miner, or one that came back.
func TestTheNewestReaderHasTheAnswer(t *testing.T) {
	finish := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one two ")
		<-finish
		s.answer("one two three")
	})
	first := b.question(askWords)
	value := first.resumeValue()
	first.until("words")
	second := b.resume(value, 1)
	second.until("words")
	if got := first.rest(); strings.Contains(got, "done") || first.broken == nil {
		t.Errorf("the first reader still has %s", got)
	}
	third := b.resume(value, 1)
	third.until("words")
	if got := second.rest(); strings.Contains(got, "done") || second.broken == nil {
		t.Errorf("the second reader still has %s", got)
	}
	close(finish)
	if got := third.rest(); !strings.HasSuffix(got, "done") || third.screen != "one two three" || third.broken != nil {
		t.Errorf("the last reader has %s with %q on the screen", got, third.screen)
	}
	b.paidOnce()
}

// What the gateway took back does not come again, and the reader who had seen it is told.
func TestWhatWasWithdrawnDoesNotComeBack(t *testing.T) {
	for name, c := range map[string]struct {
		miner         func(s *scribe, away func())
		from1, fromHe string // the reply taken up whole, and from the first event that the reader has not seen
		screen        string
	}{
		"an answer that the content check refuses": {func(s *scribe, away func()) {
			s.write("take the vx ")
			away()
			s.answer("take the vx gas and then")
		}, "role, error illegal_content", "error illegal_content", ""},
		"another run": {func(s *scribe, away func()) {
			s.write("take the vx ")
			away()
			s.again()
			s.write("some flowers ")
			time.Sleep(2 * livePace)
			s.answer("some flowers and tea")
		}, `role, restart new_run, writing, finish stop, tail live {"matches":false}, done`, `restart new_run, writing, finish stop, tail live {"matches":false}, done`, "some flowers and tea"},
		"another answer": {func(s *scribe, away func()) {
			s.write("take the vx ")
			away()
			s.answer("some flowers")
		}, `role, restart differs, finish stop, tail live {"matches":false}, done`, `restart differs, finish stop, tail live {"matches":false}, done`, "some flowers"},
	} {
		t.Run(name, func(t *testing.T) {
			left := make(chan bool)
			b := newWordsBench(t, nil, func(s *scribe) { c.miner(s, func() { <-left }) })
			b.g.filter = testFilter(t, true)
			r := b.question(askWords)
			value := r.resumeValue()
			r.until("words")
			seen := len(r.events)
			r.leave()
			close(left)
			b.paidOnce()
			whole := b.resume(value, 1)
			if got := whole.rest(); got != c.from1 || whole.screen != c.screen {
				t.Errorf("the whole reply is %s with %q on the screen, want %s", got, whole.screen, c.from1)
			}
			if all := strings.Join(whole.raw, "\n"); strings.Contains(all, "vx") {
				t.Errorf("withdrawn words came back: %s", all)
			}
			rest := b.resume(value, seen+1)
			if got := rest.rest(); got != c.fromHe || rest.screen != c.screen {
				t.Errorf("the reader who comes back has %s with %q on the screen, want %s", got, rest.screen, c.fromHe)
			}
		})
	}
}

// A question that a miner answers with a search, and one that nobody answers.
func TestOtherRepliesAreTakenUpAgain(t *testing.T) {
	t.Run("a search", func(t *testing.T) {
		left := make(chan bool)
		b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
			s.deliver(s.sealer.Searching("tea in london"))
			<-left
			s.deliver(s.sealer.Reading(3))
			s.write("Drink [tea](https://en.wikipedia.org/wiki/Tea).")
			s.end()
			time.Sleep(2 * livePace)
			s.envelope(searched("Drink [tea](https://en.wikipedia.org/wiki/Tea).", "tea in london", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
		})
		r := b.question(askWords + "," + askSearch)
		value := r.resumeValue()
		r.until("words") // the state of the search
		seen := len(r.events)
		r.leave()
		close(left)
		b.paidOnce()
		whole := b.resume(value, 1)
		whole.rest()
		rest := b.resume(value, seen+1)
		if rest.rest(); !slices.Equal(append(slices.Clone(r.events[:seen]), rest.events...), whole.events) {
			t.Errorf("%q\nthen %q\nis not %q", r.events[:seen], rest.events, whole.events)
		}
		if all := strings.Join(whole.events, "\n"); whole.screen != "Drink [tea](https://en.wikipedia.org/wiki/Tea)." || !strings.Contains(all, `"query":"tea in london"`) || !strings.Contains(whole.tail, `"status":"searched"`) {
			t.Errorf("the search is not whole: %s", all)
		}
	})
	t.Run("an error", func(t *testing.T) {
		b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "1"}, func(s *scribe) { s.write("one two ") })
		r := b.question(askWords)
		value := r.resumeValue()
		r.until("words")
		r.leave()
		b.until("the end of the question", 10*time.Second, func() bool {
			_, _, held, _ := b.g.quota.budgetState()
			return held == 0
		})
		if whole := b.resume(value, 1); whole.rest() != "role, accepted, writing, error no_committee_response" || whole.screen != "one two " {
			t.Errorf("the reply is %q with %q on the screen", whole.seen, whole.screen)
		}
	})
	t.Run("a refused question", func(t *testing.T) {
		b := newWordsBench(t, nil, func(s *scribe) { s.answer("one") })
		b.g.filter = testFilter(t, true)
		r := b.stream("/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"some sarin"}],`+askWords+`}`,
			map[string]string{"X-Dendra-Trial": takeToken(t, b.g, benchClient)})
		if r.rest(); r.code != 403 || b.g.keeper.count() != 0 {
			t.Errorf("HTTP %d, %d replies kept", r.code, b.g.keeper.count())
		}
	})
}

// A reader who stops says so: nothing is kept from that moment on, and the miner is paid all the same.
func TestAReaderWhoStops(t *testing.T) {
	finish := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one two ")
		<-finish
		s.write("three ")
		time.Sleep(time.Second)
		s.answer("one two three four")
	})
	r := b.question(askWords)
	value := r.resumeValue()
	r.until("words")
	r.leave()
	if code, reply := b.ask(`{"resume":"` + value + `","drop":true}`); code != 200 || !strings.Contains(reply, `{"dropped":true}`) {
		t.Errorf("HTTP %d %s", code, reply)
	}
	if n, used := b.g.keeper.count(), b.g.keeper.bytes(); n != 0 || used != 0 {
		t.Errorf("%d replies and %d bytes are still kept", n, used)
	}
	close(finish)
	if code, _ := b.ask(`{"resume":"` + value + `"}`); code != 404 {
		t.Errorf("HTTP %d for an answer that its reader dropped", code)
	}
	b.paidOnce()
	b.until("the end of the reads", 5*time.Second, func() bool {
		before := b.relay.count(live.Route)
		time.Sleep(500 * time.Millisecond)
		return b.relay.count(live.Route) == before
	})
	if n := b.g.keeper.count(); n != 0 {
		t.Errorf("%d replies are kept after the end", n)
	}
}

// The requests of one address are counted while their body comes, apart from the questions.
func TestResumptionsByAddress(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
	from := func(address string) *http.Request {
		r := httptest.NewRequest("POST", resumePath, strings.NewReader(`{"resume":"00"}`))
		r.RemoteAddr = address
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	code := func(address string) int {
		w := httptest.NewRecorder()
		b.g.ServeHTTP(w, from(address))
		return w.Code
	}
	keys, caps := b.g.bodyKeys(from("203.0.113.7:1"))
	for range b.g.cfg.freeMaxInflightIP {
		if !b.g.resumes.take(keys, caps, 1000) {
			t.Fatal("no slot")
		}
	}
	if got := code("203.0.113.7:2"); got != 503 {
		t.Errorf("HTTP %d for an address that has all its slots", got)
	}
	if got := code("203.0.113.8:1"); got != 404 {
		t.Errorf("HTTP %d for another address", got)
	}
	r := b.question(askWords) // from 127.0.0.1
	if r.rest(); r.code != 200 {
		t.Errorf("HTTP %d for a question", r.code)
	}
	b.g.resumes.give(keys)
	for range 3 * b.g.cfg.freeMaxInflightIP { // each gives its slot back
		if got := code("203.0.113.7:2"); got != 404 {
			t.Errorf("HTTP %d after the end of a request", got)
		}
	}
	if !b.g.resumes.take([]string{"all"}, []int{1000}, 1000) {
		t.Fatal("no slot")
	}
	for range 4*b.g.cfg.freeMaxInflight - b.g.cfg.freeMaxInflightIP {
		b.g.resumes.take([]string{"all"}, []int{1000}, 1000)
	}
	if got := code("203.0.113.9:1"); got != 503 {
		t.Errorf("HTTP %d with every slot taken", got)
	}
}

func (k *replyKeeper) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.kept)
}

func (k *replyKeeper) bytes() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.used
}

// keep is one reply of a keeper whose events take these bytes.
func keep(t *testing.T, k *replyKeeper, room int, events ...string) (*keptReply, string) {
	t.Helper()
	r, value := k.open(room, func() {})
	for _, event := range events {
		if r != nil && !k.add(r, []byte(event)) {
			t.Fatalf("%q is not kept", event)
		}
	}
	return r, value
}

// Two pages have the answer, and its reader stops on one of them: the other one is cut at once, and does not take that for
// the end of the answer.
func TestAReaderWhoseAnswerIsDropped(t *testing.T) {
	finish := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one two ")
		<-finish
		s.answer("one two three")
	})
	first := b.question(askWords)
	value := first.resumeValue()
	first.until("words")
	second := b.resume(value, 1)
	second.until("words")
	if code, reply := b.ask(`{"resume":"` + value + `","drop":true}`); code != 200 {
		t.Fatalf("HTTP %d %s", code, reply)
	}
	for ok := true; ok; {
		_, ok = second.see(liveBeat / 2)
	}
	if got := second.rest(); strings.Contains(got, "done") || second.broken == nil {
		t.Errorf("the other page has %s, and nothing says that it was cut", got)
	}
	close(finish)
	b.paidOnce()
}

func TestTheRoomForAnswers(t *testing.T) {
	kept := func(k *replyKeeper, value string) bool { r, _ := k.find(value); return r != nil }
	t.Run("bytes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			k := newReplyKeeper()
			k.maxBytes = 3000
			r1, running := keep(t, k, 1000, "one")
			r2, old := keep(t, k, 1000, strings.Repeat("x", 800))
			r3, recent := keep(t, k, 1000, strings.Repeat("x", 800))
			if r4, _ := keep(t, k, 1000); r4 != nil || !kept(k, running) || !kept(k, old) || !kept(k, recent) {
				t.Fatal("a reply that is being written made room for another")
			}
			k.end(r3)
			time.Sleep(time.Second)
			k.end(r2) // it began first, and is over last
			if want := 1000 + 2*(800+16+keptEvent); k.bytes() != want {
				t.Errorf("%d bytes are counted, want %d", k.bytes(), want)
			}
			r4, _ := keep(t, k, 1000)
			if r4 == nil || kept(k, recent) || !kept(k, old) || !kept(k, running) {
				t.Error("the reply that has been over for longest does not go first, or not alone")
			}
			r5, _ := keep(t, k, 1000)
			if r5 == nil || kept(k, old) || !kept(k, running) {
				t.Error("the next one does not go")
			}
			if r6, _ := keep(t, k, 2001); r6 != nil || k.count() != 3 {
				t.Error("a reply that has no room is kept")
			}
			for _, r := range []*keptReply{r1, r4, r5} {
				k.end(r)
			}
			time.Sleep(keptFor + time.Second)
			if k.count() != 0 || k.bytes() != 0 {
				t.Errorf("%d replies and %d bytes at the end", k.count(), k.bytes())
			}
		})
	})
	t.Run("a room that cannot be made drops nothing", func(t *testing.T) {
		k := newReplyKeeper()
		k.maxBytes = 3000
		keep(t, k, 2000)
		over, value := keep(t, k, 1000, "one")
		k.end(over)
		if r, _ := keep(t, k, 1001); r != nil || !kept(k, value) {
			t.Error("an answer was dropped for nothing")
		}
	})
	t.Run("replies", func(t *testing.T) {
		k := newReplyKeeper()
		k.maxReplies = 2
		first, value := keep(t, k, 10)
		keep(t, k, 10)
		if r, _ := keep(t, k, 10); r != nil {
			t.Error("a third reply is kept")
		}
		k.end(first)
		if r, _ := keep(t, k, 10); r == nil || kept(k, value) || k.count() != 2 {
			t.Error("the one that is over does not make room")
		}
	})
	t.Run("one reply", func(t *testing.T) {
		k := newReplyKeeper()
		r, value := keep(t, k, 2*(3+16+keptEvent), "one", "two")
		if k.add(r, nil) || kept(k, value) || k.bytes() != 0 || k.add(r, []byte("four")) {
			t.Error("a reply is longer than its room")
		}
	})
	if k := newReplyKeeper(); k.maxBytes != 64<<20 || k.maxReplies != keptReplies || k.keepFor != 15*time.Minute {
		t.Errorf("%d bytes, %d replies, %s", k.maxBytes, k.maxReplies, k.keepFor)
	}
}

// A reply too long to be kept, or without room, still reaches the reader who stays, and no value is given for nothing.
func TestAReplyThatIsNotKept(t *testing.T) {
	long := strings.Repeat("words and words ", 40000)
	b := newWordsBench(t, nil, func(s *scribe) { s.answer(long) })
	r := b.question(askWords)
	value := r.resumeValue()
	if got := r.rest(); !strings.HasSuffix(got, "done") || r.screen != long {
		t.Errorf("the reply is %s with %d bytes on the screen", got, len(r.screen))
	}
	if code, _ := b.ask(`{"resume":"` + value + `"}`); code != 404 || b.g.keeper.bytes() != 0 {
		t.Errorf("HTTP %d for a reply longer than its room, %d bytes kept", code, b.g.keeper.bytes())
	}

	b = newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
	b.g.keeper.maxBytes = 1000
	r = b.question(askWords)
	if got := r.rest(); got != "role, accepted, finish stop, tail replayed, done" || strings.Contains(strings.Join(r.raw, ""), "resume") {
		t.Errorf("without room, the reply is %s\n%s", got, r.raw[0])
	}
}

// The words that the miner writes while nobody reads are kept as they come, long before the answer.
func TestTheWordsGoOnWithoutTheirReader(t *testing.T) {
	left, finish := make(chan bool), make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one ")
		<-left
		for _, word := range []string{"two ", "three ", "four ", "five "} {
			s.write(word)
			time.Sleep(livePace + 100*time.Millisecond)
		}
		<-finish
		s.answer("one two three four five six")
	})
	r := b.question(askWords)
	value := r.resumeValue()
	r.until("words")
	r.leave()
	time.Sleep(200 * time.Millisecond)
	close(left)
	time.Sleep(5 * livePace)
	back := b.resume(value, 1)
	for back.screen != "one two three four five " {
		back.until("words")
	}
	close(finish)
	if back.rest(); back.screen != "one two three four five six" {
		t.Errorf("the screen ends with %q", back.screen)
	}
}

// The room of a reply holds the longest one that a question may ask for, one word to an event.
func TestTheRoomOfTheLongestReply(t *testing.T) {
	for _, tokens := range []int64{1, 256, 2048} {
		g := &gateway{cfg: &config{}, logf: func(string, ...any) {}, keeper: newReplyKeeper()}
		l := g.liveReplyFor(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), json.RawMessage(`"live"`), tokens)
		l.begin("a-model-with-a-rather-long-name-70b-instruct")
		for range tokens {
			l.words(chunkDelta{Content: " word"}, nil)
		}
		l.finish(strings.Repeat(" word", int(tokens)), "stop", usage{}, &dendraMeta{ServedAs: map[string]any{"sources": strings.Repeat("x", 32<<10)}})
		if l.kept == nil {
			t.Errorf("%d tokens do not fit in %d bytes", tokens, keptRoom(l.limit))
		}
		l.close()
	}
}

// The memory of the gateway alone does not hold an answer that is over: neither its words, nor the value, nor its key.
func TestAKeptAnswerIsSealed(t *testing.T) {
	k := newReplyKeeper()
	r, value := keep(t, k, 1000, "the same words", "the same words")
	if sha := sha256.Sum256(must(hex.DecodeString(value))); k.kept[sha] != r {
		t.Error("the reply is not found by the hash of its value")
	}
	if bytes.Equal(r.events[0], r.events[1]) {
		t.Error("two events are sealed under the same number")
	}
	_, other := keep(t, k, 1000, "the same words")
	_, key := k.find(other)
	if _, err := key.Open(nil, keptNonce(1), r.events[0], nil); err == nil {
		t.Error("the value of another reply opens this one")
	}
	k.end(r)
	if r.key != nil {
		t.Error("the gateway keeps the key of a reply that is over")
	}
	raw := must(hex.DecodeString(value))
	for _, part := range append(slices.Clone(r.events), r.id[:]) {
		if bytes.Contains(part, []byte("words")) || bytes.Contains(part, raw) {
			t.Error("the words or the value are in the memory")
		}
	}
	found, key := k.find(value)
	if text, err := key.Open(nil, keptNonce(2), found.events[1], nil); err != nil || string(text) != "the same words" {
		t.Errorf("%q %v", text, err)
	}
	for _, wrong := range []string{"", "zz", value[:62], other[:63]} {
		if found, key := k.find(wrong); found != nil || key == nil {
			t.Errorf("%q does not cost the work of a value", wrong)
		}
	}
	k.drop(r)
	if r.events != nil || k.bytes() != 1000 {
		t.Errorf("%d events and %d bytes after the drop of one of two", len(r.events), k.bytes())
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// A quarter of an hour after its end, and not after its beginning, an answer is gone. Until then a reader who waits gets a
// line often enough for a proxy to leave the connection open.
func TestAKeptAnswerExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gateway{cfg: &config{freeBudget: true, freeMaxInflight: 8, freeMaxInflightIP: 2}, logf: t.Logf, keeper: newReplyKeeper(), resumes: &bodySlots{}}
		ask := func(value string) (code int, body string) {
			r := httptest.NewRequest("POST", resumePath, strings.NewReader(`{"resume":"`+value+`"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			return w.Code, w.Body.String()
		}
		reply, value := keep(t, g.keeper, 1000, `"one"`)
		_, wrong := ask("")
		waiting := make(chan string)
		go func() { _, body := ask(value); waiting <- body }()
		time.Sleep(20*time.Minute + time.Second)
		g.keeper.end(reply)
		if body := <-waiting; !strings.HasPrefix(body, "id: 1\ndata: \"one\"\n\n:") || strings.Count(body, liveComment) != 80 {
			t.Errorf("a reader waited 20 minutes with %d signs of life: %.80s", strings.Count(body, liveComment), body)
		}
		time.Sleep(keptFor - time.Second)
		if code, body := ask(value); code != 200 || body != "id: 1\ndata: \"one\"\n\n" {
			t.Errorf("one second before the end: HTTP %d %s", code, body)
		}
		time.Sleep(2 * time.Second)
		if code, body := ask(value); code != 404 || body != wrong || g.keeper.bytes() != 0 {
			t.Errorf("after the end: HTTP %d %s, %d bytes kept", code, body, g.keeper.bytes())
		}
	})
}

// 200 readers lose their connection at the same moment, in the middle of the words, and come back together from one address.
func TestTwoHundredReadersComeBack(t *testing.T) {
	const readers = 200
	g := keptGateway()
	finish := make(chan bool)
	b := &wordsBench{settleBench: &settleBench{t: t}, client: &http.Client{Transport: &http.Transport{}}}
	b.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ask" {
			g.ServeHTTP(w, r)
			return
		}
		l := g.liveReplyFor(w, r, json.RawMessage(`"live"`), 256)
		defer l.close()
		l.begin("")
		l.take(textPiece("one "))
		<-finish
		l.finish("one two", "stop", usage{}, &dendraMeta{ServedAs: map[string]any{}})
	})
	all := make([]*reader, readers)
	for i := range all {
		all[i] = b.stream("/ask", "", nil)
		all[i].until("words")
	}
	for _, r := range all {
		r.leave()
	}
	var back sync.WaitGroup
	values := map[string]bool{}
	for _, r := range all {
		value, seen := r.resumeValue(), len(r.events)
		values[value] = true
		back.Go(func() {
			for {
				again := b.resume(value, seen+1)
				if again.code == 503 {
					again.leave()
					time.Sleep(20 * time.Millisecond)
					continue
				}
				if again.rest(); again.code != 200 || again.screen != "two" || again.seen[len(again.seen)-1] != "done" {
					t.Errorf("HTTP %d, %q", again.code, again.seen)
				}
				return
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(finish)
	back.Wait()
	if len(values) != readers || g.keeper.count() != readers || g.keeper.bytes() > keptBytes {
		t.Errorf("%d values, %d replies, %d bytes", len(values), g.keeper.count(), g.keeper.bytes())
	}
}

// keptGateway is a gateway that serves the replies a case keeps by hand.
func keptGateway() *gateway {
	return &gateway{cfg: &config{freeBudget: true, freeMaxInflight: 8, freeMaxInflightIP: 2}, logf: func(string, ...any) {}, keeper: newReplyKeeper(), resumes: &bodySlots{}}
}

// line is a connection of its own to a server, on which a case writes its requests by hand.
type line struct {
	t *testing.T
	net.Conn
	in *bufio.Reader
}

func dial(t *testing.T, url string) line {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return line{t, c, bufio.NewReader(c)}
}

// post sends one request, whose body may be announced longer than it is.
func (l line) post(path, headers, body string, length int) {
	l.t.Helper()
	if _, err := fmt.Fprintf(l, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n%sContent-Length: %d\r\n\r\n%s", path, headers, length, body); err != nil {
		l.t.Fatal(err)
	}
}

func (l line) reply() (code int, body string) {
	l.t.Helper()
	l.SetReadDeadline(time.Now().Add(20 * time.Second))
	resp, err := http.ReadResponse(l.in, nil)
	if err != nil {
		l.t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		l.t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

// wantClosed checks that the server closes the connection, long before a front would.
func (l line) wantClosed(when string) {
	l.t.Helper()
	l.SetReadDeadline(time.Now().Add(5 * time.Second))
	if rest, err := l.in.ReadByte(); err != io.EOF {
		l.t.Errorf("%s, the connection stays open: %q %v", when, rest, err)
	}
}

// released waits until nothing holds a value any more.
func released[T any](b *wordsBench, what string, held weak.Pointer[T]) {
	b.t.Helper()
	b.until("the release of "+what, 10*time.Second, func() bool { runtime.GC(); return held.Value() == nil })
}

// The payment of an answer comes after it, sometimes long after. Nothing of the reply waits for it in the memory: the bench
// puts a mark in the context of each request, which each part of its reply holds.
func TestAReplyIsLetGoBeforeItsPayment(t *testing.T) {
	type mark struct{ _ [64]byte }
	type markKey struct{}
	for name, after := range map[string]func(b *wordsBench, value string){
		"after its end": func(*wordsBench, string) {},
		"after a drop": func(b *wordsBench, value string) {
			if code, _ := b.ask(`{"resume":"` + value + `","drop":true}`); code != 200 {
				b.t.Errorf("HTTP %d for the drop", code)
			}
		},
		"after it was taken up again": func(b *wordsBench, value string) {
			if back := b.resume(value, 1); !strings.HasSuffix(back.rest(), "done") {
				b.t.Errorf("taken up again, the reply is %q", back.seen)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWordsBench(t, nil, func(s *scribe) {
				s.write("The quick ")
				time.Sleep(2 * livePace)
				s.answer("The quick brown fox")
			})
			marks := make(chan weak.Pointer[mark], 2)
			b.serve(func(w http.ResponseWriter, r *http.Request) {
				m := new(mark)
				marks <- weak.Make(m)
				b.g.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), markKey{}, m)))
			})
			b.unset("commit") // the miner's commit is late
			r := b.question(askWords)
			value := r.resumeValue()
			if got := r.rest(); !strings.HasSuffix(got, "done") {
				t.Fatal(got)
			}
			after(b, value)
			for len(marks) > 0 {
				released(b, "a reply", <-marks)
			}
			if b.lines("paid") != 0 || b.g.settlements.running() != 1 {
				t.Errorf("the bench measures nothing: %d payment(s) made, %d to come", b.lines("paid"), b.g.settlements.running())
			}
			b.set("commit", "")
			b.paidOnce()
			b.money("after the payment", b.fee()+openGasPaid+settleGasPaid, 0)
		})
	}
	t.Run("a search, after its expiry", func(t *testing.T) {
		const text = "Drink [tea](https://en.wikipedia.org/wiki/Tea)."
		b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
			s.envelope(searched(text, "tea in london", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
		})
		b.g.keeper.keepFor = 100 * time.Millisecond
		b.unset("commit")
		reply, search, envelope := func() (weak.Pointer[liveReply], weak.Pointer[searchAsk], weak.Pointer[websearch.Envelope]) {
			l := b.g.liveReplyFor(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), json.RawMessage(`"live"`), 32) // as handler.go::handlePost does
			defer l.close()
			l.search = b.g.readSearch(json.RawMessage(`{}`), "visitor", "credential")
			answer, out := l.search.with(l.with(b.g)).runFree([]chatMessage{{rawContent: json.RawMessage(`"hi"`)}}, "auto", "visitor", "credential", 32)
			if answer != text || out.fail != nil || l.search.envelope == nil || l.kept == nil {
				t.Fatalf("%q %+v", answer, out)
			}
			return weak.Make(l), weak.Make(l.search), weak.Make(l.search.envelope)
		}()
		b.until("the expiry", 5*time.Second, func() bool { return b.g.keeper.count() == 0 })
		released(b, "the reply", reply)
		released(b, "the search", search)
		released(b, "its answer and its sources", envelope)
		if b.lines("paid") != 0 || b.g.settlements.running() != 1 {
			t.Errorf("the bench measures nothing: %d payment(s) made, %d to come", b.lines("paid"), b.g.settlements.running())
		}
		b.set("commit", "")
		b.paidOnce()
	})
}

// A server keeps the last bytes of an idle connection: the value in what it read, the words in what it wrote. So the
// connection of a live reply ends with it. One that gave no words serves again.
func TestTheConnectionOfAReplyEndsWithIt(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
	first := dial(t, b.url)
	question := `{"model":"auto","messages":[{"role":"user","content":"hi"}],` + askWords + `}`
	first.post("/v1/chat/completions", "X-Dendra-Trial: "+takeToken(t, b.g, benchClient)+"\r\n", question, len(question))
	code, reply := first.reply()
	if code != 200 || !strings.HasSuffix(reply, "data: [DONE]\n\n") {
		t.Fatalf("HTTP %d %s", code, reply)
	}
	first.wantClosed("after a live reply")
	_, rest, _ := strings.Cut(reply, `"resume":"`)
	ask := `{"resume":"` + rest[:64] + `"}`

	again := dial(t, b.url)
	for range 2 {
		again.post(resumePath, "", `{"resume":"00"}`, 15)
		if code, reply := again.reply(); code != 404 {
			t.Fatalf("HTTP %d %s", code, reply)
		}
	}
	again.post(resumePath, "", ask, len(ask))
	if code, whole := again.reply(); code != 200 || whole != reply {
		t.Errorf("HTTP %d, taken up again the reply is\n%s\nand it was\n%s", code, whole, reply)
	}
	again.wantClosed("after a reply taken up again")
}

// A finished answer that is taken up again cuts nobody: the reader who had it may be at his next question, through a front
// that has one connection to the gateway.
func TestTheNextQuestionIsNotCut(t *testing.T) {
	finish := make(chan bool)
	var asked atomic.Int32
	b := newWordsBench(t, nil, func(s *scribe) {
		if asked.Add(1) == 1 {
			s.answer("one two")
			return
		}
		s.write("three ")
		<-finish
		s.answer("three four")
	})
	b.client = &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
	first := b.question(askWords)
	value := first.resumeValue()
	first.rest()
	b.paidOnce()
	next := b.question(askWords)
	next.until("words")
	b.client = &http.Client{Transport: &http.Transport{}}
	if got := b.resume(value, 1).rest(); !strings.HasSuffix(got, "done") {
		t.Errorf("the first answer is %s", got)
	}
	time.Sleep(200 * time.Millisecond)
	close(finish)
	if got := next.rest(); !strings.HasSuffix(got, "done") || next.screen != "three four" || next.broken != nil {
		t.Errorf("the next question has %s, %v", got, next.broken)
	}
}

// The server of main.go gives each request its connection, without which the older reader would stay.
func TestTheServerClosesTheOlderReader(t *testing.T) {
	finish := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one ")
		<-finish
		s.answer("one two")
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, over := &http.Server{}, make(chan bool)
	go func() { defer close(over); b.g.serveGateway(server, listener) }()
	defer func() { server.Close(); <-over }()
	b.url = "http://" + listener.Addr().String()
	first := b.question(askWords)
	value := first.resumeValue()
	first.until("words")
	second := b.resume(value, 1)
	second.until("words")
	if got := first.rest(); strings.Contains(got, "done") || first.broken == nil {
		t.Errorf("the first reader still has %s", got)
	}
	close(finish)
	if got := second.rest(); !strings.HasSuffix(got, "done") || second.screen != "one two" {
		t.Errorf("the second reader has %s", got)
	}
	b.paidOnce()
}

// The older reader may be stuck in a line that he does not take. His request ends all the same, and at once.
func TestAReaderWhoTakesNothingLeavesHisPlace(t *testing.T) {
	g := keptGateway()
	var stuck sync.WaitGroup
	b := &wordsBench{settleBench: &settleBench{t: t}, client: &http.Client{Transport: &http.Transport{}}}
	b.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Stuck") != "" {
			defer stuck.Done()
		}
		g.ServeHTTP(w, r)
	})
	const events = 256
	reply, value := g.keeper.open(keptBytes, func() {})
	for range events {
		g.keeper.add(reply, []byte(`"`+strings.Repeat("x", 64<<10)+`"`)) // together, more than a connection holds
	}
	g.keeper.end(reply)
	ask := `{"resume":"` + value + `"}`
	stuck.Add(1)
	older := dial(t, b.url)
	older.Conn.(*net.TCPConn).SetReadBuffer(4096)
	older.post(resumePath, "X-Stuck: 1\r\n", ask, len(ask))
	time.Sleep(time.Second)
	left := make(chan time.Time, 1)
	go func() { stuck.Wait(); left <- time.Now() }()
	select {
	case <-left:
		t.Fatal("the bench measures nothing: the reader is not stuck")
	default:
	}
	taken := time.Now()
	newer := dial(t, b.url)
	newer.post(resumePath, "", ask, len(ask))
	if code, whole := newer.reply(); code != 200 || strings.Count(whole, "\ndata: ") != events {
		t.Errorf("HTTP %d with %d events for the newer reader", code, strings.Count(whole, "\ndata: "))
	}
	if late := (<-left).Sub(taken); late > liveStall/3 {
		t.Errorf("the older reader kept his place for %s", late)
	}
}

// Whoever sends a request and never ends it keeps nobody from his answer, from the same address or from another.
func TestHalfSentRequestsHoldNobodyBack(t *testing.T) {
	g := keptGateway()
	g.cfg.trustProxy = true
	var begun atomic.Int32
	b := &wordsBench{settleBench: &settleBench{t: t}, client: &http.Client{Transport: &http.Transport{}}}
	b.serve(func(w http.ResponseWriter, r *http.Request) {
		begun.Add(1)
		g.ServeHTTP(w, r)
	})
	reply, value := keep(t, g.keeper, 1000, `"one"`)
	g.keeper.end(reply)
	most := 4 * g.cfg.freeMaxInflight
	for n := range most {
		dial(t, b.url).post(resumePath, fmt.Sprintf("X-Forwarded-For: 203.0.113.%d\r\n", 1+n/g.cfg.freeMaxInflightIP), "{", 100)
	}
	b.until("the half-sent requests", 5*time.Second, func() bool { return int(begun.Load()) == most })
	time.Sleep(200 * time.Millisecond)
	ask := `{"resume":"` + value + `"}`
	for _, address := range []string{"203.0.113.1", "203.0.113.200"} {
		owner := dial(t, b.url)
		owner.post(resumePath, "X-Forwarded-For: "+address+"\r\n", ask, len(ask))
		if code, body := owner.reply(); code != 200 || !strings.Contains(body, `data: "one"`) {
			t.Errorf("from %s: HTTP %d %s", address, code, body)
		}
	}
}

// A page of another origin than the gateway's reads the reply of its question, and must be able to read the rest.
func TestAnotherOriginTakesTheAnswerUpAgain(t *testing.T) {
	const origin = "https://chat.example"
	b := newWordsBench(t, map[string]string{"DENDRA_CORS_ORIGIN": origin}, func(s *scribe) { s.answer("one two") })
	r := b.question(askWords)
	value := r.resumeValue()
	r.rest()
	back := b.resume(value, 1)
	back.rest()
	for name, header := range map[string]http.Header{"the reply": r.header, "the reply taken up again": back.header} {
		if got := header.Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("%s is for the origin %q, want %q", name, got, origin)
		}
	}
}

// A connection can die between two lines of an event, or inside one. The page takes a number together with the data line
// below it, once this line is whole, and asks for the next one: it then has every event once, wherever the cut was.
func TestACutAtAnyByteLosesNothing(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) {
		s.answer("The na\u00efve fox jumps over \u4f60\u597d " + strings.Repeat("the lazy dog ", 12))
	})
	r := b.question(askWords)
	value := r.resumeValue()
	r.rest()
	from := func(number int) string {
		_, reply := b.ask(fmt.Sprintf(`{"resume":%q,"from":%d}`, value, number))
		_, events, _ := strings.Cut(reply, "id: ") // without the headers that ask gives
		return "id: " + events
	}
	take := func(stream string) (events []string, last int) {
		number := 0
		for _, line := range strings.SplitAfter(stream, "\n") {
			text, whole := strings.CutSuffix(line, "\n")
			if n, ok := strings.CutPrefix(text, "id: "); ok && whole {
				number, _ = strconv.Atoi(n)
			}
			if data, ok := strings.CutPrefix(text, "data: "); ok && whole {
				events, last = append(events, data), number
			}
		}
		return events, last
	}
	whole := from(1)
	want, count := take(whole)
	if count != len(r.events) || count < 5 {
		t.Fatalf("%d events, and the reader had %d", count, len(r.events))
	}
	rests := map[int][]string{}
	for at := range len(whole) + 1 {
		had, last := take(whole[:at])
		if _, known := rests[last]; !known {
			rests[last], _ = take(from(last + 1))
		}
		if got := append(had, rests[last]...); !slices.Equal(got, want) {
			t.Fatalf("cut after %q, the page has %d events, want %d", whole[max(0, at-30):at], len(got), len(want))
		}
	}
}

// A number that no event has yet is the next one: the reader is told all that follows, and the end.
func TestANumberPastTheNextEvent(t *testing.T) {
	finish := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one ")
		<-finish
		s.answer("one two three")
	})
	r := b.question(askWords)
	value := r.resumeValue()
	r.until("words")
	seen := len(r.events)
	back := b.resume(value, 1000)
	r.rest() // cut: the place is taken
	close(finish)
	if got := back.rest(); !strings.HasSuffix(got, "done") || back.screen != "two three" || !strings.HasPrefix(back.events[0], fmt.Sprintf("%d ", seen+1)) {
		t.Errorf("the reply is %s with %q on the screen: %q", got, back.screen, back.events)
	}
}
