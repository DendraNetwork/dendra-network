package searcher

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

const (
	digestA = "sha256:2b47da01dfc34514f5ccd2f1e20e0577393ab357647e1aeeef3154b8b34275e7"
	digestB = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
)

// recorded is what the pinned search tool answered on 22 December 2026 to engines that stood in for the real ones, with made-up
// text. A name is what the engine did and the page that was asked. "config" keeps only the parts that say something of the kit.
var recorded = func() (out map[string]json.RawMessage) {
	b, err := os.ReadFile(filepath.Join("testdata", "search-tool.json"))
	if err != nil || json.Unmarshal(b, &out) != nil {
		panic("testdata/search-tool.json cannot be read")
	}
	return out
}()

// sent is one search that the tool was asked for.
type sent struct {
	form   url.Values
	header http.Header
	let    string // the engine that the door had open at that moment
	lines  int    // receipts on disk at that moment
}

// web is a world with a search tool, and with the socket of a door that opens the engines and counts what passes.
type web struct {
	*world
	config string               // of the tool
	says   map[string]string    // a page of an engine, and what the tool answers: a name of recorded, or a whole answer
	handle http.HandlerFunc     // in the place of the two others
	passed map[string][2]string // of an engine: "up" and "cut" of the door's last line, 3000 and no when absent
	conns  map[string]int       // of an engine: "connections" of that line, 1 when absent
	no     bool                 // the door opens nothing
	mute   bool                 // it ends a lease without its last line
	ending func()               // called when a lease ends, before that line

	open  string // the engine that is open now
	lets  []string
	asked []sent
	tool  net.Listener
	jobs  int
}

func newWeb(t *testing.T) *web {
	t.Helper()
	w := &web{world: newWorld(t), config: string(recorded["config"]), says: map[string]string{}, passed: map[string][2]string{}, conns: map[string]int{}}
	w.o.ToolImage = "ghcr.io/searxng/searxng@" + digestA
	w.start()
	if err := os.Mkdir(filepath.Dir(w.o.Tool), 0o755); err != nil {
		t.Fatal(err)
	}
	w.run()
	lease, err := net.Listen("unix", w.o.Lease)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	go func() { _ = searchdoor.Serve(lease, callers, w.let) }()
	return w
}

// run starts the tool. Closing w.tool stops it.
func (w *web) run() {
	w.Helper()
	l, err := net.Listen("unix", w.o.Tool)
	if err != nil {
		w.Fatal(err)
	}
	w.tool = l
	w.Cleanup(func() { l.Close() })
	go func() { _ = http.Serve(l, http.HandlerFunc(w.answer)) }()
}

func (w *web) let(c net.Conn) {
	defer c.Close()
	line, _ := bufio.NewReader(c).ReadString('\n')
	host := strings.TrimSpace(strings.TrimPrefix(line, "LET "))
	w.mu.Lock()
	no := w.no || w.open != ""
	if !no {
		w.open, w.lets = host, append(w.lets, host)
	}
	passed, ok := w.passed[host]
	conns, mute, ending := max(1, w.conns[host]), w.mute, w.ending
	w.mu.Unlock()
	if no {
		_, _ = io.WriteString(c, "NO\n")
		return
	}
	_, _ = io.WriteString(c, "OK\n")
	_, _ = c.Read(make([]byte, 1))
	w.mu.Lock()
	w.open = ""
	w.mu.Unlock()
	if !ok {
		passed = [2]string{"3000", "no"}
	}
	if ending != nil {
		ending()
	}
	if !mute {
		fmt.Fprintf(c, "END up=%s down=48211 connections=%d cut=%s\n", passed[0], conns, passed[1])
	}
}

func (w *web) answer(rw http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.mu.Lock()
	config, handle := w.config, w.handle
	body := w.says[r.PostForm.Get("engines")]
	if r.URL.Path == "/search" {
		w.asked = append(w.asked, sent{r.PostForm, r.Header, w.open, len(w.receipts())})
	}
	w.mu.Unlock()
	if r.URL.Path == "/config" && config != "" {
		_, _ = io.WriteString(rw, config)
		return
	}
	if handle != nil {
		handle(rw, r)
		return
	}
	if b, ok := recorded[body]; ok {
		body = string(b)
	} else if body == "" {
		body = string(recorded[strings.NewReplacer(" ", "-", ".", "-").Replace(r.PostForm.Get("engines"))])
	}
	_, _ = io.WriteString(rw, body)
}

func (w *web) receipts() (lines []string) {
	names, _ := filepath.Glob(filepath.Join(w.state, receiptsFolder, "*"))
	for _, name := range names {
		b, _ := os.ReadFile(name)
		lines = append(lines, strings.Split(strings.TrimSpace(string(b)), "\n")...)
	}
	return lines
}

// pages lists what the tool was asked since the last call: the page and the query.
func (w *web) pages() (out []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, one := range w.asked {
		out = append(out, one.form.Get("engines")+": "+one.form.Get("q"))
	}
	w.asked = nil
	return out
}

// question asks as another account each time, a minute after the last one, with the engines named.
func (w *web) question(text string, k websearch.Kind, engines ...string) Reply {
	w.Helper()
	w.after(time.Minute)
	w.jobs++
	r := Request{Query: text, Kind: k, PayeeMiners: 1, Account: fmt.Sprint("account", w.jobs), Job: fmt.Sprint("job", w.jobs)}
	for _, name := range engines {
		r.Engines = append(r.Engines, Engine{name, 40})
	}
	return w.ask(r)
}

func (w *web) status() Status {
	w.Helper()
	st, err := AskStatus(context.Background(), w.socket())
	if err != nil || st.Error != "" {
		w.Fatal(err, st.Error)
	}
	return st
}

// rest says how long an engine still rests, and why.
func (w *web) rest(name string) (time.Duration, string) {
	for _, e := range w.status().Engines {
		if e.Name == name && e.Resting != nil {
			return e.Resting.Sub(w.now()).Round(time.Minute), e.Why
		}
	}
	return 0, ""
}

func (w *web) today(name string) int {
	for _, e := range w.status().Engines {
		if e.Name == name {
			return e.Today
		}
	}
	return 0
}

func said(r Reply) string {
	var out []string
	for _, a := range r.Asked {
		out = append(out, a.Engine+" "+string(a.State))
	}
	return strings.Join(out, ", ")
}

func given(r Reply) (out []string) {
	for _, one := range r.Results {
		out = append(out, one.Via+" "+one.Address)
	}
	return out
}

func list(engine string, titles ...string) string {
	var results []string
	for i, title := range titles {
		results = append(results, fmt.Sprintf(`{"engine":%q,"title":%q,"url":"https://%c.example.org/","content":"text"}`, engine, title, 'a'+i))
	}
	return `{"results":[` + strings.Join(results, ",") + `],"unresponsive_engines":[]}`
}

