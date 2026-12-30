package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const successor = "qwen3.8-27b-q6"
const oldRecord = `{"id":"text-24gb","kind":"MODEL_KIND_TEXT","activate_height":"1","sunset_height":"50"}`
const middleRecord = `{"id":"bench-text","kind":"MODEL_KIND_TEXT","activate_height":"20","sunset_height":"80","replaces":"text-24gb"}`
const otherRecord = `{"id":"other","kind":"MODEL_KIND_TEXT","activate_height":"30","replaces":"text-24gb"}`
const nextRecord = `{"id":"qwen3.8-27b-q6","kind":"MODEL_KIND_TEXT","activate_height":"40","replaces":"bench-text","min_job_fee_udndr":"100","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","artifacts":[{"role":"ARTIFACT_ROLE_AUX","hf_repo":"misc/aux"},{"role":"ARTIFACT_ROLE_WEIGHTS","hf_repo":"huihui-ai/Huihui-Qwen3.8-27B-abliterated-GGUF"}]}`
const historyDoc = `{"models":[` + oldRecord + "," + middleRecord + "," + nextRecord + "," + otherRecord + `]}`
const currentDoc = `{"height":"80","work":[{"model":` + nextRecord + `},{"model":` + otherRecord + `}]}`

func replacementChain(t *testing.T, current, history string) *chainClient {
	c := newChainClient(&config{env: envReader(map[string]string{restURLEnv: "http://chain.invalid"})}, t.Logf)
	c.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dendra/jobs/v1/params":
			fmt.Fprint(w, enforcedParams)
		case "/dendra/modelregistry/v1/current_models":
			fmt.Fprint(w, current)
		case "/dendra/modelregistry/v1/models":
			fmt.Fprint(w, history)
		default:
			t.Fatal(r.URL.Path)
		}
	}))
	return c
}

func TestReplacementREST(t *testing.T) {
	overlap := `{"height":"49","work":[{"model":` + nextRecord + `},{"model":` + middleRecord + `},{"model":` + oldRecord + `},{"model":` + otherRecord + `}]}`
	for _, tc := range []struct{ doc, asked, want string }{
		{overlap, "text-24gb", "text-24gb"}, {currentDoc, "text-24gb", successor}, {currentDoc, "bench-text", successor}, {currentDoc, "other", "other"},
	} {
		c := replacementChain(t, tc.doc, historyDoc)
		flags, err := c.openJobFlags(tc.asked)
		if err != nil || strings.Join(flags, " ") != "--model-id "+tc.want {
			t.Errorf("%s: %v %v, want %s", tc.asked, flags, err, tc.want)
		}
		_, err = c.openJobFlags("never-registered")
		refusedAs(t, err)
	}
}

func TestReplacementReadFailure(t *testing.T) {
	for _, bad := range []string{"not json", `{}`, `{"models":[]}`, strings.Replace(historyDoc, oldRecord, "null", 1),
		strings.Replace(historyDoc, `"id":"text-24gb"`, `"id":"unknown"`, 1),
		strings.Replace(historyDoc, `"activate_height":"40"`, `"activate_height":"?"`, 1),
		strings.Replace(historyDoc, `"id":"text-24gb"`, `"id":"text-24gb","replaces":"bench-text"`, 1),
		strings.Replace(historyDoc, "MODEL_KIND_TEXT", "MODEL_KIND_JUDGE", 1)} {
		c := replacementChain(t, currentDoc, bad)
		_, err := c.openJobFlags("text-24gb")
		if _, blamed := modelRefusal(err); err == nil || blamed || !strings.Contains(err.Error(), "could not be read") {
			t.Errorf("history %s: %v, want a retired name refused as unread", bad, err)
		}
		if flags, err := c.openJobFlags(successor); err != nil || strings.Join(flags, " ") != "--model-id "+successor {
			t.Errorf("history %s: the model in force: %v %v", bad, flags, err)
		}
	}
	// The same holds on the free offer and on the generator's route, and the listing does not claim to know the names.
	g, s := freeGateway(t, nil)
	var err error
	if s.infos, err = replacementChain(t, currentDoc, "{}").workModelInfo(); err != nil {
		t.Fatal(err)
	}
	_, listing := serveFree(g, "GET", "/v1/models", "", freeTestAddress, nil)
	entry := listing["data"].([]any)[0].(map[string]any)
	if _, listed := entry["aliases"]; listed || entry["id"] != successor || entry["name"] != "Qwen3.8 27B" {
		t.Error(entry)
	}
	for asked, want := range map[string]int{successor: 200, "text-24gb": 503} {
		code, doc := freeBearer(g, takeFreeKey(t, g, freeTestAddress), freeTestAddress, strings.Replace(freeTestChat, "text-8gb", asked, 1))
		if code != want || code == 503 && errCode(doc) != "models_unavailable" {
			t.Errorf("%s: %d %v", asked, code, doc)
		}
	}
}

