package searcher

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The search tool is SearXNG as its authors publish it, started from the image that the kit names, with settings and nothing
// else. It runs beside the searcher, without network, and reads the pages of the web engines. Those pages are strangers', so
// what it says is held to a form here, and one that does not keep to it costs the web engines, never the open sources.

const (
	toolTime   = 5500 * time.Millisecond // for one engine: the tool gives up by itself after 5 s
	configTime = time.Second

	// Where the kit's containers put the two sockets.
	leaseSocket = "/data/search/lease/lease.sock"
	toolSocket  = "/data/search/tool/ask.sock"

	// ToolImageVariable holds the image that the kit starts the search tool from, digest included.
	ToolImageVariable = "DENDRA_SEARCH_TOOL_IMAGE"
)

// What the status says of the search tool.
const (
	ToolUnnamed = "unnamed"       // the kit named no image: the search uses the open sources only
	ToolStopped = "stopped"       // it sent too much, twice in a row
	ToolAbsent  = "absent"        // nothing listens on its socket
	ToolSilent  = "silent"        // something does, and gives no answer that can be read
	ToolOther   = "other_engines" // it does not have exactly the engines of this kit
	ToolReady   = "ready"
)

// enginePages are the two pages of each web engine by the names that the search tool gives them, and the site they are on.
var enginePages = map[string]struct{ web, news, host string }{
	"brave":      {"brave", "brave.news", searchdoor.Brave},
	"bing":       {"bing", "bing news", searchdoor.Bing},
	"duckduckgo": {"duckduckgo", "", searchdoor.DuckDuckGo}, // its news take two requests and one more site
}

// toolWords is what the search tool says of an engine that gave no list. They are English because the request asks for it.
var toolWords = map[string]answer{
	"too many requests":     tooMany,
	"access denied":         refused,
	"CAPTCHA":               refused,
	"timeout":               silent,
	"HTTP error":            silent,
	"HTTP connection error": silent,
	"HTTP protocol error":   silent,
	"server API error":      silent,
	"network error":         silent,
	"parsing error":         odd,
	"unexpected crash":      odd,
	"proxy error":           ourFault,
	"SSL error: certificate validation has failed": ourFault,
}

func meaning(text string) answer {
	if strings.HasPrefix(text, "Suspended") {
		return unsent
	}
	if a, ok := toolWords[text]; ok {
		return a
	}
	return unread
}

// markets gives a language the country that the engines want with it. Without one they take the country from the address of
// the machine, and the results would show where it is. The tool must know each of them, or it names none: it has "nb" and not "no"
// (dendra/onchain-staging/dendra_searcher_test.sh asks it for them all).
var markets = []string{
	"ar-EG", "bg-BG", "bn-BD", "ca-ES", "cs-CZ", "da-DK", "de-DE", "el-GR", "es-ES", "et-EE", "fa-IR", "fi-FI", "fr-FR", "he-IL",
	"hi-IN", "hr-HR", "hu-HU", "id-ID", "it-IT", "ja-JP", "ko-KR", "lt-LT", "lv-LV", "ms-MY", "nb-NO", "nl-NL", "pl-PL", "pt-BR",
	"ro-RO", "ru-RU", "sk-SK", "sl-SI", "sr-RS", "sv-SE", "ta-IN", "te-IN", "th-TH", "tl-PH", "tr-TR", "uk-UA", "ur-PK", "vi-VN",
	"zh-CN"}

// market is the language of a request. The tool's page for Bing leaves out three countries, the United States, Russia and
// China: another one of the same language is named there.
func market(lang, page string) string {
	at := "en-US"
	if lang == "no" { // Norwegian, whose usual written form is "nb"
		lang = "nb"
	}
	if i := slices.IndexFunc(markets, func(m string) bool { return m[:2] == lang }); i >= 0 {
		at = markets[i]
	}
	if other := map[string]string{"en-US": "en-GB", "ru-RU": "ru-KZ", "zh-CN": "zh-SG"}[at]; page == "bing" && other != "" {
		return other
	}
	return at
}

var imageDigest = regexp.MustCompile(`@(sha256:[0-9a-f]{64})$`)

