package websearch

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

var testTime = time.Date(2026, 12, 22, 9, 5, 7, 0, time.UTC)

// testRound is a round with these results, or one that found nothing.
func testRound(results ...Result) Round {
	r := Round{Query: "rate of the euro", Kind: KindNews, Lang: "en", At: testTime, Outcome: OutcomeNothingFound, Results: results}
	if len(results) > 0 {
		r.Outcome = OutcomeFound
	}
	return r
}

func failedRound() Round {
	r := testRound()
	r.Outcome = OutcomeFailed
	return r
}

func testPage(address string, road Road, passages ...string) Page {
	return Page{Address: address, At: testTime, Road: road, Received: strings.Repeat("0f", 32), Cleaned: strings.Repeat("a1", 32), Passages: passages}
}

func testEnvelopes() map[string]Envelope {
	one := Result{Number: 1, Title: "Euro", Address: "https://en.wikipedia.org/wiki/Euro", Text: "The euro was at 1.08.\nIt \"moves\" \\ each day <b>&amp;"}
	two := Result{Number: 2, Address: "https://xn--bcher-kva.example/a?b=c&d", Text: "caf\u00e9 \u6771\u4eac \U0001f600"}
	three := Result{Number: 2, Title: "Shop", Address: "https://shop.example/", Text: "640 euros", Via: "bing"}
	web := func(state WebState, r Round, asked ...Asked) Round {
		r.Web, r.Asked = state, asked
		return r
	}
	return map[string]Envelope{
		"web found":              {Answer: "640", Status: StatusSearched, Rounds: []Round{web(WebFound, testRound(one, three), Asked{"brave", WebNothingFound}, Asked{"bing", WebFound})}},
		"web failed":             {Answer: "1.08", Status: StatusSearched, Rounds: []Round{web(WebFailed, testRound(one), Asked{"brave", WebFailed})}},
		"web failed, then none":  {Answer: "?", Status: StatusNothingFound, Rounds: []Round{web(WebFailed, testRound(), Asked{"brave", WebFailed}, Asked{"duckduckgo", WebFailed}), web(WebNothingFound, testRound(), Asked{"bing", WebNothingFound})}},
		"web failed, then empty": {Answer: "?", Status: StatusNothingFound, Rounds: []Round{web(WebNothingFound, testRound(), Asked{"bing", WebFailed}, Asked{"brave", WebNothingFound})}},
		"web found, then empty":  {Answer: "640", Status: StatusSearched, Rounds: []Round{web(WebFound, testRound(one, three), Asked{"bing", WebFound}, Asked{"brave", WebNothingFound})}},
		"engine refused":         {Answer: "?", Status: StatusFailed, Reason: ReasonRefused, Rounds: []Round{web(WebFailed, failedRound(), Asked{"bing", WebFailed})}},
		"pages": {Answer: "1.08", Status: StatusSearched, Rounds: []Round{testRound(one)}, Pages: []Page{
			testPage("https://en.wikipedia.org/wiki/Euro", RoadDisk, "The euro was\nat \"1.08\".", "Since 1999."),
			testPage("https://shop.example/", RoadDirect), testPage("https://shop.example/a?b=c&d", RoadMachine, "640 euros")}},
		"a page without a search": {Answer: "1.08", Status: StatusNotNeeded, Pages: []Page{testPage("https://shop.example/", RoadDirect, "x")}},
		"resting":                 {Answer: "?", Status: StatusFailed, Reason: ReasonResting, Rounds: []Round{web(WebFailed, failedRound())}},
		"searched":                {Answer: "It is 1.08 [1].\n\tBye\u2028\x01\x7f", Status: StatusSearched, Rounds: []Round{testRound(one, two)}},
		"searched twice":          {Answer: "1.08", Status: StatusSearched, Rounds: []Round{testRound(), testRound(one)}},
		"searched after a fail":   {Answer: "1.08", Status: StatusSearched, Rounds: []Round{failedRound(), testRound(one)}},
		"nothing":                 {Answer: "No idea.", Status: StatusNothingFound, Rounds: []Round{testRound(), failedRound()}},
		"not needed":              {Answer: "Four.", Status: StatusNotNeeded},
		"off":                     {Answer: "", Status: StatusOff},
		"failed before":           {Answer: "Perhaps.", Status: StatusFailed, Reason: ReasonFiltered},
		"failed":                  {Answer: "Perhaps.", Status: StatusFailed, Reason: ReasonTimeout, Rounds: []Round{failedRound()}},
	}
}