func TestReplacementCLI(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, currentDoc)
	script := strings.Replace(fakeDendradScript, "#!/bin/sh", `#!/bin/sh
if [ "$1 $2 $3" = "query modelregistry models" ]; then
 echo "$*" >> "$GW_LOG"
 echo "$HISTORY_FIXTURE"
 exit 0
fi`, 1)
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.log), "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HISTORY_FIXTURE", historyDoc)
	served, err := f.chain.openJobModel("job1", 100, "payer", "text-24gb", nil)
	if err != nil || served != successor || !strings.Contains(strings.Join(f.calls(openJobPrefix), " "), " --model-id "+successor+" ") {
		t.Fatalf("served %s, %v, %v", served, err, f.calls(openJobPrefix))
	}
	t.Setenv("HISTORY_FIXTURE", "broken")
	if _, err = f.chain.openJobFlags("text-24gb"); err != nil || len(f.calls("query modelregistry models")) != 1 {
		t.Fatal("cache", err)
	}
	f.chain.workAt = time.Now().Add(-paramsTTLS)
	if _, err = f.chain.openJobFlags("text-24gb"); err == nil {
		t.Fatal("used expired history")
	}
}

func TestReplacementChat(t *testing.T) {
	g, s := freeGateway(t, nil)
	var err error
	s.infos, err = replacementChain(t, currentDoc, historyDoc).workModelInfo()
	if err != nil {
		t.Fatal(err)
	}
	status, listing := serveFree(g, "GET", "/v1/models", "", freeTestAddress, nil)
	entry := listing["data"].([]any)[0].(map[string]any)
	if status != 200 || entry["id"] != successor || entry["name"] != "Qwen3.8 27B" || fmt.Sprint(entry["aliases"]) != "[bench-text text-24gb]" || entry["min_job_fee_udndr"] != float64(100) {
		t.Error(listing)
	}
	key := takeFreeKey(t, g, freeTestAddress)
	body := strings.Replace(freeTestChat, "text-8gb", "text-24gb", 1)
	status, doc := freeBearer(g, key, freeTestAddress, body)
	if status != 200 || doc["model"] != successor || doc["dendra"].(map[string]any)["requested_model"] != "text-24gb" || s.fees[0] != 100 || s.models[0] != successor {
		t.Fatalf("key: %d %v %v", status, doc, s.fees)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"stream":true,`+body[1:]))
	req.RemoteAddr = freeTestAddress
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dendra-Trial", takeToken(t, g, freeTestAddress))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"requested_model":"text-24gb"`) || !strings.Contains(w.Body.String(), `"model":"`+successor+`"`) || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal(w.Body.String())
	}
	s.infos[0].minFee = g.cfg.freeMaxFee + 1
	if status, doc = freeBearer(g, key, freeTestAddress, body); status != 400 || errCode(doc) != "model_not_free" || s.calls != 2 {
		t.Fatal(status, doc, s.calls)
	}
}

func TestReplacementSearch(t *testing.T) {
	g, s := freeGateway(t, nil)
	var err error
	s.infos, err = replacementChain(t, currentDoc, historyDoc).workModelInfo()
	if err != nil {
		t.Fatal(err)
	}
	g.share = newShareBench(t, webSearchSources, t.TempDir()).searchShare
	g.share.models = []string{"text-24gb"}
	g.asking = &searchAsk{}
	_, out := g.runFree([]chatMessage{{rawContent: json.RawMessage(`"tea"`), isObject: true}}, "text-24gb", "bucket", "key", 32)
	if out.fail != nil || g.asking.refused != searchModelClosed || g.asking.offered() || len(s.models) != 1 || s.models[0] != successor {
		t.Fatal(out.fail, g.asking, s.models)
	}
}

