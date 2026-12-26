package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// shareBench is a searchShare on its own folder, clock and network file.
type shareBench struct {
	*searchShare
	dir  string
	log  *syncBuf
	at   time.Time
	file string
	fail error
}

func newShareBench(t *testing.T, mode, dir string) *shareBench {
	t.Helper()
	b := &shareBench{dir: dir, log: &syncBuf{}, at: time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC)}
	b.open(mode)
	return b
}

// open is also a restart.
func (b *shareBench) open(mode string) {
	b.searchShare = newSearchShare(mode, []string{everyModel}, "https://net.example/info", b.dir, b.log.logf)
	b.now = func() time.Time { return b.at }
	b.fetch = func(context.Context, string) (string, error) { return b.file, b.fail }
	b.load()
}

func (b *shareBench) warnings() int { return strings.Count(b.log.String(), "It may refuse the miners") }

func round(asked ...websearch.Asked) websearch.Round {
	return websearch.Round{Web: websearch.WebOf(asked), Asked: asked}
}

func did(engine string, state websearch.WebState) websearch.Asked {
	return websearch.Asked{Engine: engine, State: state}
}

// The switch shows when at least half of the distinct miners that answered in 24 hours can search.
func TestHalfOfTheMinersCanSearch(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	expect := func(when string, want bool) {
		t.Helper()
		if kind, _ := b.announced(""); (kind != "") != want {
			t.Errorf("%s: announced %q, want %v", when, kind, want)
		}
	}
	expect("nobody answered", false)
	b.answered("old1", false, noProof, "")
	expect("one miner of today", false)
	b.answered("new1", true, noProof, "")
	expect("one of two", true)
	for range 5 {
		b.answered("new1", true, noProof, "")
	}
	b.answered("old2", false, noProof, "")
	expect("one of three, however often it answers", false)
	b.answered("new2", true, noProof, "")
	expect("two of four", true)
	b.answered("new2", true, badProof, "")
	expect("an envelope that does not open", false)
	b.answered("new2", true, noProof, "")
	expect("it says again that it can, and proved that it cannot", false)
	b.answered("new2", true, goodProof, "")
	expect("its envelope opens", true)
	b.open(webSearchSources)
	expect("after a restart", true)
	b.at = b.at.Add(23 * time.Hour)
	b.answered("old1", false, noProof, "")
	b.at = b.at.Add(2 * time.Hour)
	expect("the others are over 24 hours old", false)
	b.answered("new1", true, noProof, "")
	expect("one of two again", true)

	b.at = b.at.Add(48 * time.Hour)
	b.answered("new3", true, badProof, "")
	b.at = b.at.Add(25 * time.Hour)
	b.answered("new3", true, noProof, "")
	expect("a bad envelope is forgotten after a day", true)
}

func TestTheNumberOfMinersIsBounded(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	for i := range maxSharedMiners + 40 {
		b.at = b.at.Add(time.Second)
		b.answered(fmt.Sprintf("m%d", i), i >= 40, noProof, "")
	}
	b.answered(strings.Repeat("x", 500), true, noProof, "")
	b.answered("a name\nwith a line", true, noProof, "")
	if n := len(b.miners); n != maxSharedMiners {
		t.Errorf("%d miners are kept, want %d", n, maxSharedMiners)
	}
	if _, kept := b.miners["m39"]; kept || !b.miners[fmt.Sprintf("m%d", maxSharedMiners+39)].Can {
		t.Error("the oldest does not leave first")
	}
	info, err := os.Stat(filepath.Join(b.dir, shareFile))
	if err != nil || info.Size() > maxShareFile {
		t.Errorf("the file: %v, %v", info, err)
	}
	b.open(webSearchSources)
	if len(b.miners) != maxSharedMiners {
		t.Errorf("%d miners after a restart", len(b.miners))
	}
}

