package searcher

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// world stands for the sources, behind a door that takes any name. The recorded shapes of 22 December 2026 are in testdata,
// with made-up text: a real answer can hold the address of the machine that asked.
type world struct {
	*testing.T
	s     *Searcher
	state string
	dir   string // of the sockets, short: their paths have a limit
	mu    sync.Mutex
	clock time.Time
	asked []*http.Request
	names []string // what the door was asked for
	reply map[string]http.HandlerFunc
	cut   int    // bytes after which the door closes, 0 for never
	tls   uint16 // the last version of TLS that the sources speak, 0 for the newest
	o     Options
	roots *x509.CertPool
	close func() // gives the state folder back
}

func (w *world) socket() string { return filepath.Join(w.dir, "ask") }

func (w *world) now() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.clock }
func (w *world) after(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clock = w.clock.Add(d)
}

func (w *world) requests() []*http.Request {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.asked)
}

func (w *world) hosts() (out []string) {
	for _, r := range w.requests() {
		out = append(out, r.Host)
	}
	slices.Sort(out)
	return out
}

// start opens the searcher on what the state folder holds, as a new process does.
func (w *world) start() {
	w.Helper()
	if w.close != nil {
		w.close()
	}
	s, unlock, err := open(w.o, w.roots, w.now, func() float64 { return 0.5 })
	if err != nil {
		w.Fatal(err)
	}
	s.sleep = func(_ context.Context, d time.Duration) { w.after(d) }
	w.mu.Lock()
	defer w.mu.Unlock()
	w.s, w.close = s, unlock
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{T: t, state: t.TempDir(), clock: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC), reply: map[string]http.HandlerFunc{}}
	w.reply["en.wikipedia.org"] = w.file("wikipedia-en.json")
	w.reply["de.wikipedia.org"] = w.file("wikipedia-de.json")
	w.reply["globalvoices.org"] = w.file("globalvoices.xml")
	w.reply["api.met.no"] = w.file("metno.json")
	w.reply["api.github.com"] = w.file("github.json")
	w.reply["hn.algolia.com"] = w.file("hackernews.json")

	roots, cert := authority(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.asked = append(w.asked, r)
		host, _, _ := strings.Cut(r.Host, ":")
		handle := w.reply[host]
		w.mu.Unlock()
		if handle == nil {
			http.NotFound(rw, r)
			return
		}
		handle(rw, r)
	}))
	server.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS10, MaxVersion: w.tls}, nil
	}}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	dir, err := os.MkdirTemp("", "searcher")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	w.dir = dir
	door, err := net.Listen("unix", filepath.Join(dir, "door"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { door.Close() })
	go w.door(door, server.Listener.Addr().String())

	w.o = Options{Ask: filepath.Join(dir, "ask"), Door: filepath.Join(dir, "door"), State: w.state, Cards: 2,
		Lease: filepath.Join(dir, "lease"), Tool: filepath.Join(dir, "tool", "ask.sock")}
	w.roots = roots
	w.start()
	t.Cleanup(func() { w.close() })
	l, err := searchdoor.Listen(w.o.Ask)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		_ = searchdoor.Serve(l, callers, func(c net.Conn) {
			w.mu.Lock()
			s := w.s
			w.mu.Unlock()
			s.serve(c)
		})
	}()
	return w
}

func (w *world) door(l net.Listener, server string) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			b := make([]byte, 300)
			_, _ = io.ReadFull(c, b[:3])
			_, _ = c.Write([]byte{5, 0})
			_, _ = io.ReadFull(c, b[:5])
			n := int(b[4])
			if _, err := io.ReadFull(c, b[:n+2]); err != nil {
				return
			}
			w.mu.Lock()
			w.names = append(w.names, string(b[:n]))
			cut := int64(w.cut)
			w.mu.Unlock()
			out, err := net.Dial("tcp", server)
			if err != nil {
				return
			}
			defer out.Close()
			_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			go func() { _, _ = io.Copy(out, c); out.Close() }()
			if cut > 0 {
				_, _ = io.CopyN(c, out, cut)
				return
			}
			_, _ = io.Copy(c, out)
		}()
	}
}

func authority(t *testing.T) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "bench"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		DNSNames: []string{"*.wikipedia.org", "globalvoices.org", "*.globalvoices.org", "api.met.no", "api.github.com", "hn.algolia.com", "elsewhere.example"}}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (w *world) file(name string) http.HandlerFunc {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		w.Fatal(err)
	}
	kind := "application/json; charset=utf-8"
	if strings.HasSuffix(name, ".xml") {
		kind = "application/rss+xml; charset=UTF-8"
	}
	return says(200, kind, string(b))
}

func says(code int, kind, body string, header ...string) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", kind)
		for i := 0; i+1 < len(header); i += 2 {
			rw.Header().Set(header[i], header[i+1])
		}
		rw.WriteHeader(code)
		_, _ = io.WriteString(rw, body)
	}
}

func (w *world) ask(r Request) Reply {
	w.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 13*time.Second)
	defer stop()
	if r.Job == "" {
		r.Job = "job1766404800000"
	}
	reply, err := Ask(ctx, w.socket(), r)
	if err != nil {
		w.Fatal(err)
	}
	return reply
}