func mustWrite(t *testing.T, e Envelope) string {
	t.Helper()
	data, err := WriteEnvelope(e)
	if err != nil {
		t.Fatalf("%+v: %v", e, err)
	}
	return string(data)
}

func TestAnEnvelopeComesBackAsItWasWritten(t *testing.T) {
	for name, e := range testEnvelopes() {
		data := mustWrite(t, e)
		got, err := ReadEnvelope([]byte(data))
		if err != nil || !reflect.DeepEqual(got, e) {
			t.Errorf("%s: %+v, %v\nwritten: %s", name, got, err, data)
		}
		if !IsEnvelope([]byte(data)) || strings.Count(data, "\n") != 1 {
			t.Errorf("%s: written as %q", name, data)
		}
	}
	// The hour of another place is written in UTC.
	e := testEnvelopes()["nothing"]
	e.Rounds[0].At = testTime.In(time.FixedZone("", 7200))
	if data := mustWrite(t, e); !strings.Contains(data, `"at":"2026-12-22T09:05:07Z"`) {
		t.Error(data)
	}
}

// The bytes are hashed on the chain, so they are fixed here once: a change of this file is a new first line and a new offer.
func TestTheEnvelopeHasOneWriting(t *testing.T) {
	raw, err := os.ReadFile("testdata/envelopes.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	all := testEnvelopes()
	if len(want) != len(all) {
		t.Fatalf("%d vectors for %d envelopes", len(want), len(all))
	}
	for name, e := range all {
		if got := mustWrite(t, e); got != want[name] {
			t.Errorf("%s:\n%q\nwant\n%q", name, got, want[name])
		}
	}
}

func TestAnyOtherWritingIsRefused(t *testing.T) {
	good := mustWrite(t, testEnvelopes()["searched"])
	failed := mustWrite(t, testEnvelopes()["failed"])
	web := mustWrite(t, testEnvelopes()["web found"])
	refused := mustWrite(t, testEnvelopes()["web failed"])
	resting := mustWrite(t, testEnvelopes()["resting"])
	const two = `[{"engine":"brave","state":"nothing_found"},{"engine":"bing","state":"found"}]`
	pages := mustWrite(t, testEnvelopes()["pages"])
	onePage := pages[strings.Index(pages, `{"address":"https://shop.example/a`) : len(pages)-2]
	for _, c := range []struct{ name, from, old, new string }{
		{"no first line", good, EnvelopeLine + "\n", ""},
		{"another version", good, "answer/v2", "answer/v3"},
		{"two line ends", good, "v2\n", "v2\n\n"},
		{"a carriage return", good, "v2\n", "v2\r\n"},
		{"an unknown field", good, `"status":`, `"source":"x","status":`},
		{"an unknown field in a round", good, `"kind":`, `"engine":"x","kind":`},
		{"an unknown field in a result", good, `"title":`, `"site":"x","title":`},
		{"a key twice", good, `"status":"searched"`, `"status":"off","status":"searched"`},
		{"a key in capitals", good, `"status"`, `"Status"`},
		{"another order", good, `"kind":"news","lang":"en"`, `"lang":"en","kind":"news"`},
		{"a space", good, `,"rounds"`, `, "rounds"`},
		{"an empty reason", good, `,"rounds"`, `,"reason":"","rounds"`},
		{"an unknown reason", failed, `"timeout"`, `"tired"`},
		{"no reason", failed, `"reason":"timeout",`, ``},
		{"an unknown status", good, `"searched"`, `"done"`},
		{"a status against the rounds", good, `"searched"`, `"nothing_found"`},
		{"an unknown kind", good, `"news"`, `"shops"`},
		{"an unknown outcome", good, `"found"`, `"perhaps"`},
		{"an unknown state of the web engines", good, `"web":""`, `"web":"perhaps"`},
		{"no state of the web engines", good, `"web":"",`, ``},
		{"a state in another place", good, `"outcome":"found","web":""`, `"web":"","outcome":"found"`},
		{"no engine", good, `,"via":""`, ``},
		{"an engine that nobody asked", good, `"via":""`, `"via":"bing"`},
		{"an engine in capitals", web, `"brave"`, `"Brave"`},
		{"an engine with a dot", web, `"brave"`, `"bra.ve"`},
		{"an engine with a long name", web, `"brave"`, `"` + strings.Repeat("a", 33) + `"`},
		{"an engine that answered and was not asked", web, `"via":"bing"`, `"via":"duckduckgo"`},
		{"an engine that found nothing and answered", web, `"via":"bing"`, `"via":"brave"`},
		{"an engine asked twice", web, `"engine":"brave"`, `"engine":"bing"`},
		{"three engines asked", web, `"asked":[`, `"asked":[{"engine":"duckduckgo","state":"failed"},`},
		{"an engine without a name", web, `"brave"`, `""`},
		{"an engine by its name alone", web, `{"engine":"brave","state":"nothing_found"}`, `"brave"`},
		{"an engine without a state", web, `"brave","state":"nothing_found"`, `"brave"`},
		{"an engine with an empty state", web, `"state":"nothing_found"`, `"state":""`},
		{"an engine with an unknown state", web, `"state":"nothing_found"`, `"state":"refused"`},
		{"an unknown field in an engine", web, `"engine":"brave",`, `"engine":"brave","count":1,`},
		{"a state before its engine", web, `"engine":"brave","state":"nothing_found"`, `"state":"nothing_found","engine":"brave"`},
		{"engines that answered, none asked", web, two, `[]`},
		{"no list of the engines asked", web, `,"asked":` + two, ``},
		{"a null list of the engines asked", web, two, `null`},
		{"an engine asked when none was wanted", good, `"web":""`, `"web":"","asked":[{"engine":"bing","state":"failed"}]`},
		{"an empty list when none was wanted", good, `"web":""`, `"web":"","asked":[]`},
		{"an empty list when none could be asked", resting, `"web":"failed"`, `"web":"failed","asked":[]`},
		{"the engines asked in another place", web, `"web":"found","asked":` + two, `"asked":` + two + `,"web":"found"`},
		{"failed, and an engine found", refused, `"state":"failed"`, `"state":"found"`},
		{"failed, and an engine had nothing", refused, `"state":"failed"`, `"state":"nothing_found"`},
		{"found, and the engine failed", refused, `"web":"failed"`, `"web":"found"`},
		{"nothing found, and the engine failed", refused, `"web":"failed"`, `"web":"nothing_found"`},
		{"nothing found, and none could be asked", resting, `"web":"failed"`, `"web":"nothing_found"`},
		{"an address not in its own writing", good, `https://en.wikipedia.org/wiki/Euro`, `https://EN.wikipedia.org/wiki/Euro`},
		{"a language of four letters", good, `"en"`, `"engl"`},
		{"an empty list of pages", good, `]}]}`, `]}],"pages":[]}`},
		{"pages before the rounds", pages, `"rounds":`, `"pages":[],"rounds":`},
		{"six pages", pages, `"pages":[`, `"pages":[` + strings.Repeat(onePage+",", 3)},
		{"five passages", pages, `"Since 1999."`, `"a","b","c","d"`},
		{"an empty passage", pages, `"Since 1999."`, `""`},
		{"a passage with an empty line", pages, `"Since 1999."`, `"a\u000a\u000ab"`},
		{"an unknown field in a page", pages, `"road":"disk"`, `"road":"disk","title":"x"`},
		{"an unknown road", pages, `"disk"`, `"proxy"`},
		{"a hash in capitals", pages, `"0f0f`, `"0F0f`},
		{"a short hash", pages, `"0f0f`, `"0f`},
		{"a page without a hash of its text", pages, `"cleaned":"` + strings.Repeat("a1", 32) + `"`, `"cleaned":""`},
		{"a page of the home", pages, `"address":"https://shop.example/"`, `"address":"https://192.168.1.1/"`},
		{"a page not in its own writing", pages, `"address":"https://shop.example/"`, `"address":"https://Shop.example/"`},
		{"a page of the hour zero", pages, `"at":"2026-12-22T09:05:07Z","road"`, `"at":"0001-01-01T00:00:00Z","road"`},
		{"a page without an hour", pages, `"at":"2026-12-22T09:05:07Z","road"`, `"at":"","road"`},
		{"an engine that failed and answered", web, `"web":"found"`, `"web":"failed"`},
		{"a language with a dot", good, `"en"`, `"e."`},
		{"a local hour", good, `07Z"`, `07+00:00"`},
		{"a part of a second", good, `07Z"`, `07.5Z"`},
		{"the hour zero", good, `2026-12-22T09:05:07Z`, `0001-01-01T00:00:00Z`},
		{"a number out of order", good, `"number":2`, `"number":3`},
		{"a number with a point", good, `"number":2`, `"number":2.0`},
		{"an escape that is not needed", good, `Euro"`, `\u0045uro"`},
		{"a half of a character", good, `Euro"`, `\ud800"`},
		{"broken UTF-8", good, `Euro"`, "\xff\""},
		{"a title of two lines", good, `Euro"`, `Eu\u000aro"`},
		{"an address of a machine at home", good, `https://en.wikipedia.org/wiki/Euro`, `https://10.0.0.1/`},
		{"an address with a script", good, `https://en.wikipedia.org/wiki/Euro`, `javascript:alert(1)`},
		{"a list that is null", failed, `"results":[]`, `"results":null`},
		{"bytes after the end", good, `]}]}`, `]}]} `},
		{"a cut end", good, `]}]}`, `]}]`},
	} {
		changed := strings.Replace(c.from, c.old, c.new, 1)
		if changed == c.from {
			t.Fatalf("%s: the case changes nothing", c.name)
		}
		if e, err := ReadEnvelope([]byte(changed)); err != ErrEnvelope || !reflect.DeepEqual(e, Envelope{}) {
			t.Errorf("%s: read as %+v, %v", c.name, e, err)
		}
	}
	for _, s := range []string{"", EnvelopeLine, EnvelopeLine + "\n", EnvelopeLine + "\nnull", EnvelopeLine + "\n{}", "an answer"} {
		if _, err := ReadEnvelope([]byte(s)); !errors.Is(err, ErrEnvelope) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestAnEnvelopeThatDisagreesWithItselfIsNotWritten(t *testing.T) {
	one := Result{Number: 1, Title: "Euro", Address: "https://en.wikipedia.org/wiki/Euro", Text: "x"}
	round := func(change func(*Round)) []Round {
		r := testRound(one)
		r.Results = []Result{one}
		change(&r)
		return []Round{r}
	}
	for name, e := range map[string]Envelope{
		"zero":                         {},
		"searched without a round":     {Status: StatusSearched},
		"nothing without a round":      {Status: StatusNothingFound},
		"not needed with a round":      {Status: StatusNotNeeded, Rounds: []Round{testRound()}},
		"off with a round":             {Status: StatusOff, Rounds: []Round{failedRound()}},
		"off with a reason":            {Status: StatusOff, Reason: ReasonBusy},
		"failed without a reason":      {Status: StatusFailed},
		"failed with results":          {Status: StatusFailed, Reason: ReasonBusy, Rounds: []Round{testRound(one)}},
		"failed and nothing found":     {Status: StatusFailed, Reason: ReasonBusy, Rounds: []Round{testRound()}},
		"searched, nothing found":      {Status: StatusSearched, Rounds: []Round{testRound()}},
		"three rounds":                 {Status: StatusNothingFound, Rounds: []Round{testRound(), testRound(), testRound()}},
		"a search after a found one":   {Status: StatusSearched, Rounds: []Round{testRound(one), testRound()}},
		"broken UTF-8 in the answer":   {Status: StatusOff, Answer: "\xff"},
		"no query":                     {Status: StatusSearched, Rounds: round(func(r *Round) { r.Query = "" })},
		"a long query":                 {Status: StatusSearched, Rounds: round(func(r *Round) { r.Query = strings.Repeat("a", MaxQueryRunes+1) })},
		"a query of two lines":         {Status: StatusSearched, Rounds: round(func(r *Round) { r.Query = "a\nb" })},
		"no hour":                      {Status: StatusSearched, Rounds: round(func(r *Round) { r.At = time.Time{} })},
		"found, without a result":      {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results = nil })},
		"nothing found, and a result":  {Status: StatusNothingFound, Rounds: round(func(r *Round) { r.Outcome = OutcomeNothingFound })},
		"six results":                  {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results = []Result{one, one, one, one, one, one} })},
		"numbers from two":             {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results[0].Number = 2 })},
		"a result without a word":      {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results[0].Title, r.Results[0].Text = "", "" })},
		"a long title":                 {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results[0].Title = strings.Repeat("a", MaxTitleBytes+1) })},
		"a long text":                  {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results[0].Text = strings.Repeat("a", MaxResultBytes) })},
		"an engine asked, none wanted": {Status: StatusSearched, Rounds: round(func(r *Round) { r.Asked = []Asked{{"bing", WebFound}} })},
		"an engine that failed and answered": {Status: StatusSearched, Rounds: round(func(r *Round) {
			r.Web, r.Asked, r.Results[0].Via = WebFound, []Asked{{"brave", WebFound}, {"bing", WebFailed}}, "bing"
		})},
		"an engine without a name":  {Status: StatusSearched, Rounds: round(func(r *Round) { r.Web, r.Asked = WebFound, []Asked{{"", WebFailed}, {"bing", WebFound}} })},
		"an engine without a state": {Status: StatusSearched, Rounds: round(func(r *Round) { r.Web, r.Asked = WebFound, []Asked{{"brave", WebNotAsked}, {"bing", WebFound}} })},
		"an engine asked twice":     {Status: StatusSearched, Rounds: round(func(r *Round) { r.Web, r.Asked = WebFound, []Asked{{"bing", WebFailed}, {"bing", WebFound}} })},
		"three engines asked": {Status: StatusSearched, Rounds: round(func(r *Round) {
			r.Web, r.Asked = WebFound, []Asked{{"bing", WebFailed}, {"brave", WebFailed}, {"duckduckgo", WebFound}}
		})},
		"web found, none asked":   {Status: StatusSearched, Rounds: round(func(r *Round) { r.Web = WebFound })},
		"web nothing, none asked": {Status: StatusSearched, Rounds: round(func(r *Round) { r.Web = WebNothingFound })},
		"a page, search off":      {Status: StatusOff, Pages: []Page{testPage("https://shop.example/", RoadDirect, "x")}},
		"a long passage":          {Status: StatusNotNeeded, Pages: []Page{testPage("https://shop.example/", RoadDirect, strings.Repeat("a", MaxPassageBytes+1))}},
		"six pages":               {Status: StatusNotNeeded, Pages: slices.Repeat([]Page{testPage("https://shop.example/", RoadDirect, "x")}, 6)},
		"five passages":           {Status: StatusNotNeeded, Pages: []Page{testPage("https://shop.example/", RoadDirect, "a", "b", "c", "d", "e")}},
		"an empty line in a text": {Status: StatusSearched, Rounds: round(func(r *Round) { r.Results[0].Text = "a\n\nb" })},
	} {
		if data, err := WriteEnvelope(e); err != ErrEnvelope || data != nil {
			t.Errorf("%s: written as %s", name, data)
		}
	}
}

