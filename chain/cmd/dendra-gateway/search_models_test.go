package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Bench of DENDRA_WEB_SEARCH_MODELS: the host says which models may search the web, and no other one ever does.

// What the variable holds, what the gateway then serves, and what the journal says of it.
func TestTheVariableOfTheModels(t *testing.T) {
	for _, c := range []struct{ value, serves, says string }{
		{"text-24gb", "text-24gb", ""},
		{"text-24gb,text-32gb", "text-24gb,text-32gb", ""},
		{" text-24gb , text-32gb ", "text-24gb,text-32gb", ""},
		{"org/Model.1:q4_K-M", "org/Model.1:q4_K-M", ""},
		{"text-all", "text-all", ""},
		{"all", "all", ""},
		{" All ", "all", ""},
		{"", "", "names no model"},
		{"  ", "", "names no model"},
		{",", "", `holds "", which is not a model id`},
		{"text-24gb,", "", `holds "", which is not a model id`},
		{"text-24gb text-32gb", "", `holds "text-24gb text-32gb", which is not a model id`},
		{"text-24gb;text-32gb", "", `holds "text-24gb;text-32gb", which is not a model id`},
		{"text-24gb,-32gb", "", `holds "-32gb", which is not a model id`},
		{"*", "", `holds "*", which is not a model id`},
		{strings.Repeat("x", maxModelIDLen+1), "", "which is not a model id"},
		{"text-24gb,text-24gb", "", "names text-24gb twice"},
		{"text-24gb,all", "", "holds all beside a model id"},
		{"ALL,text-24gb", "", "holds all beside a model id"},
	} {
		for _, mode := range []string{"web", "sources"} {
			cfg, err := loadConfig(envReader(map[string]string{"DENDRA_WEB_SEARCH": mode, "DENDRA_WEB_SEARCH_MODELS": c.value,
				"DENDRA_CONFIG_URL": "https://net.example/info", "DENDRA_HOME": t.TempDir()}))
			if err != nil {
				t.Fatal(err)
			}
			var log syncBuf
			g := newGateway(cfg, log.logf)
			serves := mode
			if c.serves == "" {
				serves = "off"
			}
			for range 2 {
				if code, doc := serveFree(g, "GET", "/health", "", benchClient, nil); code != 200 || doc["web_search"] != serves || doc["web_search_models"] != c.serves {
					t.Errorf("%s, %q: %d %v, want %s and %q", mode, c.value, code, doc, serves, c.serves)
				}
			}
			lines := 0
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, "DENDRA_WEB_SEARCH_MODELS") {
					lines++
					if !strings.Contains(line, c.says) || !strings.Contains(line, "no model may search the web") {
						t.Errorf("%s, %q: the journal says %q, want %q", mode, c.value, line, c.says)
					}
				}
			}
			if want := map[bool]int{true: 1}[c.says != ""]; lines != want {
				t.Errorf("%s, %q: %d lines in the journal, want %d\n%s", mode, c.value, lines, want, log.String())
			}
		}
	}
}