// The network file opens the engines, not the variable.
func TestTheNetworkFileOpensTheEngines(t *testing.T) {
	b := newShareBench(t, webSearchAny, t.TempDir())
	b.answered("new1", true, noProof, "")
	expect := func(when string, offer seal.Offer, engines ...string) {
		t.Helper()
		kind, got := b.announced("")
		want := map[seal.Offer]string{seal.OfferSearch: "sources", seal.OfferSearchAny: "web"}[offer]
		if b.offer() != offer || kind != want || !reflect.DeepEqual(got, engines) {
			t.Errorf("%s: offer %d, announced %q %q, want %d %q", when, b.offer(), kind, got, offer, engines)
		}
	}
	read := func(file string, fail error) {
		b.file, b.fail = file, fail
		b.readNetworkFile(context.Background())
	}
	expect("never read", seal.OfferSearch)
	read("WEB_SEARCH=brave:20,bing:20,duckduckgo:20\n", nil)
	expect("all open", seal.OfferSearchAny, "brave", "bing", "duckduckgo")
	b.open(webSearchAny)
	expect("after a restart", seal.OfferSearchAny, "brave", "bing", "duckduckgo")
	read("WEB_SEARCH=google:20,bing:x,duckduckgo:20:9999\n", nil)
	expect("an unknown name and an entry that cannot be read", seal.OfferSearchAny, "duckduckgo")
	read("WEB_SEARCH=none\n", nil)
	expect("closed", seal.OfferSearch)
	read("WEB_SEARCH=bing:20\n", nil)
	read("KIT_VERSION=3\n", nil)
	expect("no line", seal.OfferSearch)
	read("WEB_SEARCH=bing:20\n", nil)
	b.at = b.at.Add(time.Hour)
	read("", errors.New("no answer"))
	expect("a failed read keeps the last one", seal.OfferSearchAny, "bing")
	b.at = b.at.Add(2*time.Hour + time.Second)
	b.answered("new1", true, noProof, "")
	expect("the last read is over 3 hours old", seal.OfferSearch)
	b.at = b.at.Add(-10 * time.Hour)
	b.answered("new1", true, noProof, "")
	expect("a read in the future is none", seal.OfferSearch)

	b.at = b.at.Add(10 * time.Hour)
	b.open(webSearchSources)
	read("WEB_SEARCH=bing:20\n", nil)
	b.answered("new1", true, noProof, "")
	expect("the variable says sources", seal.OfferSearch)
}

func TestTheStatesOfEachEngine(t *testing.T) {
	b := newShareBench(t, webSearchAny, t.TempDir())
	b.asked([]websearch.Round{round(did("brave", websearch.WebFailed), did("bing", websearch.WebFound))})
	if b.engines["brave"].Last != "x" || b.engines["bing"].Last != "f" {
		t.Fatalf("one failure and one success are kept as %+v", b.engines)
	}
	b.asked([]websearch.Round{{Web: websearch.WebFailed}, {Web: websearch.WebNotAsked}, round(did("google", websearch.WebFound))})
	if b.engines["brave"].Last != "x" || b.engines["bing"].Last != "f" || len(b.engines) != 2 {
		t.Fatalf("a round without a list, or with an unknown engine, is counted: %+v", b.engines)
	}

	b = newShareBench(t, webSearchAny, t.TempDir())
	for day := range 14 { // ten questions in ten days, then four more
		b.at = b.at.Add(24 * time.Hour)
		b.asked([]websearch.Round{round(did("brave", websearch.WebNothingFound))})
		b.open(webSearchAny) // each day has its restart
		if want := min(1, max(0, day-8)); b.warnings() != want {
			t.Fatalf("day %d: %d warnings, want %d\n%s", day+1, b.warnings(), want, b.log.String())
		}
	}
	for range 12 {
		b.asked([]websearch.Round{round(did("brave", websearch.WebFound))})
	}
	if b.warnings() != 1 || b.engines["brave"].Warned {
		t.Fatalf("12 found in the last 20: %+v, %d warnings", b.engines["brave"], b.warnings())
	}
	for range 15 {
		b.asked([]websearch.Round{round(did("brave", websearch.WebFailed))})
	}
	if b.warnings() != 2 || len(b.engines["brave"].Last) != engineStates {
		t.Errorf("it fails again after it recovered: %d warnings, %+v", b.warnings(), b.engines["brave"])
	}
}

func TestAReopenedEngineStartsAgain(t *testing.T) {
	b := newShareBench(t, webSearchAny, t.TempDir())
	read := func(file string) { b.file = file; b.readNetworkFile(context.Background()) }
	read("WEB_SEARCH=brave:20,bing:20")
	for range 12 {
		b.asked([]websearch.Round{round(did("brave", websearch.WebFailed), did("bing", websearch.WebFailed))})
	}
	read("WEB_SEARCH=brave:20,bing:20")
	if len(b.engines["brave"].Last) != 12 || b.warnings() != 2 {
		t.Fatalf("a read that changes nothing: %+v, %d warnings", b.engines, b.warnings())
	}
	read("WEB_SEARCH=bing:20")
	b.open(webSearchAny)
	read("WEB_SEARCH=brave:20:77,bing:20")
	if b.engines["brave"].Last != "" || b.engines["brave"].Warned || len(b.engines["bing"].Last) != 12 {
		t.Errorf("brave was closed then opened: %+v", b.engines)
	}
	b.at = b.at.Add(5 * time.Hour) // unread for long is not closed
	read("WEB_SEARCH=brave:20:77,bing:20")
	if len(b.engines["bing"].Last) != 12 {
		t.Errorf("a late read forgets the states: %+v", b.engines)
	}
}