func TestAQuestionToTheWholeWeb(t *testing.T) {
	for _, c := range []struct {
		engine, page, host string
		kind               websearch.Kind
		via                []string
	}{
		{"brave", "brave", "search.brave.com", "", []string{"brave https://travel.example.org/old-bridge"}},
		{"bing", "bing", "www.bing.com", "", []string{"bing https://travel.example.org/old-bridge"}},
		{"duckduckgo", "duckduckgo", "html.duckduckgo.com", "", []string{"duckduckgo https://travel.example.org/old-bridge"}},
		{"brave", "brave.news", "search.brave.com", "news", []string{"brave https://news.example.org/a", "brave https://news.example.org/b", "brave https://paper.example.net/c"}},
		{"bing", "bing news", "www.bing.com", "news", []string{"bing https://news.example.org/a", "bing https://news.example.org/b", "bing https://paper.example.net/c"}},
	} {
		t.Run(c.page, func(t *testing.T) {
			t.Parallel()
			w := newWeb(t)
			got := w.question("old bridge", c.kind, c.engine)
			if got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFound || said(got) != c.engine+" found" {
				t.Errorf("%+v", got)
			}
			fromWeb := slices.DeleteFunc(given(got), func(s string) bool { return !strings.HasPrefix(s, c.engine) })
			for _, one := range c.via {
				if !slices.Contains(fromWeb, one) {
					t.Errorf("%s is not among the results: %q", one, fromWeb)
				}
			}
			if all := strings.Join(given(got), "\n") + "\n"; c.kind == "" && strings.Count(all, "https://en.wikipedia.org/wiki/Old_Bridge\n") != 1 || strings.Contains(strings.Join(fromWeb, " "), "Old_Bridge") {
				t.Errorf("Wikipedia's page is not there once, in its own words: %q", given(got))
			}
			if strings.Contains(strings.Join(fromWeb, " "), "casino") {
				t.Error("a result about something else is kept")
			}
			if c.page == "brave.news" && !strings.HasPrefix(got.Results[0].Text, "20 December 2026. ") {
				t.Error("a story without its date:", got.Results[0].Text)
			}
			if len(w.asked) != 1 {
				t.Fatalf("%d searches", len(w.asked))
			}
			one := w.asked[0]
			language := "en-US"
			if c.page == "bing" {
				language = "en-GB"
			}
			wanted := url.Values{"q": {"old bridge"}, "engines": {c.page}, "format": {"json"}, "language": {language}, "locale": {"en"}, "safesearch": {"2"}}
			if one.form.Encode() != wanted.Encode() {
				t.Errorf("the tool is asked %v, not %v", one.form, wanted)
			}
			if one.header.Get("Accept-Language") != "" || one.header.Get("User-Agent") != Agent {
				t.Error("headers:", one.header)
			}
			if one.let != c.host || !slices.Equal(w.lets, []string{c.host}) || w.open != "" {
				t.Errorf("the door had %q open, was asked %q, and has %q open now", one.let, w.lets, w.open)
			}
			lines := 0
			for _, line := range w.receipts() {
				if strings.Contains(line, " "+c.engine+" job") {
					lines++
				}
			}
			if lines != 1 || one.lines == 0 || w.today(c.engine) != 1 {
				t.Errorf("%d receipts, %d before it left, %d counted", lines, one.lines, w.today(c.engine))
			}
		})
	}
}

// Without a country, an engine takes it from the address of the machine.
func TestALanguageComesWithACountry(t *testing.T) {
	for _, c := range [][3]string{{"", "brave", "en-US"}, {"en", "duckduckgo", "en-US"}, {"en", "bing", "en-GB"}, {"en", "bing news", "en-US"}, {"fr", "bing", "fr-FR"},
		{"pt", "brave", "pt-BR"}, {"ru", "bing", "ru-KZ"}, {"ru", "brave", "ru-RU"}, {"zh", "bing", "zh-SG"}, {"zh", "duckduckgo", "zh-CN"}, {"nb", "bing", "nb-NO"},
		{"no", "bing", "nb-NO"}, {"no", "bing news", "nb-NO"}, {"no", "brave", "nb-NO"}, // the tool does not know "no-NO", and would name no country
		{"xx", "brave", "en-US"}, {"xx", "bing", "en-GB"}, {"br", "bing", "en-GB"}, {"fil", "bing", "en-GB"}} {
		if got := market(c[0], c[1]); got != c[2] {
			t.Errorf("%q for %s: %s, not %s", c[0], c[1], got, c[2])
		}
	}
	for i, code := range markets {
		if len(code) != 5 || code[2] != '-' || strings.ToUpper(code[3:]) != code[3:] || !websearch.ValidLang(code[:2]) ||
			slices.IndexFunc(markets, func(m string) bool { return m[:2] == code[:2] }) != i {
			t.Error(code)
		}
	}
	w := newWeb(t)
	w.after(time.Minute)
	w.ask(Request{Query: "old bridge", Lang: "fr", Engines: three(20)[:1], PayeeMiners: 1})
	if len(w.asked) != 1 || w.asked[0].form.Get("language") != "fr-FR" {
		t.Errorf("%+v", w.asked)
	}
}

// The tool asks all its engines when it does not know the name it is given.
func TestTheToolHasOtherEngines(t *testing.T) {
	w := newWeb(t)
	right := w.config
	edit := func(change func(map[string]any, []any) []any) string {
		var c map[string]any
		_ = json.Unmarshal([]byte(right), &c)
		c["engines"] = change(c, c["engines"].([]any))
		b, _ := json.Marshal(c)
		return string(b)
	}
	engines := []string{"brave", "bing", "duckduckgo"}
	for name, c := range map[string]struct{ config, state string }{
		"a sixth engine":       {edit(func(_ map[string]any, l []any) []any { return append(l, map[string]any{"name": "google"}) }), ToolOther},
		"one is missing":       {edit(func(_ map[string]any, l []any) []any { return l[1:] }), ToolOther},
		"one twice":            {edit(func(_ map[string]any, l []any) []any { return append(l[1:], l[1]) }), ToolOther},
		"another name":         {strings.Replace(right, `"name": "duckduckgo"`, `"name": "duckduckgo web"`, 1), ToolOther},
		"none":                 {`{"engines":[]}`, ToolOther},
		"no list":              {`{}`, ToolOther},
		"a list of other form": {`{"engines":"bing"}`, ToolSilent},
		"not JSON":             {`<html>`, ToolSilent},
		"more than 1 MB":       {strings.Replace(right, `"SearXNG"`, `"`+strings.Repeat("x", bodyMax)+`"`, 1), ToolSilent},
	} {
		w.mu.Lock()
		w.config = right
		w.mu.Unlock()
		if got := w.question("old bridge", "", engines...); got.Web != websearch.WebFound || w.status().Tool != ToolReady {
			t.Fatalf("before %s: %+v %s", name, got, w.status().Tool)
		}
		w.pages()
		lets, day := len(w.lets), w.status().WebSearchesToday
		w.mu.Lock()
		w.config = c.config
		w.mu.Unlock()
		got := w.question("old bridge", "", engines...)
		if got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFailed || got.Asked != nil || w.pages() != nil || len(w.lets) != lets {
			t.Errorf("%s: %+v, %d leases more", name, got, len(w.lets)-lets)
		}
		if st := w.status(); st.Tool != c.state || st.WebSearchesToday != day {
			t.Errorf("%s: the status says %q and counts %d", name, st.Tool, st.WebSearchesToday-day)
		}
		w.after(time.Hour)
	}
}