// The list says nothing where no reader can ask for a search: with the search off, and on the gateway of the generator.
func TestTheListIsNotAskedWhereNobodySearches(t *testing.T) {
	folder := t.TempDir()
	for name, env := range map[string]map[string]string{
		"off":             {"DENDRA_WEB_SEARCH": "off"},
		"off, a bad list": {"DENDRA_WEB_SEARCH_MODELS": ","},
		"workload gateway": {"DENDRA_WORKLOAD_GATE": "1", "DENDRA_WEB_SEARCH": "web", "DENDRA_WEB_SEARCH_COUNTS": folder, "DENDRA_FREE_TIER": "0", "DENDRA_DYN_PRICING": "0",
			"DENDRA_FEE": "2000", "DENDRA_GAS_RESERVE_UDNDR": "10", "DENDRA_MIN_GAS_PRICES": "0.001udndr", "DENDRA_WORKLOAD_FLOOR_UDNDR": "100000", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "50000000", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000", "DENDRA_API_KEY": "fixture-only-private-key"},
	} {
		env["DENDRA_HOME"] = t.TempDir()
		cfg, err := loadConfig(envReader(env))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var log syncBuf
		g := newGateway(cfg, log.logf)
		if strings.Contains(log.String(), "DENDRA_WEB_SEARCH_MODELS") {
			t.Errorf("%s: the journal speaks of the list\n%s", name, log.String())
		}
		if _, doc := serveFree(g, "GET", "/health", "", benchClient, nil); doc["web_search"] != "off" || doc["web_search_models"] != "" {
			t.Errorf("%s: %v", name, doc)
		}
		if name == "workload gateway" {
			g.share.answered("dm1", true, noProof, "text-24gb")
			if _, err := os.Stat(filepath.Join(folder, shareFile)); err != nil {
				t.Errorf("it no longer counts its miners: %v", err)
			}
		}
	}
}

// The page hides the switch on a model that is not in the list, whatever its miners can do.
func TestOnlyTheNamedModelsAreAnnounced(t *testing.T) {
	for models, want := range map[string][2]string{
		"text-32gb": {"null", `"sources"`}, "text-24gb,text-32gb": {`"sources"`, `"sources"`}, "all": {`"sources"`, `"sources"`},
		"text-3": {"null", "null"}, "my-text-24gb,text-32gb-q4": {"null", "null"}, "TEXT-32GB": {"null", "null"}, "": {"null", "null"}, "text-32gb,": {"null", "null"},
	} {
		g, stub := freeGateway(t, map[string]string{"DENDRA_WEB_SEARCH": "sources", "DENDRA_WEB_SEARCH_MODELS": models, "DENDRA_HOME": t.TempDir()})
		stub.infos = []modelInfo{
			{id: "text-24gb", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
			{id: "text-32gb", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
		}
		g.share.answered("dm1", true, goodProof, "text-24gb")
		g.share.answered("dm1", true, goodProof, "text-32gb")
		_, doc := serveFree(g, "GET", "/v1/models", "", benchClient, nil)
		expect(t, "models "+models, doc, map[string]string{"data.0.id": `"text-24gb"`, "data.0.web_search": want[0], "data.1.id": `"text-32gb"`, "data.1.web_search": want[1]})
	}
}

const twoModels = `{"height":"9","work":[
 {"model":{"id":"text-24gb","kind":"MODEL_KIND_TEXT","min_job_fee_udndr":"1000","price_in_per_mtok_udndr":"1000","price_out_per_mtok_udndr":"1000"}},
 {"model":{"id":"text-32gb","kind":"MODEL_KIND_TEXT","min_job_fee_udndr":"1100","price_in_per_mtok_udndr":"1000","price_out_per_mtok_udndr":"1000"}}]}`

// newModelsBench is a gateway in front of a chain that has two models, text-24gb the cheaper one. The miner writes down what
// its prompt offers.
func newModelsBench(t *testing.T, models string, offer *seal.Offer) *wordsBench {
	t.Helper()
	var b *wordsBench
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == modelsPath {
			io.WriteString(w, twoModels)
			return
		}
		b.rest(w, r)
	}))
	t.Cleanup(node.Close)
	b = newSearchBench(t, "web", "", map[string]string{"DENDRA_REST_URL": node.URL, "DENDRA_WEB_SEARCH_MODELS": models}, func(s *scribe) {
		*offer = s.offer()
		if !s.offer().Envelope() {
			s.answer("Tea is good.")
			return
		}
		s.envelope(searched("Tea is good.", "tea", []websearch.Asked{did("bing", websearch.WebFound)}, teaPage))
	})
	if b.g.share != nil {
		b.networkFile("WEB_SEARCH=bing:20")
	}
	chain := strings.Replace(settleBenchChain, `"enforce_model_registry":false`, `"enforce_model_registry":true`, 1)
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "dendrad"), []byte(chain), 0700); err != nil {
		t.Fatal(err)
	}
	return b
}