func TestATextIsNotTakenForAnEnvelope(t *testing.T) {
	for _, same := range []string{"", "Hello", " " + EnvelopeLine + "\n{}", "The line " + EnvelopeLine, "\n" + EnvelopeLine} {
		if got := PlainAnswer(same); got != same || IsEnvelope([]byte(got)) {
			t.Errorf("%q became %q", same, got)
		}
	}
	for _, forged := range []string{mustWrite(t, testEnvelopes()["searched"]), EnvelopeLine, EnvelopeLine + "\n"} {
		if got := PlainAnswer(forged); got != " "+forged || IsEnvelope([]byte(got)) {
			t.Errorf("%q became %q", forged, got)
		}
	}
}

// The engines failed and an open source answered: a reader who is not told takes this for a full search.
func TestAFailureOfTheWebEnginesIsSaid(t *testing.T) {
	one := Result{Number: 1, Title: "Euro", Address: "https://en.wikipedia.org/wiki/Euro", Text: "x"}
	seen := map[string]bool{}
	for _, state := range []WebState{WebNotAsked, WebFound, WebNothingFound, WebFailed} {
		for _, r := range []Round{testRound(one), testRound(), failedRound()} {
			r.Web = state
			if state != WebNotAsked {
				r.Asked = []Asked{{"bing", state}}
			}
			e := Envelope{Answer: "x", Status: StatusOf([]Round{r}), Rounds: []Round{r}}
			if e.Status == StatusFailed {
				e.Reason = ReasonTimeout
			}
			data := mustWrite(t, e)
			got, err := ReadEnvelope([]byte(data))
			if err != nil || got.Rounds[0].Web != state || seen[data] {
				t.Errorf("%q, %s: %+v, %v", state, r.Outcome, got, err)
			}
			seen[data] = true
		}
	}
}