// A file that is missing, cut or forged costs the counts at most.
func TestADamagedShareFile(t *testing.T) {
	whole := newShareBench(t, webSearchAny, t.TempDir())
	whole.file = "WEB_SEARCH=bing:20"
	whole.readNetworkFile(context.Background())
	whole.answered("new1", true, noProof, "")
	whole.asked([]websearch.Round{round(did("bing", websearch.WebFound))})
	good, err := os.ReadFile(filepath.Join(whole.dir, shareFile))
	if err != nil {
		t.Fatal(err)
	}
	now := whole.at.Unix()
	for name, file := range map[string]string{
		"empty": "", "cut": string(good[:len(good)/2]), "null": "null", "a list": "[]", "wrong types": `{"miners":{"a":3}}`,
		"another version": strings.Replace(string(good), `"version":1`, `"version":2`, 1),
		"too long":        string(good) + strings.Repeat(" ", maxShareFile),
		"forged": fmt.Sprintf(`{"version":1,"miners":{"a b":{"at":%d,"can":true},"later":{"at":%d,"can":true},"":{"at":%d,"can":true},"old":{"at":-5,"can":true}},`+
			`"engines":{"google":{"last":"fff"},"brave":{"last":"%s","warned":true}},"read":%d,"open":["google","bing","bing"]}`, now, now+90_000, now, strings.Repeat("fz!", 5000), now+999_999),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, shareFile), []byte(file), 0600); err != nil {
				t.Fatal(err)
			}
			b := newShareBench(t, webSearchAny, dir)
			if kind, engines := b.announced(""); kind != "" || engines != nil || b.offer() != seal.OfferSearch {
				t.Errorf("announced %q %q, offer %d", kind, engines, b.offer())
			}
			for engine, seen := range b.engines {
				if engine != "brave" || len(seen.Last) > engineStates || strings.Trim(seen.Last, "fnx") != "" {
					t.Errorf("%s keeps %q", engine, seen.Last)
				}
			}
			b.answered("new1", true, noProof, "")
			b.open(webSearchAny)
			if kind, _ := b.announced(""); kind != "sources" {
				t.Errorf("it does not write again: %q", kind)
			}
		})
	}
	t.Run("a forged list of engines", func(t *testing.T) {
		dir := t.TempDir()
		file := fmt.Sprintf(`{"version":1,"miners":{"new1":{"at":%d,"can":true},"later":{"at":%d,"can":true}},"read":%d,"open":["google","bing","bing"]}`, now, now+90_000, now)
		if err := os.WriteFile(filepath.Join(dir, shareFile), []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
		b := newShareBench(t, webSearchAny, dir)
		if kind, engines := b.announced(""); kind != webSearchAny || strings.Join(engines, " ") != "bing" {
			t.Errorf("announced %q %q", kind, engines)
		}
		if _, kept := b.miners["later"]; kept { // it would never be the oldest, and would keep its place for ever
			t.Error("a miner that answered tomorrow is counted")
		}
	})
	t.Run("a write never touches the file in place", func(t *testing.T) {
		dir := t.TempDir()
		b, before := newShareBench(t, webSearchAny, dir), filepath.Join(dir, "before")
		b.answered("new1", true, noProof, "")
		if err := os.Link(filepath.Join(dir, shareFile), before); err != nil {
			t.Fatal(err)
		}
		old := readFile(t, before)
		b.answered("new2", true, noProof, "")
		if readFile(t, before) != old || readFile(t, filepath.Join(dir, shareFile)) == old {
			t.Error("a stop during the write would leave half a file")
		}
	})
	t.Run("a folder that cannot be written", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		os.WriteFile(file, nil, 0600)
		b := newShareBench(t, webSearchAny, filepath.Join(file, "x"))
		for range 5 {
			b.answered("new1", true, noProof, "")
		}
		if kind, _ := b.announced(""); kind != "sources" || strings.Count(b.log.String(), "cannot be saved") != 1 {
			t.Errorf("announced %q, log %q", kind, b.log.String())
		}
	})
	t.Run("a write that was cut", func(t *testing.T) {
		left := filepath.Join(whole.dir, ".writing-123")
		os.WriteFile(left, []byte("x"), 0600)
		whole.open(webSearchAny)
		if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) || !whole.miners["new1"].Can {
			t.Errorf("the piece stays (%v), or the counts are lost", err)
		}
	})
}