func TestEachKindHasItsSources(t *testing.T) {
	for _, c := range []struct {
		name  string
		r     Request
		hosts string
		first websearch.Result // its Text is a part of the one found
		n     int
	}{
		{"a question that does not say", Request{Query: "height of the Old Bridge"}, "en.wikipedia.org",
			websearch.Result{Title: "Old Bridge", Address: "https://en.wikipedia.org/wiki/Old_Bridge", Text: "49 metres"}, 2},
		{"facts, in German", Request{Query: "Höhe der Alten Brücke", Kind: "facts", Lang: "de"}, "de.wikipedia.org",
			websearch.Result{Title: "Alte Brücke", Address: "https://de.wikipedia.org/wiki/Alte_Br%C3%BCcke", Text: "49 Meter"}, 2},
		{"facts, in a language with no Wikipedia of its own here", Request{Query: "Old Bridge", Kind: "facts", Lang: "xx"}, "en.wikipedia.org",
			websearch.Result{Title: "Old Bridge", Address: "https://en.wikipedia.org/wiki/Old_Bridge"}, 2},
		{"news", Request{Query: "latest news about the harbour", Kind: "news"}, "en.wikipedia.org globalvoices.org",
			websearch.Result{Title: "A harbour town plants 400 trees", Address: "https://globalvoices.org/2026/12/21/a-harbour-town-plants-400-trees/", Text: "21 December 2026"}, 2},
		{"weather", Request{Query: "weather in London tomorrow", Kind: "weather"}, "api.met.no",
			websearch.Result{Title: "Forecast for London, England, United Kingdom, by the Norwegian Meteorological Institute",
				Address: "https://api.met.no/weatherapi/locationforecast/2.0/compact?lat=51.5085&lon=-0.1257", Text: "Wed 23 Dec: 2 to 9°C, rain 1.5 mm, wind 6 m/s"}, 1},
		{"code", Request{Query: "markdown parser", Kind: "code"}, "api.github.com hn.algolia.com",
			websearch.Result{Title: "example/marker", Address: "https://github.com/example/marker", Text: "1234 stars on GitHub, written in Go"}, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			if c.r.Kind == "news" {
				w.reply["en.wikipedia.org"] = w.file("current-events.json")
			}
			got := w.ask(c.r)
			if hosts := strings.Join(w.hosts(), " "); hosts != c.hosts {
				t.Errorf("asked %s, want %s", hosts, c.hosts)
			}
			if got.Outcome != websearch.OutcomeFound || got.Reason != "" || got.Web != "" || got.Asked != nil || len(got.Results) != c.n || got.At.Sub(w.now()).Abs() > time.Second {
				t.Fatalf("%+v", got)
			}
			if r := got.Results[0]; r.Title != c.first.Title || r.Address != c.first.Address || !strings.Contains(r.Text, c.first.Text) || r.Number != 1 || r.Via != "" {
				t.Errorf("%+v", r)
			}
			for _, r := range w.requests() {
				if r.Header.Get("User-Agent") != Agent || strings.Contains(Agent, "Mozilla") || r.Method != "GET" || r.TLS == nil || r.ProtoMajor != 1 {
					t.Error("a request that does not say who asks:", r.Header)
				}
			}
			if _, err := websearch.WriteEnvelope(websearch.Envelope{Answer: "An answer.", Status: websearch.StatusSearched, Rounds: []websearch.Round{{Query: c.r.Query, Kind: c.r.Kind,
				Lang: c.r.Lang, At: got.At, Outcome: got.Outcome, Web: got.Web, Asked: got.Asked, Results: got.Results}}}); err != nil {
				t.Error("the reply does not fit in an answer:", err)
			}
		})
	}
}

func TestTheEventsOfADay(t *testing.T) {
	w := newWorld(t)
	w.reply["en.wikipedia.org"] = w.file("current-events.json")
	got := w.ask(Request{Query: "news today", Kind: "news", SourcesOff: []string{"globalvoices"}})
	if hosts := w.hosts(); len(hosts) != 1 {
		t.Error("a source that the network file leaves out was asked:", hosts)
	}
	if len(got.Results) != 2 || got.Results[0].Title != "Events of Tuesday 22 December 2026" {
		t.Fatalf("%+v", got)
	}
	want := "The harbour of Example City opens again after a week of repairs. (The Example Times)\nA bridge of 1897 is listed as a monument. (Example Post)"
	if got.Results[0].Text != want {
		t.Errorf("the lines are\n%s", got.Results[0].Text)
	}
	if q := w.requests()[0].URL.Query().Get("titles"); q != "Portal:Current events/2026 December 22|Portal:Current events/2026 December 21|Portal:Current events/2026 December 20" {
		t.Error("asked for", q)
	}
	if got := w.ask(Request{Query: "news about volcanoes", Kind: "news"}); got.Outcome != websearch.OutcomeNothingFound || got.Reason != "" {
		t.Errorf("no source speaks of it: %+v", got)
	}
}

func TestTheEnglishWikipediaComesSecond(t *testing.T) {
	w := newWorld(t)
	if got := w.ask(Request{Query: "Alte Brücke", Lang: "de"}); len(got.Results) != 2 || strings.Join(w.names, " ") != "de.wikipedia.org" {
		t.Errorf("two pages are enough: %v %+v", w.names, got)
	}
	w.names = nil
	w.reply["de.wikipedia.org"] = says(200, "application/json", `{"batchcomplete":true}`)
	if got := w.ask(Request{Query: "Old Bridge", Lang: "de"}); got.Outcome != websearch.OutcomeFound || strings.Join(w.names, " ") != "de.wikipedia.org en.wikipedia.org" {
		t.Errorf("%v %+v", w.names, got)
	}
	w.reply["en.wikipedia.org"] = says(200, "application/json", `{"batchcomplete":true}`)
	if got := w.ask(Request{Query: "Old Bridge", Lang: "de"}); got.Outcome != websearch.OutcomeNothingFound || got.Reason != "" {
		t.Errorf("both have nothing: %+v", got)
	}
	w.reply["en.wikipedia.org"] = says(500, "text/plain", "")
	if got := w.ask(Request{Query: "Old Bridge", Lang: "de"}); got.Outcome != websearch.OutcomeFailed || got.Reason != websearch.ReasonUnavailable {
		t.Errorf("one has nothing and the other fails: %+v", got)
	}
}