// The gateway counts the failures of each engine: what a round says of them all must come from what it says of each.
func TestTheWebSaysWhatTheEnginesDid(t *testing.T) {
	for _, c := range []struct {
		states []WebState
		want   WebState
	}{
		{nil, WebFailed},
		{[]WebState{WebFailed}, WebFailed},
		{[]WebState{WebFailed, WebFailed}, WebFailed},
		{[]WebState{WebNothingFound, WebFailed}, WebNothingFound},
		{[]WebState{WebFailed, WebNothingFound}, WebNothingFound},
		{[]WebState{WebNothingFound, WebFound}, WebFound},
		{[]WebState{WebFound, WebFailed}, WebFound},
		{[]WebState{WebFound, WebNothingFound}, WebFound},
	} {
		r := testRound()
		for i, s := range c.states {
			r.Asked = append(r.Asked, Asked{[]string{"brave", "bing"}[i], s})
		}
		if got := WebOf(r.Asked); got != c.want {
			t.Errorf("%v: %q, want %q", c.states, got, c.want)
		}
		for _, web := range []WebState{WebNotAsked, WebFound, WebNothingFound, WebFailed} {
			r.Web = web
			// Without an engine asked, a round may also have wanted none.
			accepted := web == c.want || web == WebNotAsked && c.states == nil
			if _, err := WriteEnvelope(Envelope{Status: StatusNothingFound, Rounds: []Round{r}}); (err == nil) != accepted {
				t.Errorf("%v under %q: %v", c.states, web, err)
			}
		}
	}
}