func TestReplacementWorkload(t *testing.T) {
	for _, price := range []int64{100, 101} {
		g := deliveryGateway(t, t.TempDir())
		installSignerIndex(t, g.payer)
		c := replacementChain(t, currentDoc, historyDoc)
		c.cfg.workloadGate = true
		infos, err := c.workModelInfo()
		if err != nil {
			t.Fatal(err)
		}
		infos[0].minFee = price
		s := &freeStub{enforced: true, infos: infos, answer: "42"}
		g.jobs = s
		w := deliveryPost(t, g, workloadPath)
		if price > 100 {
			if w.Code != 409 || s.calls != 0 {
				t.Fatal(w.Code, s.calls)
			}
			continue
		}
		var doc map[string]any
		if json.Unmarshal(w.Body.Bytes(), &doc) != nil || w.Code != 200 || doc["model"] != successor || doc["dendra"].(map[string]any)["requested_model"] != "bench-text" || s.models[0] != successor || s.fees[0] != 100 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestRegistryNamesInSearchCounts(t *testing.T) {
	b := newShareBench(t, webSearchSources, t.TempDir())
	id := "Org/" + strings.Repeat("x", 118) + ":Q4_KM"
	b.answered("m", true, goodProof, id)
	b.open(webSearchSources)
	if b.miners["m"].Models[id] != b.at.Unix() {
		t.Fatalf("lost model %q", id)
	}
}

func TestReplacementQuotePinned(t *testing.T) {
	modelFixture(t, enforcedParams)
	c := replacementChain(t, currentDoc, historyDoc)
	_, err := c.openJobModel("j", 100, "payer", "bench-text", &txMeter{quotedModel: "bench-text"})
	if err == nil || !strings.Contains(err.Error(), "fresh quote") {
		t.Fatal(err)
	}
}

func TestReplacementDelayedAnswer(t *testing.T) {
	var opening workloadReceipt
	if err := json.Unmarshal([]byte(`{"requested_model":"bench-text"}`), &opening); err != nil {
		t.Fatal(err)
	}
	d := privateDelivery{Model: successor, Answer: "tea", Opening: opening}
	r, err := d.reply(&txMeter{workloadID: deliveryID}, workloadReceipt{})
	var doc map[string]any
	if err != nil || json.Unmarshal(r.Body, &doc) != nil || doc["dendra"].(map[string]any)["requested_model"] != "bench-text" || doc["model"] != successor {
		t.Fatal(err, string(r.Body))
	}
}

func TestReplacementSearchRequiresName(t *testing.T) {
	for _, allow := range []string{"text-24gb", everyModel, successor} {
		g, s := freeGateway(t, nil)
		infos, err := replacementChain(t, currentDoc, historyDoc).workModelInfo()
		if err != nil {
			t.Fatal(err)
		}
		s.infos = infos
		g.share = newShareBench(t, webSearchSources, t.TempDir()).searchShare
		g.share.models = []string{allow}
		g.share.answered("m", true, goodProof, successor)
		code, doc := serveFree(g, "GET", "/v1/models", "", freeTestAddress, nil)
		if code != 200 {
			t.Fatal(code, doc)
		}
		_, listed := doc["data"].([]any)[0].(map[string]any)["web_search"]
		g.asking = &searchAsk{}
		_, out := g.runFree([]chatMessage{{rawContent: json.RawMessage(`"tea"`), isObject: true}}, "text-24gb", "bucket", "key", 32)
		if out.fail != nil || listed != (allow == successor) || g.asking.offered() != listed {
			t.Errorf("list %s, advertised %t, offer %v, failure %v", allow, listed, g.asking, out.fail)
		}
	}
}

func TestReplacementBound(t *testing.T) {
	for _, n := range []int{128, 129} {
		var rows []string
		prev := ""
		for i := range n + 1 {
			rows = append(rows, fmt.Sprintf(`{"id":"m%d","kind":"MODEL_KIND_TEXT","activate_height":%d,"replaces":%q}`, i, i+1, prev))
			prev = fmt.Sprintf("m%d", i)
		}
		c := replacementChain(t, `{"height":"200","work":[{"model":`+rows[n]+`}]}`, `{"models":[`+strings.Join(rows, ",")+`]}`)
		flags, err := c.openJobFlags("m0")
		if n == 128 && (err != nil || strings.Join(flags, " ") != "--model-id m128") || n == 129 && err == nil {
			t.Fatal(n, flags, err)
		}
	}
}

func TestReplacementListingReadFailure(t *testing.T) {
	g, s := freeGateway(t, nil)
	s.infoErr = fmt.Errorf("incomplete registry history")
	code, doc := serveFree(g, "GET", "/v1/models", "", freeTestAddress, nil)
	if code != 503 || errCode(doc) != "models_unavailable" {
		t.Fatal(code, doc)
	}
}