func TestTheShareIsUsedByManyAtOnce(t *testing.T) {
	b := newShareBench(t, webSearchAny, t.TempDir())
	b.file = "WEB_SEARCH=bing:20"
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() {
			for range 5 {
				b.answered(fmt.Sprintf("m%d", i), true, goodProof, "")
				b.asked([]websearch.Round{round(did("bing", websearch.WebFound))})
				b.readNetworkFile(context.Background())
				b.announced("")
				b.offer()
			}
		})
	}
	all.Wait()
	b.open(webSearchAny)
	if len(b.miners) != 8 || len(b.engines["bing"].Last) != engineStates {
		t.Errorf("%d miners and %q on disk", len(b.miners), b.engines["bing"].Last)
	}
}

func TestTheNetworkFileIsReadOverTLSOnly(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "WEB_SEARCH=bing:20") }))
	defer plain.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprint(w, "WEB_SEARCH=bing:20")
		case "/again":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/down":
			http.Redirect(w, r, plain.URL, http.StatusFound)
		case "/long":
			fmt.Fprint(w, strings.Repeat("#", maxNetworkFile+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	read := networkFileReader(server.Client().Transport)
	for path, ok := range map[string]bool{"/ok": true, "/again": true, "/down": false, "/long": false, "/none": false} {
		text, err := read(context.Background(), server.URL+path)
		if (err == nil) != ok || ok && text != "WEB_SEARCH=bing:20" || !ok && text != "" {
			t.Errorf("%s: %q, %v", path, text, err)
		}
	}
	if _, err := read(context.Background(), plain.URL); err == nil {
		t.Error("an http address is read")
	}
}

// A gateway without a home keeps its counts in memory. The folder it was started from is not its own.
func TestAShareWithoutAFolder(t *testing.T) {
	dir := t.TempDir()
	first := newShareBench(t, "sources", dir)
	first.answered("dm1", true, noProof, "")
	t.Chdir(dir)
	if err := os.WriteFile(".writing-other", []byte("of someone else"), 0600); err != nil {
		t.Fatal(err)
	}
	b := newShareBench(t, "sources", "")
	if kind, _ := b.announced(""); kind != "" {
		t.Errorf("counts were read from the current folder: %q", kind)
	}
	if _, err := os.Stat(".writing-other"); err != nil {
		t.Error("a file of the current folder is gone")
	}
	b.answered("dm2", true, noProof, "")
	b.answered("dm3", true, noProof, "")
	if kind, _ := b.announced(""); kind != webSearchSources {
		t.Errorf("the counts in memory say %q", kind)
	}
	if n := strings.Count(b.log.String(), "cannot be saved"); n != 1 {
		t.Errorf("%d lines say that the counts cannot be saved, want 1", n)
	}
}

// One envelope that does not open, after others that did, may be an accident. Two in a row are not.
func TestOneBadEnvelopeAfterGoodOnes(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	expect := func(when string, want bool) {
		t.Helper()
		if kind, _ := b.announced(""); (kind != "") != want {
			t.Errorf("%s: announced %q, want %v", when, kind, want)
		}
	}
	for range 100 {
		b.at = b.at.Add(time.Minute)
		b.answered("m1", true, goodProof, "")
	}
	b.open(webSearchSources)
	b.answered("m1", true, badProof, "")
	expect("one bad envelope after a hundred good ones", true)
	b.answered("m1", true, noProof, "")
	expect("then an ordinary answer", true)
	b.open(webSearchSources)
	b.answered("m1", true, badProof, "")
	expect("a second bad one, with no good one between them", false)
	b.answered("m1", true, goodProof, "")
	expect("a good one", true)
	b.answered("m2", true, badProof, "")
	b.answered("m3", false, noProof, "")
	expect("another miner whose only envelope is bad", false)
}

// An engine that finds little keeps crossing the line of the warning. The warning is written once, until the engine has
// clearly recovered.
func TestAMediocreEngineIsSaidOnce(t *testing.T) {
	b := newShareBench(t, webSearchAny, t.TempDir())
	ask := func(found, failed int) {
		for range found {
			b.asked([]websearch.Round{round(did("brave", websearch.WebFound))})
		}
		for range failed {
			b.asked([]websearch.Round{round(did("brave", websearch.WebFailed))})
		}
	}
	for range 10 {
		ask(4, 16)
		ask(8, 12)
		ask(11, 9)
	}
	if n := b.warnings(); n != 1 {
		t.Errorf("%d warnings for an engine that finds 4 to 11 in 20", n)
	}
	ask(12, 0)
	if b.engines["brave"].Warned {
		t.Errorf("it found 12 in its last 20 and more, and is still held: %+v", b.engines["brave"])
	}
	ask(0, 20)
	if n := b.warnings(); n != 2 {
		t.Errorf("%d warnings once it fails again, want 2", n)
	}
}

// A miner that serves one model says nothing of the search on another one.
func TestTheSearchOfEachModel(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	expect := func(when string, want map[string]bool) {
		t.Helper()
		for model, shown := range want {
			if kind, _ := b.announced(model); (kind != "") != shown {
				t.Errorf("%s: %q is announced with %q, want %v", when, model, kind, shown)
			}
		}
	}
	b.answered("new1", true, goodProof, "text-a")
	b.answered("old1", false, noProof, "text-b")
	b.open(webSearchSources)
	expect("one miner each", map[string]bool{"text-a": true, "text-b": false, "text-c": true, "": true})
	b.answered("old2", false, noProof, "text-b")
	expect("a model that nobody served follows all the miners", map[string]bool{"text-a": true, "text-b": false, "text-c": false, "": false})
	b.at = b.at.Add(time.Hour)
	b.answered("new1", true, noProof, "text-b") // one miner, two models
	b.answered("new2", true, noProof, "text-b")
	expect("one miner on two models", map[string]bool{"text-a": true, "text-b": true, "text-c": true})
	b.at = b.at.Add(shareWindow - 30*time.Minute)
	b.answered("old3", false, noProof, "text-c")
	b.answered("old4", false, noProof, "text-c")
	b.answered("old5", false, noProof, "text-c")
	expect("an answer on the model over a day ago", map[string]bool{"text-a": false, "text-b": true, "text-c": false})
}

func TestTheModelsOfEachMinerAreBounded(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	long := func(name string, i int) string {
		name = fmt.Sprintf("%s%d", name, i)
		return name + strings.Repeat("x", 64-len(name))
	}
	for i := range maxSharedMiners {
		b.miners[long("m", i)] = sharedMiner{At: b.at.Unix(), Can: true, Bad: b.at.Unix(), Opened: true, Models: map[string]int64{}}
		for j := range maxMinerModels {
			b.miners[long("m", i)].Models[long("text", j)] = b.at.Unix()
		}
	}
	first := long("m", 0)
	for i := range 3 {
		b.at = b.at.Add(time.Second)
		b.answered(first, true, noProof, long("new", i))
	}
	b.answered(first, true, noProof, "a model\nof two lines")
	models := b.miners[first].Models
	if _, kept := models[long("new", 0)]; len(models) != maxMinerModels || !kept {
		t.Errorf("%d models are kept: %v", len(models), models)
	}
	info, err := os.Stat(filepath.Join(b.dir, shareFile))
	if err != nil || info.Size() > maxShareFile {
		t.Errorf("the longest file cannot be read again: %v, %v", info, err)
	}
	b.open(webSearchSources)
	if len(b.miners) != maxSharedMiners || len(b.miners[first].Models) != maxMinerModels {
		t.Errorf("%d miners after a restart, %d models", len(b.miners), len(b.miners[first].Models))
	}
}

// The workload gateway is another process, of another user. It counts its miners in a folder that the public one reads.
func TestTheCountsOfTheWorkloadGateway(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "counts")
	public := newShareBench(t, webSearchSources, t.TempDir())
	public.workloadDir = folder
	workload := newShareBench(t, webSearchSources, folder)
	workload.forOthers = true
	expect := func(when, model string, want bool) {
		t.Helper()
		if kind, _ := public.announced(model); (kind != "") != want {
			t.Errorf("%s: announced %q, want %v", when, kind, want)
		}
	}
	later := func() { // the next read
		public.at = public.at.Add(2 * workloadEvery)
		workload.at = public.at
	}
	public.answered("old1", false, noProof, "text-a")
	expect("the workload never answered", "text-a", false)
	expect("and again", "text-a", false)
	if n := strings.Count(public.log.String(), "cannot be read"); n != 1 {
		t.Errorf("the missing counts are reported %d times, want once\n%s", n, public.log.String())
	}
	workload.answered("new1", true, noProof, "text-a")
	expect("the file is not read at each request", "text-a", false)
	later()
	expect("a miner that only the workload asked", "text-a", true)
	info, err := os.Stat(filepath.Join(folder, shareFile))
	if err != nil || info.Mode().Perm() != 0644 {
		t.Errorf("the other user cannot read the file: %v, %v", info, err)
	}
	if info, err = os.Stat(filepath.Join(public.dir, shareFile)); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("the public gateway's own file: %v, %v", info, err)
	}
	if public.miners["new1"].At != 0 || len(public.miners["old1"].Models) != 1 {
		t.Errorf("the miners of the other file enter this one: %+v", public.miners)
	}

	later()
	workload.answered("old1", true, noProof, "text-b") // its kit was updated
	expect("before the read", "text-b", true)
	workload.answered("new1", false, noProof, "text-b")
	later()
	expect("the newest answer counts, wherever it came", "text-b", true)
	public.answered("old1", false, noProof, "text-a")
	expect("a newer one here", "text-b", false)
	later()
	public.answered("old1", true, badProof, "text-a")
	later()
	workload.answered("old1", true, noProof, "text-a")
	later()
	expect("an envelope that did not open here still holds", "text-a", false)

	workload.answered("new1", true, noProof, "text-a")
	workload.answered("new2", true, noProof, "text-a")
	later()
	expect("two miners of three", "text-a", true)
	good := readFile(t, filepath.Join(folder, shareFile))
	workload.answered("new1", false, noProof, "text-a")
	workload.answered("new2", false, noProof, "text-a")
	whole := readFile(t, filepath.Join(folder, shareFile))
	for name, file := range map[string]string{"cut": whole[:len(whole)/2], "empty": "", "another version": strings.Replace(good, `"version":1`, `"version":7`, 1)} {
		if err := os.WriteFile(filepath.Join(folder, shareFile), []byte(file), 0644); err != nil {
			t.Fatal(err)
		}
		later()
		expect("the last good read holds, after a file that is "+name, "text-a", true)
	}
	os.WriteFile(filepath.Join(folder, shareFile), []byte(whole), 0644)
	later()
	expect("a whole one again", "text-a", false)
	os.WriteFile(filepath.Join(folder, shareFile), []byte(good), 0644)
	later()
	expect("two miners of three again", "text-a", true)
	public.at = public.at.Add(25 * time.Hour)
	expect("a workload that stopped a day ago", "text-a", false)
}