// tool is the searcher's side of the search tool.
type tool struct {
	socket string
	lease  string // the door's socket that opens one engine
	digest string // of the image it runs from
	client *http.Client
}

// newTool returns nil when no image is named by its digest: a tool that nobody chose is not used.
func newTool(o Options) *tool {
	digest := imageDigest.FindStringSubmatch(o.ToolImage)
	if digest == nil {
		return nil
	}
	t := &tool{socket: o.Tool, lease: o.Lease, digest: digest[1]}
	if t.socket == "" {
		t.socket = toolSocket
	}
	if t.lease == "" {
		t.lease = leaseSocket
	}
	t.client = &http.Client{
		Transport:     &http.Transport{DialContext: t.dial, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: headerMax},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return t
}

var errNoTool = errors.New("the search tool has no socket")

// dial takes a socket and nothing else. The folder is the tool's to write: a link there would lead to another program.
func (t *tool) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	if info, err := os.Lstat(t.socket); err != nil || info.Mode().Type() != fs.ModeSocket {
		return nil, errNoTool
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", t.socket)
	if err != nil && ctx.Err() == nil {
		return nil, errNoTool // one that a stopped tool left behind
	}
	return c, err
}

var errToolAnswer = errors.New("the answer of the search tool cannot be read")

func (t *tool) call(ctx context.Context, path string, form url.Values, into any) error {
	method, body := http.MethodGet, ""
	if form != nil {
		method, body = http.MethodPost, form.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://search-tool"+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", Agent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, bodyMax+1))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK || len(b) > bodyMax || json.Unmarshal(b, into) != nil {
		return errToolAnswer
	}
	return nil
}

// state reads which engines the tool has. A name that it does not have makes it ask all its engines, and one more could be
// asked in the place of ours, so it must have the pages of enginePages and no other.
func (t *tool) state(ctx context.Context) string {
	ctx, stop := context.WithTimeout(ctx, configTime)
	defer stop()
	var c struct {
		Engines few[struct{ Name string }]
	}
	if err := t.call(ctx, "/config", nil, &c); errors.Is(err, errNoTool) {
		return ToolAbsent
	} else if err != nil {
		return ToolSilent
	}
	var has, wanted []string
	for _, e := range c.Engines {
		has = append(has, e.Name)
	}
	for _, page := range enginePages {
		wanted = append(wanted, page.web)
		if page.news != "" {
			wanted = append(wanted, page.news)
		}
	}
	slices.Sort(has)
	slices.Sort(wanted)
	if !slices.Equal(has, wanted) {
		return ToolOther
	}
	return ToolReady
}

func (s *Searcher) toolState(ctx context.Context) string {
	switch {
	case s.tool == nil:
		return ToolUnnamed
	case s.pace.stopped(s.tool.digest):
		return ToolStopped
	}
	return s.tool.state(ctx)
}

// toolSaid is an answer to one search. The tool gives it with the status 200 even when the engine failed.
type toolSaid struct {
	Results few[struct {
		Engine, Title, Content, URL string
		PublishedDate               string
	}]
	Failed few[[2]string] `json:"unresponsive_engines"` // a page and what happened
}

// search asks one page of one engine.
func (t *tool) search(ctx context.Context, text, page, language string) (said toolSaid, err error) {
	ctx, stop := context.WithTimeout(ctx, toolTime)
	defer stop()
	err = t.call(ctx, "/search", url.Values{"q": {text}, "engines": {page}, "format": {"json"}, "language": {language},
		"locale": {"en"}, "safesearch": {"2"}}, &said)
	return said, err
}

// of lists the results that the page asked for gave, under the name of its engine. Those that carry another name are dropped.
func (said toolSaid) of(page, engine string) (out []websearch.Result) {
	for _, r := range said.Results {
		if r.Engine != page {
			continue
		}
		text := r.Content
		if day, err := time.Parse("2006-01-02T15:04:05", r.PublishedDate); err == nil {
			text = day.Format("2 January 2006") + ". " + text
		}
		out = append(out, websearch.Result{Title: r.Title, Address: r.URL, Text: text, Via: engine})
	}
	return out
}