func TestNothingFoundIsNotAFailure(t *testing.T) {
	const empty = `{"batchcomplete":true}`
	challengePage := "<html><title>Just a moment...</title><form action=/captcha></form></html>"
	for _, c := range []struct {
		name string
		say  http.HandlerFunc
		want websearch.Reason // "" is nothing found
		rest time.Duration
	}{
		{"nothing", says(200, "application/json", empty), "", 0},
		{"an error with the code 200", says(200, "application/json", `{"error":{"code":"internal_api_error","info":"x"}}`), websearch.ReasonUnavailable, 0},
		{"a refusal with the code 200", says(200, "application/json", `{"error":{"code":"ratelimited","info":"x"}}`), websearch.ReasonRefused, time.Hour},
		{"a captcha with the code 200", says(200, "text/html", challengePage), websearch.ReasonRefused, 24 * time.Hour},
		{"a captcha with the code 503", says(503, "text/html; charset=utf-8", challengePage), websearch.ReasonRefused, 24 * time.Hour},
		{"403", says(403, "text/plain", "no"), websearch.ReasonRefused, time.Hour},
		{"429 and a delay", says(429, "text/plain", "slow", "Retry-After", "7200"), websearch.ReasonRefused, 2 * time.Hour},
		{"429 and no delay", says(429, "application/json", empty), websearch.ReasonRefused, time.Hour},
		{"503 and a delay", says(503, "text/plain", "", "Retry-After", "600"), websearch.ReasonRefused, 10 * time.Minute},
		{"500", says(500, "application/json", empty), websearch.ReasonUnavailable, 0},
		{"404", says(404, "application/json", empty), websearch.ReasonUnavailable, 0},
		{"a web page", says(200, "text/html", "<html>hello</html>"), websearch.ReasonUnavailable, 0},
		{"JSON that is said to be a picture", says(200, "image/png", empty), websearch.ReasonUnavailable, 0},
		{"more than a source ever sends", says(200, "application/json", empty+strings.Repeat(" ", bodyMax)), websearch.ReasonUnavailable, 0},
		{"JSON cut in the middle", says(200, "application/json", `{"batchcomplete":tr`), websearch.ReasonUnavailable, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.reply["en.wikipedia.org"] = c.say
			got := w.ask(Request{Query: "Old Bridge"})
			if want := websearch.OutcomeFailed; c.want == "" && got.Outcome != websearch.OutcomeNothingFound || c.want != "" && got.Outcome != want || got.Reason != c.want {
				t.Fatalf("%+v", got)
			}
			st, err := AskStatus(context.Background(), w.socket())
			if err != nil {
				t.Fatal(err)
			}
			if r := st.Sources[0]; r.Name != "wikipedia" || (r.Resting != nil) != (c.rest > 0) {
				t.Errorf("the status says %+v", r)
			}
			if c.rest == 0 {
				return
			}
			n := len(w.requests())
			w.after(c.rest - time.Minute)
			if got := w.ask(Request{Query: "Old Bridge"}); got.Reason != websearch.ReasonResting || len(w.requests()) != n {
				t.Errorf("asked again %v after its refusal: %+v", c.rest-time.Minute, got)
			}
			w.after(time.Minute + time.Second)
			if w.ask(Request{Query: "Old Bridge"}); len(w.requests()) != n+1 {
				t.Error("it is not asked again after", c.rest)
			}
		})
	}
}

func TestHowLongASourceAsksToBeLeftAlone(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		header []string
		want   time.Duration
	}{
		{nil, time.Hour}, {[]string{"Retry-After", "120"}, 2 * time.Minute}, {[]string{"Retry-After", "0"}, time.Minute}, {[]string{"Retry-After", "-5"}, time.Hour},
		{[]string{"Retry-After", "99999999"}, 7 * 24 * time.Hour}, {[]string{"Retry-After", "99999999999999999999"}, time.Hour}, {[]string{"Retry-After", "soon"}, time.Hour},
		{[]string{"Retry-After", "Tue, 22 Dec 2026 15:00:00 GMT"}, 3 * time.Hour}, {[]string{"Retry-After", "Tue, 22 Dec 2020 15:00:00 GMT"}, time.Minute},
		{[]string{"X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1797941400"}, 10 * time.Minute}, // 12:10, as GitHub writes it
		{[]string{"X-RateLimit-Remaining", "4", "X-RateLimit-Reset", "1797941400"}, time.Hour},
	} {
		h := http.Header{}
		for i := 0; i < len(c.header); i += 2 {
			h.Set(c.header[i], c.header[i+1])
		}
		if got := restAsked(h, now); got != c.want {
			t.Errorf("%v: %v, want %v", c.header, got, c.want)
		}
	}
}

func TestASourceThatHasNoneLeftRests(t *testing.T) {
	w := newWorld(t)
	w.reply["api.github.com"] = func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("X-RateLimit-Remaining", "0")
		rw.Header().Set("X-RateLimit-Reset", fmt.Sprint(w.now().Add(5*time.Minute).Unix()))
		w.file("github.json")(rw, r)
	}
	r := Request{Query: "markdown parser", Kind: "code", SourcesOff: []string{"hackernews", "a source of a later kit"}}
	if got := w.ask(r); got.Outcome != websearch.OutcomeFound {
		t.Fatalf("%+v", got)
	}
	w.after(4 * time.Minute)
	if got := w.ask(r); got.Reason != websearch.ReasonResting || len(w.requests()) != 1 {
		t.Errorf("%+v", got)
	}
}

func TestAHostileAnswer(t *testing.T) {
	t.Run("a gigabyte once unpacked", func(t *testing.T) {
		w := newWorld(t)
		w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(rw)
			chunk := bytes.Repeat([]byte(" "), 1<<20)
			for range 1 << 10 {
				if _, err := z.Write(chunk); err != nil {
					return
				}
			}
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got := w.ask(Request{Query: "Old Bridge"})
		runtime.ReadMemStats(&after)
		if got.Outcome != websearch.OutcomeFailed || after.TotalAlloc-before.TotalAlloc > 32<<20 {
			t.Errorf("%+v, %d MB allocated", got, (after.TotalAlloc-before.TotalAlloc)>>20)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		w := newWorld(t)
		held := make(chan struct{})
		defer close(held)
		w.reply["en.wikipedia.org"] = func(http.ResponseWriter, *http.Request) { <-held }
		start := time.Now()
		got := w.ask(Request{Query: "Old Bridge"})
		if d := time.Since(start); got.Reason != websearch.ReasonTimeout || d < 5*time.Second || d > 7*time.Second {
			t.Errorf("%+v after %v", got, d)
		}
	})
	t.Run("a door that dies in the middle", func(t *testing.T) {
		w := newWorld(t)
		w.cut = 1500
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFailed || got.Reason != websearch.ReasonUnavailable {
			t.Errorf("%+v", got)
		}
	})
	t.Run("a certificate of nobody", func(t *testing.T) {
		w := newWorld(t)
		client, err := newClient(filepath.Join(w.dir, "door"), nil)
		if err != nil {
			t.Fatal(err)
		}
		w.s.client = client
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFailed || len(w.requests()) != 0 {
			t.Errorf("%+v", got)
		}
	})
	t.Run("an answer that breaks the reader", func(t *testing.T) {
		w := newWorld(t)
		w.reply["api.met.no"] = says(200, "application/json", `{"properties":{"timeseries":[{"time":"2026-12-22T12:00:00Z","data":{}},{"time":"9999-12-31T00:00:00Z","data":{"instant":{"details":{"air_temperature":1e300}}}}]}}`)
		if got := w.ask(Request{Query: "weather in London", Kind: "weather"}); got.Outcome == "" {
			t.Errorf("%+v", got)
		}
	})
	t.Run("headers without end", func(t *testing.T) {
		w := newWorld(t)
		answer := w.file("wikipedia-en.json")
		w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("X-Long", strings.Repeat("a", 256<<10))
			answer(rw, r)
		}
		if got := w.ask(Request{Query: "Old Bridge"}); got.Reason != websearch.ReasonUnavailable {
			t.Errorf("%+v", got)
		}
	})
	t.Run("a version of TLS that anyone can read", func(t *testing.T) {
		w := newWorld(t)
		w.tls = tls.VersionTLS11
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFailed || len(w.requests()) != 0 {
			t.Errorf("%+v", got)
		}
	})
}