// Three bytes of a list cost a reader more than two hundred, so a list is not read past what an envelope holds.
func TestALongListCostsLittle(t *testing.T) {
	many := strings.Repeat("{},", 1<<18) + "{}"
	for _, body := range []string{`{"answer":"","status":"off","rounds":[` + many + `]}`, `{"answer":"","status":"off","rounds":[{"results":[` + many + `]}]}`,
		`{"answer":"","status":"off","rounds":[],"pages":[` + many + `]}`, `{"answer":"","status":"off","rounds":[],"pages":[{"passages":[` + strings.Repeat(`"",`, 1<<18) + `""]}]}`} {
		data := []byte(EnvelopeLine + "\n" + body)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, err := ReadEnvelope(data); err != ErrEnvelope {
			t.Error(err)
		}
		runtime.ReadMemStats(&after)
		if n := after.TotalAlloc - before.TotalAlloc; n > 8*uint64(len(data)) {
			t.Errorf("%d bytes read cost %d", len(data), n)
		}
	}
}

// The whole way: sealed in its own domain, one changed byte refused, and never read as text.
func TestAnEnvelopeTravelsSealed(t *testing.T) {
	const job = "job1797902728781x516ff8af"
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := seal.PromptOffering(job, miner.PublicKey().Bytes(), "a question", false, seal.OfferSearch)
	if err != nil {
		t.Fatal(err)
	}
	asked := sub.SealedPrompt.Nonce
	aad, err := seal.EnvelopeAAD(job, key, asked)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := seal.AESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	want := testEnvelopes()["searched"]
	nonce := []byte("twelve bytes")
	answer := seal.Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte(mustWrite(t, want)), aad)}
	text, form, err := seal.OpenAnswerForm(job, key, asked, answer)
	if err != nil || form != seal.FormEnvelope {
		t.Fatalf("form %d, %v", form, err)
	}
	if got, err := ReadEnvelope([]byte(text)); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, %v", got, err)
	}
	answer.CT[len(answer.CT)/2] ^= 1
	if _, _, err := seal.OpenAnswerForm(job, key, asked, answer); err == nil {
		t.Fatal("a changed envelope opened")
	}
}

func TestTheLivePiecesHaveTheSameLimits(t *testing.T) {
	if live.MaxQueryRunes != MaxQueryRunes || live.MaxResults != MaxResults {
		t.Errorf("live: %d characters, %d results; here: %d and %d", live.MaxQueryRunes, live.MaxResults, MaxQueryRunes, MaxResults)
	}
}

func FuzzReadEnvelope(f *testing.F) {
	for _, e := range testEnvelopes() {
		data, err := WriteEnvelope(e)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		e, err := ReadEnvelope(data)
		if err != nil {
			return
		}
		if again, err := WriteEnvelope(e); err != nil || string(again) != string(data) {
			t.Fatalf("%q is written again as %q, %v", data, again, err)
		}
	})
}