// A question on a model that is not in the list is answered as usual: its miner reads no offer, no web
// search is counted, and the reader is told why. The model that counts is the one the job is opened with.
func TestAQuestionOnAModelThatMayNotSearch(t *testing.T) {
	const closed, open, off = `"` + searchModelClosed + `"`, "null", `"switched_off"`
	for _, c := range []struct{ models, asks, served, reason string }{
		{"text-32gb", `"text-24gb"`, "text-24gb", closed},
		{"text-32gb", `"text-32gb"`, "text-32gb", open},
		{"text-24gb", `"text-32gb"`, "text-32gb", closed},
		{"text-24gb,text-32gb", `"text-24gb"`, "text-24gb", open},
		{"all", `"text-24gb"`, "text-24gb", open},
		{"text-32gb", `"auto"`, "text-32gb", open}, // the choice is the gateway's: it goes to a model that may search
		{"text-32gb", `""`, "text-32gb", open},
		{"text-24gb", `"auto"`, "text-24gb", open},
		{"text-48gb", `"auto"`, "text-24gb", closed}, // no such model here: the question goes where it always did
		{"auto", `"auto"`, "text-24gb", closed},      // the word of the request opens nothing
		{modelID, `"auto"`, "text-24gb", closed},
		{"", `"text-32gb"`, "text-32gb", off},
		{"text-32gb;", `"text-32gb"`, "text-32gb", off},
	} {
		t.Run(c.models+" asked "+c.asks, func(t *testing.T) {
			offer := seal.Offer(255)
			b := newModelsBench(t, c.models, &offer)
			code, doc := serveFree(b.g, "POST", "/v1/chat/completions", `{"model":`+c.asks+`,"messages":[{"role":"user","content":"hi"}],`+askSearch+`}`, benchClient,
				map[string]string{"X-Dendra-Trial": takeToken(t, b.g, benchClient)})
			want := map[string]string{"choices.0.message.content": `"Tea is good."`, "model": `"` + c.served + `"`, "dendra.search.reason": c.reason, "dendra.search.limited": "null"}
			wantOffer, places := seal.OfferText, int64(0)
			if c.reason == open {
				want["dendra.search.status"], want["dendra.search.offered"] = `"searched"`, `"web"`
				wantOffer, places = seal.OfferSearchAny, 1
			} else {
				want["dendra.search.status"], want["dendra.search.offered"] = `"refused"`, "null"
			}
			expect(t, "the answer", doc, want)
			if code != 200 || offer != wantOffer || b.webSearchesToday() != places {
				t.Errorf("HTTP %d, offer %d, %d places taken: want offer %d, %d places", code, offer, b.webSearchesToday(), wantOffer, places)
			}
			if argv := readFile(t, b.chainFile("argv")); !strings.Contains(argv, "--model-id "+c.served) {
				t.Errorf("the job is opened with %s", argv)
			}
		})
	}
}

// Each model that the gateway tries for one question gets the offer only if it is in the list.
func TestTheOfferFollowsTheModel(t *testing.T) {
	for _, c := range []struct{ models, asks, refuses, tried, refused string }{
		{"text-b", "auto", "", "text-b:search", ""},
		{"text-b", "auto", "text-b", "text-b:search text-a:text", searchPrice}, // nobody serves it: the question goes on without its search
		{"text-a,text-b", "auto", "text-a", "text-a:search text-b:search", ""},
		{"all", "auto", "text-a text-b", "text-a:search text-b:search text-c:search", ""},
		{"text-c", "auto", "text-c text-a", "text-c:search text-a:text text-b:text", searchPrice},
		{"text-z", "auto", "text-a", "text-a:text text-b:text", searchModelClosed},
		{"text-b", "text-a", "", "text-a:text", searchModelClosed},
		{"text-b", "text-b", "", "text-b:search", ""},
	} {
		g, stub := freeGateway(t, map[string]string{"DENDRA_WEB_SEARCH": "sources", "DENDRA_WEB_SEARCH_MODELS": c.models, "DENDRA_HOME": t.TempDir()})
		stub.infos = nil
		for i, id := range []string{"text-a", "text-b", "text-c"} {
			stub.infos = append(stub.infos, modelInfo{id: id, kind: "MODEL_KIND_TEXT", minFee: 3_000 + int64(i), priceIn: 1, priceOut: 1, priced: true})
		}
		search := &searchAsk{offer: seal.OfferText, keys: []string{"ws:ip:a", "ws:k"}}
		var tried []string
		g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
			form := "text"
			if search.offerNow().Envelope() {
				form = "search"
			}
			tried = append(tried, model+":"+form)
			if strings.Contains(c.refuses, model) {
				meter.add(txRecord{sub: "open-job", class: txCheckRefused, fee: 100})
				return nil, &openJobRefusal{errors.New("opening refused"), "no_covering_miner", "no miner serves it now"}
			}
			meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
			text := "yes"
			return &jobResult{ServedModel: model, Answer: &text}, nil
		}}
		user := "user"
		question := []chatMessage{{role: &user, rawContent: json.RawMessage(`"hi"`), isObject: true}}
		answer, out := search.with(g).runFree(question, c.asks, "a", "k", 32)
		if got := strings.Join(tried, " "); answer != "yes" || out.fail != nil || got != c.tried || search.refused != c.refused {
			t.Errorf("open %q, asks %s: %q %+v, tried %q, refused for %q; want %q and %q", c.models, c.asks, answer, out.fail, got, search.refused, c.tried, c.refused)
		}
	}
}