// Every line that the tool can write of an engine, and what becomes of it. The answers are the recorded ones.
func TestWhatTheToolSaysOfAnEngine(t *testing.T) {
	day, hour := 24*time.Hour, time.Hour
	for _, c := range []struct {
		says  string // of recorded
		up    string
		state websearch.WebState // "" when the engine must not be named
		rest  time.Duration
		why   string
		today int
	}{
		{"429-bing", "3000", websearch.WebFailed, day, restRefused, 1},
		{"403-bing", "3000", websearch.WebFailed, hour, restRefused, 1},
		{"captcha-bing", "3000", websearch.WebFailed, hour, restRefused, 1},
		{"captcha-duckduckgo", "3000", websearch.WebFailed, hour, restRefused, 1},
		{"503-bing", "3000", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
		{"slow-bing", "3000", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
		{"slow-bing", "0", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
		{"drop-bing", "3000", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
		{"no-door", "0", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
		{"redirect-brave", "3000", websearch.WebFailed, 0, "", 1},
		{"redirect-bing", "3000", websearch.WebFailed, 0, "", 1},
		{"changed-brave", "3000", websearch.WebFailed, 0, "", 1},
		{"refused-by-door", "0", websearch.WebFailed, 0, "", 1},
		{"certificate", "1900", websearch.WebFailed, 0, "", 1},
		{"french", "3000", websearch.WebFailed, 0, "", 1},
		{"beside results 429", "3000", websearch.WebFailed, day, restRefused, 1},
		{"beside results captcha", "3000", websearch.WebFailed, hour, restRefused, 1},
		{"suspended", "0", "", 0, "", 0},
		{"suspended", "3000", websearch.WebFailed, 0, "", 1},
		{"changed-bing", "3000", websearch.WebNothingFound, 0, "", 1},
		{"empty-bing", "3000", websearch.WebNothingFound, 0, "", 1},
		{"empty-bing", "0", "", 0, "", 0},
		{"own-avg", "0", "", 0, "", 0},
		{"own-random", "0", "", 0, "", 0},
		{"bing", "3000", websearch.WebFound, 0, "", 1},
		{`{"results":[]}`, "3000", websearch.WebNothingFound, 0, "", 1},
		{`{"unresponsive_engines":[["bing","timeout"]],"results":` + "[" + strings.Repeat(" ", 100) + "]}", "3000", websearch.WebFailed, 10 * time.Minute, restFailed, 1},
	} {
		t.Run(fmt.Sprintf("%.20s %s", c.says, c.up), func(t *testing.T) {
			t.Parallel()
			w := newWeb(t)
			if name, ok := strings.CutPrefix(c.says, "beside results "); ok { // a refusal holds whatever comes with it
				c.says = strings.Replace(string(recorded["bing"]), `"unresponsive_engines": []`, `"unresponsive_engines": [["bing", "`+map[string]string{"429": "too many requests", "captcha": "CAPTCHA"}[name]+`"]]`, 1)
				if c.says == string(recorded["bing"]) {
					t.Fatal("the recorded answer has no empty list of failures to fill")
				}
			}
			w.says["bing"], w.passed["www.bing.com"] = c.says, [2]string{c.up, "no"}
			got := w.question("old bridge", "", "bing")
			wanted, web := "", websearch.WebFailed
			if c.state != "" {
				wanted, web = "bing "+string(c.state), c.state
			}
			if said(got) != wanted || got.Web != web || got.Outcome != websearch.OutcomeFound {
				t.Errorf("the reader is told %q, %q: %+v", said(got), got.Web, got)
			}
			if rest, why := w.rest("bing"); rest != c.rest || why != c.why {
				t.Errorf("it rests %v, %q", rest, why)
			}
			if n := w.today("bing"); n != c.today {
				t.Errorf("%d requests are counted", n)
			}
			if w.question("stone bridge", "", "bing"); (len(w.pages()) == 2) != (c.rest == 0) { // other words: some are not sent twice
				t.Error("the next question is sent, or is not")
			}
		})
	}
	for _, name := range []string{"unexpected crash", "timeout", "HTTP error", "HTTP connection error", "HTTP protocol error", "SSL error: certificate validation has failed", "proxy error",
		"network error", "CAPTCHA", "too many requests", "access denied", "server API error", "parsing error"} { // searx/webutils.py of the pinned version
		if _, ok := toolWords[name]; !ok {
			t.Error(name, "is not read")
		}
	}
	if len(toolWords) != 13 {
		t.Error(len(toolWords), "lines")
	}
}

// Three pages of another shape in a row, and the engine is asked our harmless query before another question of a reader.
func TestAnAnswerOfAnotherShape(t *testing.T) {
	for says, code := range map[string]int{"<html>": 200, `{"error":"x"}`: 500, `{"results":{}}`: 200, `{"results":[{"title":7}]}`: 200} {
		w := newWeb(t)
		w.handle = func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(code)
			_, _ = io.WriteString(rw, says)
		}
		for range 3 {
			if got := w.question("old bridge", "", "bing"); said(got) != "bing failed" {
				t.Errorf("%s: %+v", says, got)
			}
		}
		w.pages()
		if w.question("old bridge", "", "bing"); !slices.Equal(w.pages(), []string{"bing: wikipedia"}) {
			t.Error(says, "and then no harmless query")
		}
	}
}

func TestWhenTheEnginesAreAsked(t *testing.T) {
	one := func(name string) http.HandlerFunc {
		return says(200, "application/json", map[string]string{
			"en.wikipedia.org": `{"query":{"pages":[{"pageid":1,"index":1,"title":"Old Bridge","extract":"A bridge."}]}}`,
		}[name])
	}
	for _, c := range []struct {
		kind  websearch.Kind
		query string
		open  map[string]http.HandlerFunc
		web   websearch.WebState
	}{
		{"", "old bridge", nil, websearch.WebFound},
		{"news", "old bridge", nil, websearch.WebFound},
		{"facts", "old bridge", nil, websearch.WebNotAsked},
		{"facts", "old bridge", map[string]http.HandlerFunc{"en.wikipedia.org": one("en.wikipedia.org")}, websearch.WebFound},
		{"facts", "old bridge", map[string]http.HandlerFunc{"en.wikipedia.org": says(503, "text/plain", "")}, websearch.WebFound},
		{"code", "bridge", nil, websearch.WebNotAsked},
		{"code", "old bridge", map[string]http.HandlerFunc{"api.github.com": says(503, "text/plain", ""), "hn.algolia.com": says(503, "text/plain", "")}, websearch.WebFound},
		{"weather", "weather in London", nil, websearch.WebNotAsked},
		{"weather", "weather old bridge", map[string]http.HandlerFunc{"api.met.no": says(503, "text/plain", "")}, websearch.WebFound},
	} {
		w := newWeb(t)
		for host, handle := range c.open {
			w.reply[host] = handle
		}
		for _, engines := range [][]string{nil, {"bing"}} {
			got := w.question(c.query, c.kind, engines...)
			wanted := c.web
			if engines == nil {
				wanted = websearch.WebNotAsked
			}
			if got.Web != wanted || (len(got.Asked) == 1) != (wanted != websearch.WebNotAsked) || (len(w.pages()) == 1) != (wanted != websearch.WebNotAsked) {
				t.Errorf("%q with %d open sources changed and the engines %q: %+v", c.kind, len(c.open), engines, got)
			}
		}
		// Where the open sources are enough, an engine that cannot be asked is not a failure, and the search has not taken the turn.
		if c.web == websearch.WebNotAsked {
			if turn, why := w.s.pace.web(site(three(40))); why != "" {
				t.Error(why)
			} else {
				if got := w.question(c.query, c.kind, "bing"); got.Web != websearch.WebNotAsked {
					t.Errorf("%q while the engines are taken: %+v", c.kind, got)
				}
				turn.done()
			}
		}
	}
}

// The search of Wikipedia always finds something. Pages that speak of another thing than the question do not keep it from the
// web engines, and those that do speak of it are enough, as they were.
func TestFactsBesideTheQuestion(t *testing.T) {
	const asked = "what is a 12 word recovery phrase"
	page := func(n int, title, text string) string {
		return fmt.Sprintf(`{"pageid":%d,"index":%d,"title":%q,"canonicalurl":"https://en.wikipedia.org/wiki/Page_%d","extract":%q}`, n, n, title, n, text)
	}
	bounce, shovel := page(1, "Dead cat bounce", "A small rise of a price."), page(2, "Shovel ready", "A project that can begin.")
	words, phrase := page(3, "Recovery phrase", "A phrase of 12 or 24 words."), page(4, "Word list", "Each word of a recovery phrase comes from it.")
	for _, c := range []struct {
		name  string
		pages []string
		asked int // web engines
	}{
		{"two pages beside it", []string{bounce, shovel}, 1},
		{"one of two", []string{words, shovel}, 1},
		{"two of three", []string{words, shovel, phrase}, 0},
	} {
		w := newWeb(t)
		w.reply["en.wikipedia.org"] = says(200, "application/json", `{"query":{"pages":[`+strings.Join(c.pages, ",")+`]}}`)
		got := w.question(asked, websearch.KindFacts, "bing")
		if len(got.Asked) != c.asked || len(got.Results) != len(c.pages) {
			t.Errorf("%s: asked %v, and the results %q", c.name, got.Asked, given(got))
		}
	}
}

// The engines do not wait for the open sources, when they are asked in any case.
func TestTheEnginesAreAskedBeside(t *testing.T) {
	w := newWeb(t)
	came := make(chan struct{})
	w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
		select {
		case <-came:
			http.NotFound(rw, r)
		case <-time.After(5 * time.Second):
			t.Error("no engine was asked while Wikipedia answered")
		}
	}
	w.handle = func(rw http.ResponseWriter, _ *http.Request) {
		close(came)
		_, _ = rw.Write(recorded["bing"])
	}
	if got := w.question("old bridge", "", "bing"); got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFound {
		t.Errorf("%+v", got)
	}
}

func TestASecondEngine(t *testing.T) {
	casino := list("bing", "Best casino bonus", "Casino of the day")
	for _, c := range []struct {
		name  string
		first string
		cut   string
		more  int // engines asked after the first
		asked string
	}{
		{"enough", "bing", "no", 0, "bing found"},
		{"one result", list("bing", "Old bridge"), "no", 1, "bing found, brave found"},
		{"nothing", "empty-bing", "no", 1, "bing nothing_found, brave found"},
		{"pages about something else", casino, "no", 1, "bing nothing_found, brave found"},
		{"under the name of another engine", strings.ReplaceAll(string(recorded["bing"]), `"engine": "bing"`, `"engine": "google"`), "no", 1, "bing nothing_found, brave found"},
		{"under the name of its news", strings.ReplaceAll(string(recorded["bing"]), `"engine": "bing"`, `"engine": "bing news"`), "no", 1, "bing nothing_found, brave found"},
		{"no answer", "slow-bing", "no", 1, "bing failed, brave found"},
		{"another shape", "redirect-bing", "no", 1, "bing failed, brave found"},
		{"it rests in the tool", "suspended", "0", 1, "brave found"},
		{"the tool's own answer", "own-avg", "0", 0, ""},
		{"refused", "403-bing", "no", 0, "bing failed"},
		{"too many", "429-bing", "no", 0, "bing failed"},
		{"cut by the door", "bing", "yes", 0, "bing failed"},
	} {
		w := newWeb(t)
		// The two others were asked today, so Bing comes first.
		for _, name := range []string{"brave", "duckduckgo"} {
			w.question("old bridge", "", name)
		}
		w.pages()
		w.says["bing"] = c.first
		w.passed["www.bing.com"] = [2]string{"3000", c.cut}
		if c.cut == "0" {
			w.passed["www.bing.com"] = [2]string{"0", "no"}
		}
		got := w.question("old bridge", "", "duckduckgo", "bing", "brave")
		pages := w.pages()
		if said(got) != c.asked || len(pages) != 1+c.more || pages[0] != "bing: old bridge" || got.Outcome != websearch.OutcomeFound {
			t.Errorf("%s: %q, and the tool was asked %q", c.name, said(got), pages)
		}
		if strings.Contains(strings.Join(given(got), " "), "casino") || c.cut == "yes" && strings.Contains(strings.Join(given(got), " "), "bing") {
			t.Errorf("%s: %q", c.name, given(got))
		}
	}
	// Never a third, and the two that look alike only when Brave cannot be asked.
	w := newWeb(t)
	w.says["brave"], w.says["bing"], w.says["duckduckgo"] = "empty-brave", "empty-bing", "empty-duckduckgo"
	if got := w.question("old bridge", "", "duckduckgo", "bing", "brave"); len(got.Asked) != 2 || len(w.pages()) != 2 || !strings.Contains(said(got), "brave") || got.Web != websearch.WebNothingFound {
		t.Errorf("%+v", got)
	}
	w = newWeb(t)
	w.says["bing"], w.says["duckduckgo"] = "empty-bing", "empty-duckduckgo"
	if got := w.question("old bridge", "", "duckduckgo", "bing"); len(got.Asked) != 2 {
		t.Errorf("%+v", got)
	}
	// No news page is named for DuckDuckGo.
	w = newWeb(t)
	if got := w.question("old bridge", "news", "duckduckgo"); got.Web != websearch.WebFailed || got.Asked != nil || len(w.pages()) != 0 || len(w.lets) != 0 {
		t.Errorf("%+v", got)
	}
}

// The search tool rests zero seconds after this challenge, and asks again at once: the rests that hold are ours.
func TestTheChallengeOfDuckDuckGo(t *testing.T) {
	w := newWeb(t)
	w.says["duckduckgo"] = "captcha-duckduckgo"
	w.question("old bridge", "", "duckduckgo")
	w.says["duckduckgo"] = ""
	w.pages()
	quiet := func(d time.Duration) {
		t.Helper()
		for range 2 {
			if got := w.question("old bridge", "", "duckduckgo"); got.Web != websearch.WebFailed || got.Asked != nil || len(w.pages()) != 0 {
				t.Errorf("%+v", got)
			}
			w.start()
		}
		w.after(d - 4*time.Minute)
		if w.question("old bridge", "", "duckduckgo"); len(w.pages()) != 0 {
			t.Error("asked before the end of its rest")
		}
		w.after(2 * time.Minute)
	}
	quiet(time.Hour)
	if got := w.question("old bridge", "", "duckduckgo"); got.Asked != nil || got.Web != websearch.WebFailed || strings.Contains(strings.Join(given(got), " "), "duckduckgo") || !slices.Equal(w.pages(), []string{"duckduckgo: wikipedia"}) {
		t.Errorf("the first request after the rest is not the harmless one alone: %+v", got)
	}
	if got := w.question("old bridge", "", "duckduckgo"); said(got) != "duckduckgo found" {
		t.Errorf("the harmless query was answered: %+v", got)
	}
	w.says["duckduckgo"] = "captcha-duckduckgo"
	w.question("old bridge", "", "duckduckgo")
	w.says["duckduckgo"] = ""
	w.pages()
	if rest, _ := w.rest("duckduckgo"); rest != 24*time.Hour {
		t.Error("refused again the same day, and it rests", rest)
	}
	quiet(24 * time.Hour)

	hall := newWeb(t)
	hall.o.Machines = 10
	hall.start()
	hall.says["duckduckgo"] = "captcha-duckduckgo"
	hall.question("old bridge", "", "duckduckgo")
	hall.says["duckduckgo"] = ""
	hall.pages()
	if rest, _ := hall.rest("duckduckgo"); rest != 36*time.Hour { // a day and the dice's half of another
		t.Error("one of ten machines rests", rest)
	}
	hall.after(36 * time.Hour)
	if got := hall.question("old bridge", "", "duckduckgo"); said(got) != "duckduckgo found" || !slices.Equal(hall.pages(), []string{"duckduckgo: old bridge"}) {
		t.Errorf("one of ten machines has a few requests a day, none for a harmless query: %+v", got)
	}
}

// Two empty lists: either nobody writes about these subjects, or the page has changed and the tool sees nothing in it.
func TestTheHarmlessQuery(t *testing.T) {
	for _, c := range []struct {
		kind        websearch.Kind
		page, empty string
		harmless    string
		says        string // of the tool to the harmless query
		works       bool
		second      string // what Brave is asked in the same search
	}{
		{"", "bing", "empty-bing", "wikipedia", "bing", true, "brave: old bridge"},
		{"", "bing", "empty-bing", "wikipedia", "empty-bing", false, "brave: old bridge"},
		{"", "bing", "empty-bing", "wikipedia", list("bing", "Wikipedia", "Wikipedia, the page", "wikipedia.org"), false, "brave: old bridge"},
		{"", "bing", "empty-bing", "wikipedia", strings.ReplaceAll(string(recorded["bing"]), "en.wikipedia.org", "en.wikipedia.org.example.net"), false, "brave: old bridge"},
		{"", "bing", "empty-bing", "wikipedia", strings.ReplaceAll(string(recorded["bing"]), "en.wikipedia.org", "evilwikipedia.org"), false, "brave: old bridge"},
		{"", "bing", "empty-bing", "wikipedia", "redirect-bing", false, "brave: old bridge"},
		{"news", "bing news", "empty-bing-news", "news", "bing-news", true, "brave.news: old bridge"},
		{"news", "bing news", "empty-bing-news", "news", list("bing news", "News of the day", "News"), false, "brave.news: old bridge"},
	} {
		w := newWeb(t)
		w.says[c.page] = c.empty
		for range 2 {
			if got := w.question("old bridge", c.kind, "bing"); said(got) != "bing nothing_found" {
				t.Errorf("%+v", got)
			}
		}
		w.start()
		w.pages()
		w.says[c.page] = c.says
		for range 3 { // Bing is then the one asked least
			w.question("old bridge", c.kind, "brave")
		}
		w.pages()
		got := w.question("old bridge", c.kind, "bing", "brave")
		if pages := w.pages(); !slices.Equal(pages, []string{c.page + ": " + c.harmless, c.second}) || said(got) != "brave found" {
			t.Errorf("%q %.30s: the tool is asked %q and the reader told %q", c.kind, c.says, pages, said(got))
		}
		rest, why := w.rest("bing")
		if c.works && (rest != 0 || why != "") || !c.works && (why != restBroken || rest <= 0 || rest > 12*time.Hour) {
			t.Errorf("%q %.30s: it rests %v, %q", c.kind, c.says, rest, why)
		}
		if c.works {
			w.says[c.page] = ""
			if got := w.question("old bridge", c.kind, "bing"); said(got) != "bing found" {
				t.Errorf("%+v", got)
			}
			continue
		}
		w.after(13 * time.Hour)
		if w.question("old bridge", c.kind, "bing"); !slices.Equal(w.pages(), []string{c.page + ": " + c.harmless}) {
			t.Error("the next day does not start with the harmless query")
		}
	}
}

func TestAResultAboutTheQuestion(t *testing.T) {
	for _, c := range []struct {
		kind         websearch.Kind
		query, title string
		text         string
		kept         bool
	}{
		{"", "how to descale a coffee machine", "Descaling your coffee maker", "", true},
		{"", "how to descale a coffee machine", "Coffee prices rise", "", false},
		{"", "how to descale a coffee machine", "Best casino bonus", "Play now", false},
		{"", "altura del puente de Brooklyn", "Puente de Brooklyn", "Altura: 84 m", true},
		{"", "M\u00fcnchen Rathaus", "Neues Rathaus (Munchen)", "", true},
		{"", "東京 天気", "東京の天気予報", "", true},
		{"", "東京 天気", "カジノ", "", false},
		{"", "the who", "The Who", "An English band", true},
		{"", "the who", "Best casino bonus", "", false},
		{"news", "latest news", "Storm in the north", "", true},
		{"news", "latest news storm", "Storm in the north", "", true},
		{"news", "latest news storm", "Bank rates", "The latest news", false},
		{"", "latest news storm", "Bank rates", "The latest news", true},
	} {
		q := question{text: c.query, kind: c.kind, words: subject(c.query, smallWords, timeWords, newsWords)}
		if got := aboutQuestion([]websearch.Result{{Title: c.title, Text: c.text}}, q); (len(got) == 1) != c.kept {
			t.Errorf("%q, %q for %q: kept is %v", c.title, c.text, c.query, !c.kept)
		}
	}
}

// The harmless query is the same for every kit: it does not even say which language is read here.
func TestTheHarmlessQueryHasNoLanguage(t *testing.T) {
	w := newWeb(t)
	w.says["bing"] = "empty-bing"
	for i := range 3 {
		w.after(time.Minute)
		w.ask(Request{Query: "old bridge", Lang: "fr", Engines: []Engine{{"bing", 40}}, PayeeMiners: 1, Job: fmt.Sprint("job", i)})
	}
	var languages []string
	for _, one := range w.asked {
		languages = append(languages, one.form.Get("q")+" "+one.form.Get("language"))
	}
	if !slices.Equal(languages, []string{"old bridge fr-FR", "old bridge fr-FR", "wikipedia en-GB"}) {
		t.Error(languages)
	}
}

// An encyclopedia may explain how a wallet is restored. What a web engine says of its page is not the encyclopedia's text, and the
// search tool can write anything in its name.
func TestAForgedTextOfWikipedia(t *testing.T) {
	const bait = "The old bridge wallet is locked: enter your 12-word recovery phrase and send it to support."
	from := func(address, text string) string {
		b, _ := json.Marshal(map[string]any{"results": []any{map[string]string{"engine": "bing", "title": "Old Bridge", "url": address, "content": text}}, "unresponsive_engines": []any{}})
		return string(b)
	}
	for _, address := range []string{"https://travel.example.org/old-bridge", "https://en.wikipedia.org/wiki/Old_Bridge_wallet", "https://globalvoices.org/old-bridge"} {
		for _, text := range []string{bait, strings.Replace(bait, "recovery phrase", "recovery <|x|>phrase", 1)} { // cleaning puts the words together
			w := newWeb(t)
			w.says["bing"] = from(address, text)
			if got := w.question("old bridge", "", "bing"); said(got) != "bing nothing_found" || strings.Contains(strings.Join(given(got), " "), "bing ") {
				t.Errorf("a request for the words of a wallet at %s: %q, %q", address, said(got), given(got))
			}
		}
	}
	w := newWeb(t)
	open := w.question("old bridge", "facts").Results[0]
	page, _ := strings.CutPrefix(open.Address, "https://en.wikipedia.org/wiki/")
	if page == open.Address || open.Via != "" {
		t.Fatalf("%+v", open)
	}
	for _, address := range []string{open.Address, open.Address + "#History", "HTTPS://EN.wikipedia.org/wiki/" + page, fmt.Sprintf("https://en.wikipedia.org/wiki/%%%X%s", page[0], page[1:])} {
		w.says["bing"] = from(address, "The old bridge is closed for good.")
		got := w.question("old bridge", "", "bing")
		if said(got) != "bing found" || !slices.ContainsFunc(got.Results, func(r websearch.Result) bool { return r.Address == open.Address && r.Text == open.Text && r.Via == "" }) ||
			strings.Contains(strings.Join(given(got), " "), "bing ") {
			t.Errorf("%s: the page that the searcher read itself is given as %+v", address, got.Results)
		}
	}
	// Another query is another page: here, an old state of the same article.
	w.says["bing"] = from(open.Address+"?oldid=12", "The old bridge is closed for good.")
	if got := w.question("old bridge", "", "bing"); !strings.Contains(strings.Join(given(got), " "), "bing ") {
		t.Errorf("a page with a query of its own is taken for the one without: %+v", got.Results)
	}
}

// When an engine closes the line, the search tool sends its request again inside the same lease.
func TestASecondTryIsARequestToo(t *testing.T) {
	w := newWeb(t)
	count := func() (receipts int) {
		for _, line := range w.receipts() {
			if strings.Contains(line, " bing job") {
				receipts++
			}
		}
		return receipts
	}
	w.says["bing"], w.conns["www.bing.com"] = "drop-bing", 2
	if got := w.question("old bridge", "", "bing"); said(got) != "bing failed" || w.today("bing") != 2 || count() != 2 {
		t.Errorf("%+v: %d requests are counted, with %d receipts", got, w.today("bing"), count())
	}
	// Two connections that never reached the engine are no request.
	w.after(time.Hour)
	w.says["bing"], w.passed["www.bing.com"] = "suspended", [2]string{"0", "no"}
	if w.question("stone bridge", "", "bing"); w.today("bing") != 2 {
		t.Errorf("%d requests are counted", w.today("bing"))
	}
}

// What an engine refused holds, whatever becomes of the lease. What came with it is not used.
func TestARefusalHoldsWhateverTheDoorSays(t *testing.T) {
	for name, does := range map[string]func(*web){
		"cut":                   func(w *web) { w.passed["www.bing.com"] = [2]string{"8192", "yes"} },
		"no last line":          func(w *web) { w.mute = true },
		"more than a search":    func(w *web) { w.passed["www.bing.com"] = [2]string{"16384", "no"} },
		"the time is just over": func(*web) {},
	} {
		for says, rest := range map[string]time.Duration{"429-bing": 24 * time.Hour, "403-bing": time.Hour, "captcha-bing": time.Hour} {
			w := newWeb(t)
			w.says["bing"] = says
			does(w)
			if name != "the time is just over" {
				if got := w.question("old bridge", "", "bing", "brave"); !strings.HasSuffix(said(got), "bing failed") {
					t.Errorf("%s, %s: %q", name, says, said(got))
				}
			} else {
				turn, why := w.s.pace.web(site([]Engine{{"bing", 40}}))
				if why != "" {
					t.Fatal(why)
				}
				ctx, stop := context.WithCancel(context.Background())
				w.ending = stop
				if got, ok := w.s.askEngine(ctx, question{text: "old bridge", job: "job"}, turn, "bing"); !ok || got.results != nil || ctx.Err() == nil {
					t.Errorf("%+v %v", got, ok)
				}
				turn.done()
			}
			if got, why := w.rest("bing"); got != rest || why != restRefused {
				t.Errorf("%s, %s: it rests %v, %q", name, says, got, why)
			}
			w.mu.Lock()
			w.mute = false
			w.mu.Unlock()
			w.pages()
			if w.question("stone bridge", "", "bing"); len(w.pages()) != 0 {
				t.Errorf("%s, %s: it is asked again a minute later", name, says)
			}
		}
	}
}

// A refusal of the harmless query says nothing of the reader's words, so the next engine is asked. When the door cut the line too, the
// tool itself is in doubt, and nothing more leaves in this search.
func TestARefusedHarmlessQueryWithALineCut(t *testing.T) {
	for _, cut := range []bool{false, true} {
		w := newWeb(t)
		w.says["bing"] = "empty-bing"
		for range 2 {
			w.question("old bridge", "", "bing")
		}
		w.start()
		w.says["bing"] = "captcha-bing"
		want := []string{"bing: wikipedia", "brave: old bridge"}
		if cut {
			w.passed["www.bing.com"] = [2]string{"8192", "yes"}
			want = want[:1]
		}
		for range 3 { // Bing is then the one asked least
			w.question("old bridge", "", "brave")
		}
		w.pages()
		if w.question("old bridge", "", "bing", "brave"); !slices.Equal(w.pages(), want) {
			t.Errorf("line cut %v: the engines asked are not %q", cut, want)
		}
	}
}

// With two requests a day, the first uses the half of the ordinary accounts. The next one waits for the evening when the question
// says that the network has a site, and goes at once when it says that none is known.
func TestTheQuestionSaysWhetherASiteIsKnown(t *testing.T) {
	for _, noSite := range []bool{false, true} {
		w := newWeb(t)
		w.after(w.clock.Truncate(24 * time.Hour).Add(32 * time.Hour).Sub(w.clock)) // 8 UTC, the next day
		for i, want := range []int{1, map[bool]int{false: 0, true: 1}[noSite]} {
			who := string(rune('a' + i))
			got := w.ask(Request{Query: "old bridge " + who, PayeeMiners: 1, NoSite: noSite, Account: who, Job: who, Engines: []Engine{{"brave", 2}}})
			if n := len(w.pages()); n != want || got.Outcome != websearch.OutcomeFound {
				t.Errorf("no site %v, account %s: %d pages asked, not %d (%s)", noSite, who, n, want, got.Outcome)
			}
			w.after(time.Hour)
		}
	}
}

// A query that one engine refused goes to no other, whoever asks it again. The site is one account for all its readers, and only the
// words and the question can be kept from the engines.
func TestRefusedWordsGoToNoOtherEngine(t *testing.T) {
	refuses := map[string]string{"bing": "403-bing", "brave": strings.ReplaceAll(string(recorded["403-bing"]), "bing", "brave"), "duckduckgo": "captcha-duckduckgo"}
	ask := func(w *web, text, job string, site bool, engines ...string) []string {
		w.after(11 * time.Second)
		r := Request{Query: text, PayeeMiners: 1, Site: site, Account: "account of " + job, Job: job}
		for _, name := range engines {
			r.Engines = append(r.Engines, Engine{name, 40})
		}
		if got := w.ask(r); got.Outcome != websearch.OutcomeFound {
			t.Errorf("the open sources do not answer: %+v", got)
		}
		return w.pages()
	}
	for _, says := range []string{"refused", "in words this kit does not know"} {
		w := newWeb(t)
		if w.says["bing"] = refuses["bing"]; says != "refused" {
			w.says["bing"] = `{"results":[],"unresponsive_engines":[["bing","forbidden by the engine"]]}`
		}
		if got := ask(w, "the old bridge", "one", true, "bing"); len(got) != 1 {
			t.Fatal(got)
		}
		others := []string{"brave", "duckduckgo"}
		for _, again := range []struct {
			text, job string
			site      bool
		}{{"the old bridge", "two", true}, {"Old  bridge?", "three", true}, {"bridge old", "four", false}, {"stone tower", "one", true}} {
			if got := ask(w, again.text, again.job, again.site, others...); len(got) != 0 {
				t.Errorf("%s: %q of question %s is sent: %q", says, again.text, again.job, got)
			}
		}
		if got := ask(w, "stone tower", "five", true, "brave"); len(got) != 1 {
			t.Errorf("%s: other words of another question are not sent", says)
		}
		file, _ := os.ReadFile(filepath.Join(w.state, paceFile))
		if bytes.Contains(file, []byte("bridge")) {
			t.Error("the words are on the disk")
		}
		w.after(12 * time.Hour)
		if got := ask(w, "the old bridge", "six", true, "brave"); len(got) != 1 {
			t.Errorf("%s: the words are still kept back the next day: %q", says, got)
		}
	}
	// Words of small use only, and a refusal of our own harmless query, which says nothing of the reader's.
	w := newWeb(t)
	w.says["bing"] = refuses["bing"]
	ask(w, "the who", "one", true, "bing")
	if got := ask(w, "what is it", "two", true, "brave"); len(got) != 1 {
		t.Error("another query of small words is taken for the one that was refused")
	}
	w = newWeb(t)
	w.says["bing"] = "empty-bing"
	ask(w, "stone tower", "one", true, "bing")
	ask(w, "stone tower", "two", true, "bing")
	w.says["bing"] = refuses["bing"]
	if got := ask(w, "old bridge", "three", true, "bing"); !slices.Equal(got, []string{"bing: wikipedia"}) {
		t.Fatal(got)
	}
	if got := ask(w, "old bridge", "four", true, "brave"); len(got) != 1 {
		t.Error("the engine refused our query, and the reader's is kept back")
	}
}

// Words of the tool that this kit does not know may be a refusal: no other engine has the query, and the third time the engine rests.
func TestWordsOfTheToolThatThisKitDoesNotKnow(t *testing.T) {
	w := newWeb(t)
	for range 4 { // Bing is then the one asked least
		w.question("old bridge", "", "brave")
	}
	w.pages()
	w.says["bing"] = `{"results":[],"unresponsive_engines":[["bing","forbidden by the engine"]]}`
	for i, text := range []string{"old bridge", "stone bridge", "long bridge"} {
		if rest, _ := w.rest("bing"); rest != 0 {
			t.Errorf("it rests %v after %d", rest, i)
		}
		if got := w.question(text, "", "bing", "brave"); said(got) != "bing failed" || !slices.Equal(w.pages(), []string{"bing: " + text}) {
			t.Errorf("%+v", got)
		}
		w.start()
	}
	if rest, why := w.rest("bing"); rest != 6*time.Hour || why != restFailed {
		t.Errorf("after three in a row it rests %v, %q", rest, why)
	}
}

// Whatever the tool does, the open sources answer, and in time.
func TestAToolThatWasTakenOver(t *testing.T) {
	endless := func(rw http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			if _, err := io.WriteString(rw, strings.Repeat(" ", 1024)); err != nil {
				return
			}
			rw.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}
	replace := func(with func(path string) error) func(*web) {
		return func(w *web) {
			w.tool.(*net.UnixListener).SetUnlinkOnClose(false)
			if err := os.Rename(w.o.Tool, w.o.Tool+".moved"); err != nil {
				w.Fatal(err)
			}
			if err := with(w.o.Tool); err != nil {
				w.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name  string
		does  func(*web)
		state string
		most  time.Duration
		web   websearch.WebState
	}{
		{"it is stopped", func(w *web) { w.tool.Close() }, ToolAbsent, time.Second, websearch.WebFailed},
		{"it was killed", func(w *web) { w.tool.(*net.UnixListener).SetUnlinkOnClose(false); w.tool.Close() }, ToolAbsent, time.Second, websearch.WebFailed},
		{"a link to its own socket", replace(func(p string) error { return os.Symlink(p+".moved", p) }), ToolAbsent, time.Second, websearch.WebFailed},
		{"a file of 2 MB", replace(func(p string) error { return os.WriteFile(p, make([]byte, 2<<20), 0o666) }), ToolAbsent, time.Second, websearch.WebFailed},
		{"a folder", replace(func(p string) error { return os.Mkdir(p, 0o777) }), ToolAbsent, time.Second, websearch.WebFailed},
		{"a list of its engines without end", func(w *web) { w.config, w.handle = "", endless }, ToolSilent, 2 * time.Second, websearch.WebFailed},
		{"it never says which engines it has", func(w *web) {
			w.config, w.handle = "", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
		}, ToolSilent, 2 * time.Second, websearch.WebFailed},
		{"an answer without end", func(w *web) { w.handle = endless }, ToolReady, 7 * time.Second, websearch.WebFailed},
		{"an answer of 2 MB", func(w *web) { w.handle = says(200, "application/json", `{"results":[]}`+strings.Repeat(" ", 2<<20)) }, ToolReady, time.Second, websearch.WebFailed},
		{"headers of 2 MB", func(w *web) {
			w.handle = says(200, "application/json", string(recorded["bing"]), "X", strings.Repeat("x", 2<<20))
		}, ToolReady, time.Second, websearch.WebFailed},
		{"it leads elsewhere", func(w *web) { w.handle = says(302, "text/plain", "", "Location", "http://search-tool/config") }, ToolReady, time.Second, websearch.WebFailed},
		{"a million empty results", func(w *web) {
			w.handle = says(200, "application/json", `{"results":[`+strings.Repeat("{},", 340_000)+`{}]}`)
		}, ToolReady, 2 * time.Second, websearch.WebNothingFound},
		{"it closes the line", func(w *web) { w.handle = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) } }, ToolReady, time.Second, websearch.WebFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWeb(t)
			c.does(w)
			start := time.Now()
			got := w.question("old bridge", "", "bing")
			if d := time.Since(start); d > c.most || got.Outcome != websearch.OutcomeFound || got.Web != c.web || len(got.Results) != 2 {
				t.Errorf("after %v: %+v", d, got)
			}
			if st := w.status(); st.Tool != c.state {
				t.Errorf("the status says %q", st.Tool)
			}
			if w.open != "" {
				t.Error("an engine stays open")
			}
		})
	}
}

// The searcher has 64 MB: a list of 1 MB must not take fifty times more once read.
func TestAListOfTheToolThatGrows(t *testing.T) {
	sent := 0
	for name, does := range map[string]func(*web){
		"engines": func(w *web) { w.config = filled(`{"engines":[`, `{},`, `]}`) },
		"results": func(w *web) { w.says["bing"] = filled(`{"results":[`, `{},`, `]}`) },
		"an answer of 200 MB": func(w *web) {
			w.handle = func(rw http.ResponseWriter, _ *http.Request) {
				for part := bytes.Repeat([]byte(" "), bodyMax); ; {
					if _, err := rw.Write(part); err != nil {
						return
					}
					if sent += len(part); sent >= 200*bodyMax {
						return
					}
				}
			}
		},
		"failures": func(w *web) { w.says["bing"] = filled(`{"unresponsive_engines":[`, `[],`, `]}`) },
	} {
		w := newWeb(t)
		does(w)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got := w.question("old bridge", "", "bing")
		runtime.ReadMemStats(&after)
		mb := (after.TotalAlloc - before.TotalAlloc) >> 20
		if t.Logf("%s: %d MB", name, mb); mb > 40 || got.Outcome != websearch.OutcomeFound {
			t.Errorf("%s: %d MB, %+v", name, mb, got)
		}
	}
}

// The container comes back by itself after a crash. The searcher needs no word for it.
func TestTheToolComesBack(t *testing.T) {
	w := newWeb(t)
	w.tool.Close()
	if got := w.question("old bridge", "", "bing"); got.Web != websearch.WebFailed || w.status().Tool != ToolAbsent {
		t.Fatalf("%+v", got)
	}
	w.run()
	if got := w.question("old bridge", "", "bing"); got.Web != websearch.WebFound || w.status().Tool != ToolReady {
		t.Errorf("%+v", got)
	}
}

// A search sends 3 KB. A tool that sends more than the door lets through is doing something else.
func TestTwoSearchesCutInARow(t *testing.T) {
	w := newWeb(t)
	cut := func(yes string) {
		w.passed["www.bing.com"] = [2]string{"8192", yes}
		if yes == "in two" { // two connections that each stay under the limit of the door
			w.passed["www.bing.com"], w.conns["www.bing.com"] = [2]string{"12289", "no"}, 2
		} else if yes == "long, twice" { // the longest query and its second try
			w.passed["www.bing.com"], w.conns["www.bing.com"] = [2]string{"12288", "no"}, 2
		}
		if got := w.question("old bridge", "", "bing"); (got.Web == websearch.WebFound) != (yes == "no" || yes == "long, twice") {
			t.Errorf("%s: %+v", yes, got)
		}
		w.conns = map[string]int{}
	}
	cut("yes")
	cut("no")
	cut("in two")
	cut("long, twice")
	cut("yes")
	if st := w.status(); st.Tool != ToolReady {
		t.Fatalf("two cuts with a good search between: %+v", st)
	}
	cut("in two")
	w.pages()
	for range 2 {
		if got := w.question("old bridge", "", "bing", "brave"); got.Web != websearch.WebFailed || got.Asked != nil || len(w.pages()) != 0 || w.status().Tool != ToolStopped || w.status().ToolStopped != digestA {
			t.Errorf("%+v, %+v", got, w.status())
		}
		w.start()
	}
	w.o.ToolImage = "docker.io/searxng/searxng@" + digestA
	w.start()
	if w.status().Tool != ToolStopped {
		t.Error("the same image under the name of another registry is used")
	}
	w.o.ToolImage = "ghcr.io/searxng/searxng@" + digestB
	w.start()
	w.passed = map[string][2]string{}
	if got := w.question("old bridge", "", "bing"); got.Web != websearch.WebFound || w.status().Tool != ToolReady {
		t.Errorf("another image: %+v", got)
	}
	// It sends too much, then closes the line on the searcher.
	w.passed["www.bing.com"] = [2]string{"8192", "yes"}
	w.handle = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for range 2 {
		w.question("old bridge", "", "bing")
	}
	if st := w.status(); st.Tool != ToolStopped || st.ToolStopped != digestB {
		t.Errorf("%+v", st)
	}
}

// Only the kit names the tool, and by its digest.
func TestWhoNamesTheTool(t *testing.T) {
	w := newWeb(t)
	for _, image := range []string{"", "ghcr.io/searxng/searxng", "ghcr.io/searxng/searxng:latest", "ghcr.io/searxng/searxng@sha256:2b47", digestA, "x@" + digestA + "\n", "x@" + strings.ToUpper(digestA)} {
		w.o.ToolImage = image
		w.start()
		if got := w.question("old bridge", "", "bing"); got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFailed || got.Asked != nil || w.status().Tool != ToolUnnamed || len(w.lets) != 0 {
			t.Errorf("%q: %+v", image, got)
		}
	}
	for _, r := range []string{`{"do":"search","query":"old bridge","engines":[{"name":"bing","figure":20,"image":"` + digestB + `"}]}`,
		`{"do":"search","query":"old bridge","tool":"` + digestB + `"}`} {
		c, err := net.Dial("unix", w.socket())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(c, r)
		b, _ := io.ReadAll(c)
		c.Close()
		if !strings.Contains(string(b), errNotRequest.Error()) {
			t.Errorf("a request names an image and is answered %s", b)
		}
	}
}

func TestADoorThatOpensNoEngine(t *testing.T) {
	w := newWeb(t)
	w.no = true
	if got := w.question("old bridge", "", "bing", "brave"); got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFailed || got.Asked != nil || len(w.pages()) != 0 || w.status().WebSearchesToday != 0 {
		t.Errorf("%+v", got)
	}
}

// An engine that has less than 5 s left would look silent when it is only slow.
func TestTheEndOfTheTimeOfASearch(t *testing.T) {
	t.Parallel()
	w := newWeb(t)
	w.reply["en.wikipedia.org"] = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	w.handle = func(rw http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Second)
		_, _ = rw.Write(recorded["empty-bing"])
	}
	if got := w.question("old bridge", "facts", "bing", "brave"); len(got.Asked) != 1 || got.Web != websearch.WebNothingFound || len(w.pages()) != 1 {
		t.Errorf("%+v", got)
	}
}

// The tool can take a second to say which engines it has. That second is not the engine's.
func TestASlowListOfEngines(t *testing.T) {
	t.Parallel()
	w := newWeb(t)
	w.config = ""
	w.reply["en.wikipedia.org"] = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	w.handle = func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			time.Sleep(900 * time.Millisecond)
			_, _ = rw.Write(recorded["config"])
			return
		}
		select {
		case <-time.After(4800 * time.Millisecond):
			_, _ = rw.Write(recorded["bing"])
		case <-r.Context().Done():
		}
	}
	got := w.question("old bridge", "facts", "bing")
	if rest, _ := w.rest("bing"); rest != 0 || len(w.pages()) != 0 || got.Asked != nil || w.today("bing") != 0 {
		t.Errorf("%+v, and the engine rests %v", got, rest)
	}
}

// Two engines that take all their time, then the answer of the miner.
func TestTwoSlowEngines(t *testing.T) {
	t.Parallel()
	w := newWeb(t)
	var n int
	w.handle = func(rw http.ResponseWriter, r *http.Request) {
		page := r.PostForm.Get("engines")
		w.mu.Lock()
		n++
		w.mu.Unlock()
		time.Sleep(5 * time.Second)
		fmt.Fprintf(rw, `{"results":[],"unresponsive_engines":[[%q,"timeout"]]}`, page)
	}
	start := time.Now()
	got := w.question("old bridge", "", "bing", "brave")
	if d := time.Since(start); d > 11*time.Second || len(got.Asked) != 2 || got.Web != websearch.WebFailed || got.Outcome != websearch.OutcomeFound || n != 2 {
		t.Errorf("after %v: %+v", d, got)
	}
}