// filled is an answer of one mebibyte at most that holds one piece as many times as it can.
func filled(before, one, after string) string {
	return before + strings.TrimSuffix(strings.Repeat(one, (bodyMax-len(before)-len(after))/len(one)), ",") + after
}

// eventsPage is an answer of Wikipedia about the events of the day of newWorld.
func eventsPage(text string) string {
	content, _ := json.Marshal(text)
	return `{"query":{"pages":[{"title":"Portal:Current events/2026 December 22","canonicalurl":"https://en.wikipedia.org/wiki/Portal:Current_events/2026_December_22",` +
		`"revisions":[{"slots":{"main":{"content":` + string(content) + `}}}]}]}}`
}

// The searcher has 64 MB. An answer of the size it takes must not become many times larger once read.
func TestAnAnswerThatGrows(t *testing.T) {
	wide := strings.Repeat("\ufdfa", 200_000) // one character, eighteen once folded
	for _, c := range []struct{ name, host, kind, body string }{
		{"pages", "en.wikipedia.org", "facts", filled(`{"query":{"pages":[`, `{},`, `]}}`)},
		{"revisions of a page", "en.wikipedia.org", "news", filled(`{"query":{"pages":[{"revisions":[`, `{},`, `]}]}}`)},
		{"lines of a day", "en.wikipedia.org", "news", eventsPage(strings.Repeat("*.\n", bodyMax/4))},
		{"a line of a day that grows", "en.wikipedia.org", "news", eventsPage("* " + wide + ".")},
		{"repositories", "api.github.com", "code", filled(`{"items":[`, `{},`, `]}`)},
		{"stories", "hn.algolia.com", "code", filled(`{"hits":[`, `{},`, `]}`)},
		{"hours of a forecast", "api.met.no", "weather", filled(`{"properties":{"timeseries":[`, `{},`, `]}}`)},
		{"items of a feed", "globalvoices.org", "news", filled(`<rss><channel>`, `<item/>`, `</channel></rss>`)},
		{"tags in tags", "globalvoices.org", "news", filled(`<rss><channel>`, `<a>`, ``)},
		{"tags in tags in an item", "globalvoices.org", "news", filled(`<rss><channel><item>`, `<a>`, ``)},
		{"attributes", "globalvoices.org", "news", filled(`<rss><channel><item `, `a="" `, `/></channel></rss>`)},
		{"a title that grows", "globalvoices.org", "news", `<rss><channel><item><title>` + wide + `</title></item></channel></rss>`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.reply[c.host] = says(200, map[bool]string{true: "application/json", false: "application/rss+xml"}[c.body[0] == '{'], c.body)
			r := Request{Query: "bridge in London", Kind: websearch.Kind(c.kind), SourcesOff: []string{"wikipedia", "globalvoices", "github", "hackernews", "metno"}}
			r.SourcesOff = slices.DeleteFunc(r.SourcesOff, func(name string) bool {
				return strings.Contains(strings.ReplaceAll(c.host, "algolia", "hackernews"), strings.TrimSuffix(name, "no"))
			})
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			got := w.ask(r)
			runtime.ReadMemStats(&after)
			mb := (after.TotalAlloc - before.TotalAlloc) >> 20
			t.Logf("%d MB for %d KB, %v", mb, len(c.body)>>10, time.Since(start).Round(time.Millisecond))
			if len(w.requests()) != 1 || got.Outcome == "" || mb > 60 {
				t.Errorf("%+v, %d requests, %d MB", got, len(w.requests()), mb)
			}
		})
	}
}

// A page of Wikipedia is written by anyone. The time to read one grows with its length, and with nothing else.
func TestTemplatesInTemplates(t *testing.T) {
	w := newWorld(t)
	w.reply["en.wikipedia.org"] = says(200, "application/json", eventsPage(strings.Repeat("{{", 200_000)+strings.Repeat("}}", 200_000)+"\n* The harbour opens again."))
	start := time.Now()
	got := w.ask(Request{Query: "news about the harbour", Kind: "news", SourcesOff: []string{"globalvoices"}})
	if d := time.Since(start); d > 7*time.Second || len(got.Results) != 1 || got.Results[0].Text != "The harbour opens again." {
		t.Errorf("%+v after %v", got, d)
	}
	stacks := make([]byte, 4<<20)
	if n := strings.Count(string(stacks[:runtime.Stack(stacks, true)]), "searcher.eventLines("); n != 0 {
		t.Error(n, "readers still at work")
	}
	for text, want := range map[string]string{
		"* One {{a|{{b}}|{{c|{{d}}}}}}two.": "One two.",
		"* One {{a\n|b}}two.":               "One two.",
		"* One {{a two.":                    "One {{a two.",
		"* One }}two.":                      "One }}two.",
		"* One {{a|{x}}} two.":              "One two.",
	} {
		if got := strings.Join(eventLines(text), "|"); strings.Join(strings.Fields(strings.ReplaceAll(got, "}", "")), " ") != strings.ReplaceAll(want, "}", "") {
			t.Errorf("%q gives %q, want %q", text, got, want)
		}
	}
}