// A gateway that starts again keeps what it knew of the miners: the page offers the search at once, not after new answers.
func TestTheSearchCountsAreReadAtTheStart(t *testing.T) {
	env := map[string]string{"DENDRA_WEB_SEARCH": "sources", "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_HOME": t.TempDir()}
	before, _ := freeGateway(t, env)
	before.share.answered("dm1", true, noProof, "")
	g, stub := freeGateway(t, env)
	stub.infos = []modelInfo{{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true}}
	_, doc := serveFree(g, "GET", "/v1/models", "", benchClient, nil)
	expect(t, "after a restart", doc, map[string]string{"data.0.web_search": `"sources"`})
}

// A gateway that serves reads the network file at once: the web engines that are open there are offered on the page.
func TestTheSearchReadsTheNetworkFileAtTheStart(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_WEB_SEARCH": "web", "DENDRA_WEB_SEARCH_MODELS": "all", "DENDRA_CONFIG_URL": "https://net.example/info", "DENDRA_HOME": t.TempDir()})
	stub.infos = []modelInfo{{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true}}
	g.cfg.gasReserve = 0 // this bench declares nothing to a chain
	g.share.fetch = func(context.Context, string) (string, error) { return "WEB_SEARCH=bing:20", nil }
	g.share.answered("dm1", true, noProof, "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, served := &http.Server{}, make(chan error, 1)
	go func() { served <- g.serveGateway(server, listener) }()
	defer func() {
		server.Close()
		<-served
	}()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	var doc map[string]any
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, err := client.Get("http://" + listener.Addr().String() + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		doc = nil
		err = json.NewDecoder(resp.Body).Decode(&doc)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if at(doc, "data", 0, "web_search") == "web" || time.Now().After(deadline) {
			break
		}
	}
	expect(t, "a gateway that serves", doc, map[string]string{"data.0.web_search": `"web"`, "data.0.web_search_engines": `["bing"]`})
}