// Whatever a source or the part of the engines does, the miner has his answer and the place at the socket is given back.
func TestAPartThatNeverEnds(t *testing.T) {
	t.Parallel()
	t.Run("an open source", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		held := make(chan struct{})
		defer close(held)
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFound {
			t.Fatalf("%+v", got)
		}
		w.s.sleep = func(context.Context, time.Duration) { <-held } // deaf to its time
		start := time.Now()
		got := w.ask(Request{Query: "Old Bridge"})
		if d := time.Since(start); got.Reason != websearch.ReasonTimeout || d < 5*time.Second || d > 7*time.Second {
			t.Errorf("%+v after %v", got, d)
		}
	})
	for name, deaf := range map[string]bool{"the engines, which stop when told": false, "the engines, which do not stop": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			held := make(chan struct{})
			defer close(held)
			w.s.web = func(ctx context.Context, _ question, _ *webTurn) webAnswer {
				if <-ctx.Done(); deaf {
					<-held
				}
				time.Sleep(50 * time.Millisecond) // it writes down what they said
				return webAnswer{asked: []websearch.Asked{{Engine: "bing", State: websearch.WebFailed}}}
			}
			start := time.Now()
			got := w.ask(Request{Query: "Old Bridge", Engines: three(20), PayeeMiners: 1})
			if d := time.Since(start); d < 11*time.Second || d > 12*time.Second || got.Outcome != websearch.OutcomeFound || got.Web != websearch.WebFailed || (len(got.Asked) == 0) != deaf {
				t.Errorf("%+v after %v", got, d)
			}
		})
	}
}

func TestAnIdleMinerLosesItsPlace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	start := time.Now()
	for range callers {
		c, err := net.Dial("unix", w.socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, `{"do":`)
	}
	for {
		if _, err := AskStatus(t.Context(), w.socket()); err == nil {
			break
		} else if time.Since(start) > 8*time.Second {
			t.Fatal("miners that say nothing keep every place:", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d := time.Since(start); d < 4*time.Second {
		t.Errorf("free after %v: the places were not all held", d)
	}
	// One that does not read its answer: a pipe keeps no byte for it.
	near, far := net.Pipe()
	defer near.Close()
	done := make(chan struct{})
	go func() { w.s.serve(far); close(done) }()
	_, _ = io.WriteString(near, `{"do":"status"}`+"\n")
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Error("a miner that does not read its answer keeps its place")
	}
}

func TestRedirects(t *testing.T) {
	for name, c := range map[string]struct {
		to   string
		want websearch.Outcome
	}{
		"to the same site":        {"https://en.wikipedia.org/again", websearch.OutcomeFound},
		"to another site":         {"https://elsewhere.example/w/api.php", websearch.OutcomeFailed},
		"to another open source":  {"https://fr.wikipedia.org/w/api.php", websearch.OutcomeFailed},
		"to the home":             {"https://192.168.1.1/", websearch.OutcomeFailed},
		"to the same without TLS": {"http://en.wikipedia.org/again", websearch.OutcomeFailed},
		"to another port":         {"https://en.wikipedia.org:8443/again", websearch.OutcomeFailed},
		"with a name":             {"https://who:you" + "@en.wikipedia.org/again", websearch.OutcomeFailed},
		"to nowhere":              {"", websearch.OutcomeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			answer := w.file("wikipedia-en.json")
			w.reply["elsewhere.example"] = answer
			w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/again" {
					answer(rw, r)
					return
				}
				rw.Header()["Location"] = []string{c.to}
				rw.WriteHeader(http.StatusFound)
			}
			if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != c.want {
				t.Errorf("%+v", got)
			}
			for _, name := range w.names {
				if name != "en.wikipedia.org" {
					t.Error("the door was asked for", name)
				}
			}
			w.eachRequestHasItsReceipt()
		})
	}
	t.Run("when the site must be left alone", func(t *testing.T) {
		w := newWorld(t)
		w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
			w.s.pace.rest(wikipedia, time.Hour) // refused to another search meanwhile
			http.Redirect(rw, r, "/again", http.StatusFound)
		}
		if got := w.ask(Request{Query: "Old Bridge"}); got.Reason != websearch.ReasonResting || len(w.requests()) != 1 {
			t.Errorf("%+v after %d requests", got, len(w.requests()))
		}
	})
	t.Run("without end", func(t *testing.T) {
		w := newWorld(t)
		w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
			http.Redirect(rw, r, "/w/api.php?x="+r.URL.Query().Get("x")+"1", http.StatusFound)
		}
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFailed || len(w.requests()) > 4 {
			t.Errorf("%+v after %d requests", got, len(w.requests()))
		}
		w.eachRequestHasItsReceipt()
		if d := w.now().Sub(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)); d < 3*wikipedia.gap {
			t.Errorf("four requests within %v: a redirect does not wait", d)
		}
	})
}

func (w *world) eachRequestHasItsReceipt() {
	w.Helper()
	var out strings.Builder
	if err := Receipts(w.state, &out); err != nil {
		w.Fatal(err)
	}
	if sent, n, counted := len(w.requests()), strings.Count(out.String(), "\n"), len(w.s.pace.r.Sources["wikipedia"].RecentMS); sent == 0 || n != sent || counted != sent {
		w.Errorf("%d requests left, %d receipts, %d counted", sent, n, counted)
	}
}

// Go reads the proxy of the environment once for each process, so this test has a process of its own.
func TestNoCookieAndNoProxy(t *testing.T) {
	const own = "SEARCHER_TEST_PROXY"
	if os.Getenv(own) == "" {
		c := exec.Command(os.Args[0], "-test.run=^TestNoCookieAndNoProxy$", "-test.count=1", "-test.v")
		c.Env = append(os.Environ(), own+"=http://127.0.0.1:9")
		for _, name := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
			c.Env = append(c.Env, name+"=http://127.0.0.1:9") // nobody listens: a request sent there fails
		}
		if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestNoCookieAndNoProxy") {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	if used, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: "en.wikipedia.org"}}); err != nil || used == nil {
		t.Fatal("the environment names no proxy, so this proves nothing:", used, err)
	}
	w := newWorld(t)
	answer := w.file("wikipedia-en.json")
	w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Set-Cookie", "who=you; Path=/")
		answer(rw, r)
	}
	for range 2 {
		if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFound {
			t.Fatalf("%+v", got)
		}
		w.after(time.Minute)
	}
	for _, r := range w.requests() {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			t.Error("a source is sent back what it said:", r.Header)
		}
	}
}

func TestAForecastHoldsWholeDays(t *testing.T) {
	w := newWorld(t)
	var steps []string
	for hour := range 10 * 24 {
		steps = append(steps, fmt.Sprintf(`{"time":%q,"data":{"instant":{"details":{"air_temperature":-12.4,"wind_speed":11}},"next_1_hours":{"summary":{"symbol_code":"heavysnowshowersandthunder_day"},"details":{"precipitation_amount":4.4}}}}`,
			w.now().Truncate(time.Hour).Add(time.Duration(hour)*time.Hour).Format(time.RFC3339)))
	}
	w.reply["api.met.no"] = says(200, "application/json", `{"properties":{"timeseries":[`+strings.Join(steps, ",")+`]}}`)
	got := w.ask(Request{Query: "weather in London", Kind: "weather"})
	if got.Outcome != websearch.OutcomeFound {
		t.Fatalf("%+v", got)
	}
	lines := strings.Split(got.Results[0].Text, "\n")
	for _, line := range lines[1:] {
		if !strings.HasSuffix(line, " mm, wind 11 m/s") {
			t.Errorf("a line cut in the middle: %q", line)
		}
	}
	if len(lines) < 6 || len(lines) > 9 {
		t.Errorf("%d lines: this forecast must be a little too long for a result", len(lines))
	}
}

func TestTheForecastIsKeptUntilItsEnd(t *testing.T) {
	w := newWorld(t)
	answer := w.file("metno.json")
	const changed = "Tue, 22 Dec 2026 11:50:14 GMT"
	w.reply["api.met.no"] = func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Expires", w.now().Add(30*time.Minute).Format(http.TimeFormat))
		rw.Header().Set("Last-Modified", changed)
		if r.Header.Get("If-Modified-Since") == changed {
			rw.WriteHeader(http.StatusNotModified)
			return
		}
		answer(rw, r)
	}
	r := Request{Query: "Wetter in London morgen", Kind: "weather", Lang: "de"}
	first := w.ask(r)
	w.after(29 * time.Minute)
	if again := w.ask(r); again.Outcome != websearch.OutcomeFound || len(w.requests()) != 1 {
		t.Error("asked again before the end of the forecast")
	}
	w.after(2 * time.Minute)
	again := w.ask(r)
	if n := len(w.requests()); n != 2 || w.requests()[1].Header.Get("If-Modified-Since") != changed {
		t.Fatal(n, "requests, and the second does not say what it has")
	}
	if first.Outcome != websearch.OutcomeFound || again.Outcome != websearch.OutcomeFound {
		t.Errorf("%+v\n%+v", first, again)
	}
	w.after(20 * time.Minute)
	if w.ask(r); len(w.requests()) != 2 {
		t.Error("an unchanged forecast is not kept again")
	}
	coordinate := regexp.MustCompile(`^-?\d+\.\d{4}$`)
	for _, name := range []string{"lat", "lon"} {
		if v := w.requests()[0].URL.Query().Get(name); !coordinate.MatchString(v) {
			t.Errorf("%s=%s: the service wants four decimals at most", name, v)
		}
	}
	if got := fourDecimals(45.749123); got != "45.7491" {
		t.Error("six decimals give", got)
	}
	if strings.Contains(w.requests()[0].URL.String(), "yon") {
		t.Error("the name of the place left the machine")
	}
	if got := w.ask(Request{Query: "weather forecast tomorrow", Kind: "weather"}); got.Outcome != websearch.OutcomeNothingFound || len(w.requests()) != 2 {
		t.Errorf("a question that names no place: %+v", got)
	}
}

func TestFiftyForecastsAreKept(t *testing.T) {
	w := newWorld(t)
	for i := range 3 * forecastsKept / 2 {
		if _, err := w.s.forecast(t.Context(), "job1", &url.URL{Scheme: "https", Host: "api.met.no", Path: "/", RawQuery: fmt.Sprint("lat=", i)}); err != nil {
			t.Fatal(i, err)
		}
		if w.after(time.Second); len(w.s.forecasts) > forecastsKept {
			t.Fatal(len(w.s.forecasts), "forecasts are kept")
		}
	}
	// Fifty of these would take all the memory.
	w.reply["api.met.no"] = says(200, "application/json", `{"properties":{"timeseries":[{"time":"2026-12-22T12:00:00Z","data":{"instant":{"details":{"air_temperature":1}},"next_1_hours":{"summary":{"symbol_code":"`+
		strings.Repeat("a", bodyMax/2)+`"}}}}]}}`)
	if _, err := w.s.forecast(t.Context(), "job1", &url.URL{Scheme: "https", Host: "api.met.no", Path: "/", RawQuery: "lat=long"}); err != errUnavailable {
		t.Error("a forecast ten times too long:", err)
	}
}

func TestTheFirstItemsOfAFeed(t *testing.T) {
	w := newWorld(t)
	var items string
	for i := range 60 {
		items += fmt.Sprintf("<item><title>The %dth harbour</title><link>https://globalvoices.org/%d</link></item>", i, i)
	}
	w.reply["globalvoices.org"] = says(200, "text/xml", "<rss><channel><title>The 99th</title>"+items+"</channel></rss>")
	r := Request{Query: "39th", Kind: "news", SourcesOff: []string{"wikipedia"}}
	if got := w.ask(r); len(got.Results) != 1 || got.Results[0].Title != "The 39th harbour" {
		t.Errorf("%+v", got)
	}
	for _, r.Query = range []string{"40th", "99th"} {
		if got := w.ask(r); got.Outcome != websearch.OutcomeNothingFound {
			t.Errorf("%s: %+v", r.Query, got)
		}
	}
	w.after(time.Hour)
	w.reply["globalvoices.org"] = says(200, "text/xml", "<rss><channel><item><title>Harbour</title></item><item>")
	if got := w.ask(Request{Query: "harbour", Kind: "news", SourcesOff: []string{"wikipedia"}}); got.Reason != websearch.ReasonUnavailable {
		t.Errorf("a feed cut in the middle: %+v", got)
	}
	// Cut between two articles.
	if got, err := readFeed([]byte("<rss><channel><item><title>The harbour</title></item>")); err == nil {
		t.Error("half a feed is taken for a whole one:", got)
	}
}

func TestTheFeedIsKeptHalfAnHour(t *testing.T) {
	w := newWorld(t)
	r := Request{Query: "trees harbour", Kind: "news", SourcesOff: []string{"wikipedia"}}
	for i, c := range []struct {
		wait time.Duration
		n    int
	}{{0, 1}, {29 * time.Minute, 1}, {2 * time.Minute, 2}} {
		w.after(c.wait)
		if got := w.ask(r); got.Outcome != websearch.OutcomeFound || len(w.requests()) != c.n {
			t.Errorf("question %d: %d requests, want %d: %+v", i+1, len(w.requests()), c.n, got)
		}
	}
}

func TestOneRequestAtATimeForASource(t *testing.T) {
	w := newWorld(t)
	held, arrived := make(chan struct{}), make(chan struct{}, 4)
	answer := w.file("wikipedia-en.json")
	w.reply["en.wikipedia.org"] = func(rw http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-held
		answer(rw, r)
	}
	first := make(chan Reply, 1)
	go func() { first <- w.ask(Request{Query: "Old Bridge"}) }()
	<-arrived
	start := time.Now()
	second := w.ask(Request{Query: "Old Bridge"})
	if d := time.Since(start); second.Reason != websearch.ReasonBusy || d < 2500*time.Millisecond || d > 4*time.Second {
		t.Errorf("the second card gets %+v after %v", second, d)
	}
	if len(arrived) != 0 {
		t.Error("two requests at once to one source")
	}
	close(held)
	if got := <-first; got.Outcome != websearch.OutcomeFound {
		t.Errorf("%+v", got)
	}
}

func TestTwoMinersShareOneCounter(t *testing.T) {
	w := newWorld(t)
	var both sync.WaitGroup
	var mu sync.Mutex
	counts := map[websearch.Reason]int{}
	for range 2 {
		both.Go(func() {
			for range searchesAnHour/2 + 5 {
				got := w.ask(Request{Query: "no town at all", Kind: "weather"}) // nothing leaves
				mu.Lock()
				counts[got.Reason]++
				mu.Unlock()
			}
		})
	}
	both.Wait()
	if counts[""] != searchesAnHour || counts[websearch.ReasonPace] != 10 {
		t.Errorf("%v, want %d searches in the hour for the two", counts, searchesAnHour)
	}
}

func TestAQueryThatMustNotLeave(t *testing.T) {
	w := newWorld(t)
	for query, want := range map[string]websearch.Reason{"": websearch.ReasonFiltered, " !? ": websearch.ReasonFiltered,
		"restaurants open now near me": websearch.ReasonFiltered, strings.Repeat("a", 201): websearch.ReasonTooLong} {
		if got := w.ask(Request{Query: query}); got.Outcome != websearch.OutcomeFailed || got.Reason != want {
			t.Errorf("%q: %+v", query, got)
		}
	}
	if len(w.requests()) != 0 {
		t.Error("something left")
	}
	w.ask(Request{Query: "!bing :fr height"})
	if q := w.requests()[0].URL.Query().Get("gsrsearch"); q != "bing fr height" {
		t.Errorf("the source reads %q", q)
	}
}

func TestTheSocketTakesTwoWords(t *testing.T) {
	w := newWorld(t)
	send := func(line string) string {
		c, err := net.Dial("unix", w.socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(8 * time.Second))
		_, _ = io.WriteString(c, line+"\n")
		answer, _ := bufio.NewReader(c).ReadString('\n')
		return answer
	}
	for _, line := range []string{`{"do":"open","query":"Old Bridge"}`, `{"query":"Old Bridge"}`, `{"do":"Search","query":"Old Bridge"}`, `{"do":"search","query":"Old Bridge","url":"https://example.org"}`,
		`{"do":"status","query":"Old Bridge"}`, `{"do":"search","query":"Old Bridge","kind":"images"}`, `{"do":"search","query":"Old Bridge","lang":"fr.evil"}`,
		`{"do":"search","query":"Old Bridge","engines":[{"name":"bing","figure":20},{"name":"bing","figure":20}]}`,
		`{"do":"search","query":"Old Bridge","engines":[{"name":"Old Bridge","figure":20}]}`, `{"do":"search","query":"Old Bridge","engines":[{"name":"bing","figure":-1}]}`,
		`{"do":"search","query":"Old Bridge","payee_miners":-1}`, `[]`, `Old Bridge`, `{"do":"search","query":"` + strings.Repeat("Old Bridge ", 2000) + `"}`} {
		answer := send(line)
		var r Reply
		if json.Unmarshal([]byte(answer), &r) != nil || r.Error == "" || r.Outcome != websearch.OutcomeFailed || strings.Contains(answer, "Bridge") {
			t.Errorf("%.80s: answered %s", line, answer)
		}
	}
	if len(w.requests()) != 0 {
		t.Error("something left")
	}
	if answer := send(`{"do":"status"}`); !strings.Contains(answer, `"cards":2`) || !strings.Contains(answer, `"name":"hackernews"`) {
		t.Error("the status is", answer)
	}
	if answer := send(`{"do":"search","query":"Old Bridge"}`); !strings.Contains(answer, `"outcome":"found"`) {
		t.Error("a plain search is answered", answer)
	}
}

func TestThePlaceOfTheWebEngines(t *testing.T) {
	engines := []Engine{{"bing", 20}, {"brave", 20}}
	w := newWorld(t)
	if got := w.ask(Request{Query: "Old Bridge", Engines: engines, PayeeMiners: 1}); got.Web != websearch.WebFailed || got.Asked != nil || got.Outcome != websearch.OutcomeFound {
		t.Errorf("engines are named and this kit has none: %+v", got)
	}
	called := 0
	var gave webAnswer
	w.s.web = func(_ context.Context, q question, turn *webTurn) webAnswer {
		called++
		if q.text != "Old Bridge" {
			t.Error("the engines are not told the query")
		}
		if _, ok := turn.take("bing"); !ok {
			t.Error("bing cannot be asked")
		}
		turn.heard("bing", answered)
		return gave
	}
	if got := w.ask(Request{Query: "Old Bridge"}); called != 0 || got.Web != websearch.WebNotAsked {
		t.Errorf("no engine was named, and %d were asked: %+v", called, got)
	}
	if got := w.ask(Request{Query: "Old Bridge", Engines: engines}); called != 0 || got.Web != websearch.WebFailed || got.Asked != nil {
		t.Errorf("nobody knows how many machines share the address: %+v", got)
	}
	bing := []websearch.Asked{{Engine: "bing", State: websearch.WebFound}}
	gave = webAnswer{asked: bing, results: []websearch.Result{{Title: "A bridge", Address: "https://example.org/a", Text: "text", Via: "bing"},
		{Title: "Another engine's", Address: "https://example.org/b", Text: "text", Via: "brave"}, {Title: "No engine's", Address: "https://example.org/c", Text: "text"}}}
	got := w.ask(Request{Query: "Old Bridge", Engines: engines, PayeeMiners: 1})
	if called != 1 || got.Web != websearch.WebFound || !slices.Equal(got.Asked, bing) || len(got.Results) != 3 || got.Results[0].Via != "bing" || got.Results[1].Via != "" {
		t.Errorf("%+v", got)
	}
	w.after(time.Minute)
	w.s.web = func(context.Context, question, *webTurn) webAnswer {
		panic("a page of another shape")
	}
	if got := w.ask(Request{Query: "Old Bridge", Engines: engines, PayeeMiners: 1, Job: "job3"}); got.Web != websearch.WebFailed || got.Outcome != websearch.OutcomeFound {
		t.Errorf("a fault in the engines' part: %+v", got)
	}
	w.after(time.Minute)
	if turn, why := w.s.pace.web(webAsk{engines: engines, payeeMiners: 1, site: true}); why != "" {
		t.Error("the turn was not given back:", why)
	} else {
		turn.done()
	}
}

// Every way a search can end, then every file of the searcher.
func TestNoWordOfAQueryIsKept(t *testing.T) {
	w := newWeb(t)
	w.handle = says(200, "application/json", `{"results":[],"unresponsive_engines":[["Zanzibarquery","Zanzibarquery"]]}`)
	w.reply["en.wikipedia.org"] = says(429, "text/plain", "no Zanzibarquery")
	w.reply["api.github.com"] = says(200, "text/html", "captcha Zanzibarquery")
	w.reply["hn.algolia.com"] = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	var said []string
	for _, kind := range []websearch.Kind{"", "news", "weather", "code"} {
		w.after(time.Minute)
		q := "Zanzibarquery near London " + map[websearch.Kind]string{"": "bridge", "news": "tower", "weather": "", "code": "river"}[kind] // the engines have a query once when it may be refused
		got := w.ask(Request{Query: q, Kind: kind, Account: "dendra1account", Job: "job Zanzibarquery " + string(kind), Engines: three(20), PayeeMiners: 1})
		said = append(said, got.Error)
	}
	if n := len(w.pages()); n < 3 {
		t.Error("only", n, "searches of the engines")
	}
	st, err := AskStatus(context.Background(), w.socket())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(st)
	said = append(said, string(b))
	files := 0
	err = filepath.WalkDir(w.state, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		if info, err := d.Info(); err != nil || info.Mode().Perm() != 0o600 {
			t.Error("others of the machine can read", path, info.Mode(), err)
		}
		b, err := os.ReadFile(path)
		said = append(said, path+"\n"+string(b))
		return err
	})
	if err != nil || files < 3 {
		t.Fatal(files, "files", err)
	}
	for _, text := range said {
		if strings.Contains(strings.ToLower(text), "zanzibar") || strings.Contains(text, "London") || strings.Contains(text, "account") && !strings.Contains(text, "Accounts") || strings.Contains(text, "dendra1") {
			t.Error("a word of a query or an account is kept:", text)
		}
	}
	for err := range map[error]bool{errUnavailable: true, errNotRequest: true, failure{websearch.ReasonRefused, time.Hour}: true} {
		if strings.Contains(err.Error(), "http") {
			t.Error("an error with an address:", err)
		}
	}
}

// A machine that starts with a flat battery has a wrong clock until the network gives it the time.
func TestAClockThatCannotBeRight(t *testing.T) {
	w := newWorld(t)
	right := w.now()
	w.after(-7 * 365 * 24 * time.Hour)
	st, err := AskStatus(t.Context(), w.socket())
	if err != nil || !strings.Contains(st.Error, "2019-12-24") || !strings.Contains(st.Error, "timedatectl") {
		t.Errorf("the status: %q %v", st.Error, err)
	}
	if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFailed || len(w.requests()) != 0 {
		t.Errorf("%+v", got)
	}
	w.after(right.Sub(w.now()))
	if got := w.ask(Request{Query: "Old Bridge"}); got.Outcome != websearch.OutcomeFound {
		t.Errorf("the clock is right again: %+v", got)
	}
}

func TestTwoSearchersCannotShareAFolder(t *testing.T) {
	w := newWorld(t)
	if _, _, err := open(Options{State: w.state, Cards: 1}, nil, time.Now, anyLevel); err == nil || !strings.Contains(err.Error(), w.state) {
		t.Error("a second searcher on the same record:", err)
	}
	for _, o := range []Options{{Cards: 0}, {Cards: 300}, {Cards: 1, Machines: -1}} {
		o.State = t.TempDir()
		if _, _, err := open(o, nil, time.Now, anyLevel); err == nil || !strings.Contains(err.Error(), "--") {
			t.Errorf("%+v: %v", o, err)
		}
	}
}
