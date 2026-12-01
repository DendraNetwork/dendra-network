package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Bench of the work models in force (`query modelregistry current-models`, field `work`). Under an
// enforced registry a model the chain would refuse (not registered, revoked, not active now, a judge
// or an embedder) is refused by the gateway before any escrow: HTTP 400 model_not_accepted, the
// quota handed back, no transaction. The Python client holds the same cases
// (services/tests/test_model_accepted.py).

const enforcedParams = `{"params":{"enforce_model_registry":true}}`

// refusedAs says whether err is a refusal of the caller's model, before any escrow, and returns it.
func refusedAs(t *testing.T, err error) *modelRefusedError {
	t.Helper()
	refused, ok := modelRefusal(err)
	if !ok {
		t.Fatalf("err=%v, want a refusal of the model", err)
	}
	var before *beforeEscrowError
	if !errors.As(err, &before) {
		t.Fatalf("the refusal is not marked before escrow: %v", err)
	}
	return refused
}

func TestModelAcceptedRefusesAModelOutsideTheWorkModelsBeforeEscrow(t *testing.T) {
	// "judge-1" and "embed-1" are in force too, but are not work models.
	for _, model := range []string{"model-z", "text-c", "judge-1", "embed-1", "text-a2", "TEXT-A"} {
		f := modelFixtureWith(t, enforcedParams, workDoc("text-a", "text-b"))
		refused := refusedAs(t, f.chain.openJob("job1", 500, "payer", model))
		for _, want := range []string{`"` + model + `"`, "not accepted", "accepted: text-a, text-b"} {
			if !strings.Contains(refused.msg, want) {
				t.Fatalf("model %q: message %q lacks %q", model, refused.msg, want)
			}
		}
		if n := len(f.calls(openJobPrefix)); n != 0 {
			t.Fatalf("model %q: open-job ran %d time(s)", model, n)
		}
	}
}

func TestModelAcceptedPassesAWorkModelOfTheList(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a", "text-b"))
	for _, model := range []string{"text-a", "text-b"} {
		if err := f.chain.openJob("job1", 500, "payer", model); err != nil {
			t.Fatalf("model %q: %v", model, err)
		}
	}
	calls := f.calls(openJobPrefix)
	if len(calls) != 2 || !strings.Contains(calls[0], " --model-id text-a ") || !strings.Contains(calls[1], " --model-id text-b ") {
		t.Fatalf("calls=%q", calls)
	}
}

func TestModelAcceptedAnswerWithoutWorkIsAnEmptyListAndEveryModelIsRefused(t *testing.T) {
	for _, models := range []string{`{"height":"100"}`, `{"height":100,"work":[]}`, workDoc()} {
		f := modelFixtureWith(t, enforcedParams, models)
		refused := refusedAs(t, f.chain.openJob("job1", 500, "payer", "m"))
		if !strings.Contains(refused.msg, "the chain lists no such model now") {
			t.Fatalf("models %s: message %q", models, refused.msg)
		}
		if n := len(f.calls(openJobPrefix)); n != 0 {
			t.Fatalf("models %s: open-job ran %d time(s)", models, n)
		}
	}
}

// An unreadable list is never an empty one and never a pass: it is an error before the escrow that
// blames no one, so the free-tier quota is handed back and the caller may retry.
func TestModelAcceptedUnreadableListIsAnErrorBeforeEscrowNeverAnEmptyOne(t *testing.T) {
	// An answer without a height of 1 or more is no reading of a live chain (G1 of the second review):
	// `{}` read as "no model" would blame the caller.
	for _, models := range []string{"FAIL", "not json", "[]", `"work"`, `{}`, `{"work":[]}`, `{"height":"0","work":[]}`,
		`{"height":"-1","work":[]}`, `{"height":"x","work":[]}`, `{"height":true,"work":[]}`, `{"height":1.5,"work":[]}`,
		`{"height":"100","work":{}}`, `{"height":"100","work":"a"}`, `{"height":"100","work":[1]}`,
		`{"height":"100","work":[{}]}`, `{"height":"100","work":[{"model":null}]}`, `{"height":"100","work":[{"model":{}}]}`,
		`{"height":"100","work":[{"model":{"id":7}}]}`, `{"height":"100","work":[{"model":{"id":""}}]}`,
		`{"height":"100","work":[{"model":{"id":"m"}},{"model":{}}]}`} {
		f := modelFixtureWith(t, enforcedParams, models)
		err := f.chain.openJob("job1", 500, "payer", "m")
		var before *beforeEscrowError
		if !errors.As(err, &before) {
			t.Fatalf("models %s: err=%v, want an error before escrow", models, err)
		}
		if _, isModel := modelRefusal(err); isModel {
			t.Fatalf("models %s: the caller's model was blamed for a chain read", models)
		}
		if n := len(f.calls(openJobPrefix)); n != 0 {
			t.Fatalf("models %s: open-job ran %d time(s)", models, n)
		}
	}
}

// The alias and the empty model are refused whatever the list is: an unreadable list leaves the
// accepted ids out of the message and does not change the verdict.
func TestModelAcceptedAliasRefusalNamesTheModelsWhenReadableAndStillRefusesWhenNot(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a", "text-b"))
	for _, model := range []string{"", modelID} {
		refused := refusedAs(t, f.chain.openJob("job1", 500, "payer", model))
		if refused.msg != needModelMessage+"; accepted: text-a, text-b" {
			t.Fatalf("model %q: %q", model, refused.msg)
		}
	}
	f = modelFixtureWith(t, enforcedParams, "FAIL")
	refused := refusedAs(t, f.chain.openJob("job1", 500, "payer", modelID))
	if refused.msg != needModelMessage {
		t.Fatalf("unreadable list: %q", refused.msg)
	}
}

func TestModelAcceptedMessageNamesAtMostTwentyModels(t *testing.T) {
	ids := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		ids = append(ids, fmt.Sprintf("model-%02d", i))
	}
	f := modelFixtureWith(t, enforcedParams, workDoc(ids...))
	refused := refusedAs(t, f.chain.openJob("job1", 500, "payer", "other"))
	if !strings.Contains(refused.msg, "accepted (20 of 25): model-00, ") || !strings.Contains(refused.msg, "model-19") ||
		strings.Contains(refused.msg, "model-20") {
		t.Fatalf("message %q", refused.msg)
	}
	// Exactly twenty are named whole, with no count.
	f = modelFixtureWith(t, enforcedParams, workDoc(ids[:20]...))
	refused = refusedAs(t, f.chain.openJob("job1", 500, "payer", "other"))
	if !strings.Contains(refused.msg, "; accepted: model-00, ") || strings.Contains(refused.msg, " of ") {
		t.Fatalf("message %q", refused.msg)
	}
}

func TestModelAcceptedListIsKeptSixtySecondsAndAFailedReadIsNeverKept(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a"))
	if err := f.chain.openJob("job1", 500, "payer", "text-a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GW_MODELS", workDoc("text-b")) // the chain moves on; the gateway still holds the answer
	if err := f.chain.openJob("job2", 500, "payer", "text-a"); err != nil {
		t.Fatalf("within the 60 s the kept list serves: %v", err)
	}
	if n := len(f.calls("query modelregistry current-models")); n != 1 {
		t.Fatalf("current-models was read %d times within 60 s, want 1", n)
	}
	f.chain.mu.Lock()
	f.chain.workAt = time.Now().Add(-paramsTTLS - time.Second)
	f.chain.mu.Unlock()
	refusedAs(t, f.chain.openJob("job3", 500, "payer", "text-a")) // text-a is gone from the fresh list
	if n := len(f.calls("query modelregistry current-models")); n != 2 {
		t.Fatalf("current-models was read %d times after 60 s, want 2", n)
	}

	// A failed read leaves nothing behind: the next call asks the node again.
	f = modelFixtureWith(t, enforcedParams, "FAIL")
	if err := f.chain.openJob("job1", 500, "payer", "text-a"); err == nil {
		t.Fatal("an unreadable list passed")
	}
	t.Setenv("GW_MODELS", workDoc("text-a"))
	if err := f.chain.openJob("job2", 500, "payer", "text-a"); err != nil {
		t.Fatalf("after a failed read the next call must ask again: %v", err)
	}
}

func TestModelAcceptedNotEnforcedReadsNoModelsAndPassesNoFlag(t *testing.T) {
	f := modelFixtureWith(t, `{"params":{}}`, "FAIL")
	if err := f.chain.openJob("job1", 500, "payer", "model-z"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("query modelregistry")); n != 0 {
		t.Fatalf("the registry was read %d time(s) while not enforced", n)
	}
}

// The route REST of the list is the one the proto declares, and its answer is read the same way.
func TestModelAcceptedRESTRouteAndAnswer(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/dendra/jobs/v1/params":
			fmt.Fprint(w, enforcedParams)
		case "/dendra/modelregistry/v1/current_models":
			fmt.Fprint(w, workDoc("text-a"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cfg := &config{env: envReader(map[string]string{restURLEnv: srv.URL})}
	chain := newChainClient(cfg, func(string, ...any) {})
	ids, enforced, err := chain.advertisedModels()
	if err != nil || !enforced || len(ids) != 1 || ids[0] != "text-a" {
		t.Fatalf("ids=%v enforced=%v err=%v", ids, enforced, err)
	}
	if got := strings.Join(paths, " "); got != "/dendra/jobs/v1/params /dendra/modelregistry/v1/current_models" {
		t.Fatalf("paths read: %s", got)
	}
	if _, err := url.Parse(modelsPath); err != nil || modelsPath != "/dendra/modelregistry/v1/current_models" {
		t.Fatalf("modelsPath=%q", modelsPath)
	}

	// A route the node does not serve is a failed read, over REST as on the CLI.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dendra/jobs/v1/params" {
			fmt.Fprint(w, enforcedParams)
			return
		}
		http.NotFound(w, r)
	}))
	defer down.Close()
	cfg = &config{env: envReader(map[string]string{restURLEnv: down.URL})}
	chain = newChainClient(cfg, func(string, ...any) {})
	if _, err := chain.workModels(); err == nil {
		t.Fatal("a 404 on the list read as a list")
	}
}

// wholeGateway is the gateway with the real job engine on the fake chain, the free tier on.
func wholeGateway(t *testing.T) *gateway {
	t.Helper()
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32", "DENDRA_CHAIN_READ": "cli",
	}))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	chain := newChainClient(cfg, func(string, ...any) {})
	chain.chainIDv = gasTestnetChainID // the one chain where no gas price is sent
	g.jobs, g.filter = &networkJobs{cfg: cfg, chain: chain, logf: func(string, ...any) {}}, nil
	return g
}

// The case the review found: a model the chain refuses at open-job (here the fake chain would
// reject it with code 4) was answered 502 "please retry", kept the free quota and burned a
// transaction. It is now a 400 before any transaction, with the quota handed back.
func TestModelAcceptedGatewayAnswers400ForAModelTheChainWouldRefuse(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a"))
	t.Setenv("GW_OPENJOB_REFUSE", `model model-z is not active at the job anchor height 100: unauthorized`)
	g := wholeGateway(t)
	response := serveContract(g, `{"model":"model-z","messages":[{"role":"user","content":"hi"}]}`)
	text := response.Body.String()
	if response.Code != 400 || !strings.Contains(text, `"code":"model_not_accepted"`) ||
		!strings.Contains(text, "accepted: text-a") || !strings.Contains(text, "invalid_request_error") {
		t.Fatalf("status=%d %s", response.Code, text)
	}
	if g.quota.glob != 0 {
		t.Fatalf("the quota kept %d", g.quota.glob)
	}
	if n := len(f.calls(openJobPrefix)); n != 0 {
		t.Fatalf("open-job ran %d time(s)", n)
	}
}

// The chain's own refusals stay the chain's: a model of the list that the chain refuses at the pool
// freeze ("0 eligible miner(s)") is a retryable 502, as before.
func TestModelAcceptedPoolRefusalStaysARetryable502(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a"))
	t.Setenv("GW_OPENJOB_REFUSE", `job refused: 0 eligible miner(s)`)
	g := wholeGateway(t)
	response := serveContract(g, `{"model":"text-a","messages":[{"role":"user","content":"hi"}]}`)
	text := response.Body.String()
	if response.Code != 502 || !strings.Contains(text, `"code":"no_result"`) || !strings.Contains(text, "please retry") {
		t.Fatalf("status=%d %s", response.Code, text)
	}
	if n := len(f.calls(openJobPrefix)); n != 1 {
		t.Fatalf("open-job ran %d time(s), want 1", n)
	}
}

func getModels(g *gateway) (int, map[string]any) {
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:1"
	response := httptest.NewRecorder()
	g.ServeHTTP(response, req)
	var doc map[string]any
	json.Unmarshal(response.Body.Bytes(), &doc)
	return response.Code, doc
}

func modelIDsOf(t *testing.T, doc map[string]any) []string {
	t.Helper()
	rows, ok := doc["data"].([]any)
	if !ok {
		t.Fatalf("data is not a list: %v", doc)
	}
	ids := []string{}
	for _, row := range rows {
		entry := row.(map[string]any)
		ids = append(ids, entry["id"].(string))
		if entry["max_prompt_chars"] == nil || entry["max_output_tokens"] == nil {
			t.Fatalf("an entry lacks the limits: %v", entry)
		}
	}
	return ids
}

func TestModelsListAnnouncesTheWorkModelsWhenTheRegistryIsEnforced(t *testing.T) {
	modelFixtureWith(t, enforcedParams, workDoc("text-a", "text-b"))
	code, doc := getModels(wholeGateway(t))
	if ids := modelIDsOf(t, doc); code != 200 || strings.Join(ids, ",") != "text-a,text-b" {
		t.Fatalf("status=%d ids=%v", code, ids)
	}
	// An empty list of the chain is announced as such: nothing to name.
	modelFixtureWith(t, enforcedParams, `{"height":"100"}`)
	code, doc = getModels(wholeGateway(t))
	if ids := modelIDsOf(t, doc); code != 200 || len(ids) != 0 {
		t.Fatalf("status=%d ids=%v", code, ids)
	}
}

func TestModelsListAnnouncesTheAliasWhenTheRegistryIsNotEnforced(t *testing.T) {
	f := modelFixtureWith(t, `{"params":{}}`, workDoc("text-a"))
	code, doc := getModels(wholeGateway(t))
	if ids := modelIDsOf(t, doc); code != 200 || len(ids) != 1 || ids[0] != modelID {
		t.Fatalf("status=%d ids=%v", code, ids)
	}
	if n := len(f.calls("query modelregistry")); n != 0 {
		t.Fatalf("the registry was read %d time(s) while not enforced", n)
	}
}

func TestModelsListUnreadableChainIsA503NeverAnInventedList(t *testing.T) {
	for _, item := range []struct{ params, models string }{
		{"FAIL", workDoc("text-a")}, {"not json", workDoc("text-a")}, {`{"params":{"enforce_model_registry":"yes"}}`, workDoc("text-a")},
		{enforcedParams, "FAIL"}, {enforcedParams, "not json"}, {enforcedParams, `{"height":"100","work":[{}]}`}, {enforcedParams, `{}`},
	} {
		modelFixtureWith(t, item.params, item.models)
		code, doc := getModels(wholeGateway(t))
		errBody, _ := doc["error"].(map[string]any)
		if code != 503 || errBody == nil || errBody["code"] != "models_unavailable" || doc["data"] != nil {
			t.Fatalf("params %s models %s: status=%d %v", item.params, item.models, code, doc)
		}
		if msg, _ := errBody["message"].(string); !strings.Contains(msg, "please retry") {
			t.Fatalf("the message is not legible: %q", msg)
		}
	}
}

// The messages are the same text in the Python client: test_model_accepted.py holds these literals too.
func TestModelAcceptedMessagesAreTheOnesThePythonClientWrites(t *testing.T) {
	f := modelFixtureWith(t, enforcedParams, workDoc("text-a", "text-b"))
	got := refusedAs(t, f.chain.openJob("job1", 500, "payer", "model-z")).msg
	want := `the model "model-z" is not accepted on this chain: only a registered text or image model ` +
		"that is active now can be named; accepted: text-a, text-b"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	got = refusedAs(t, f.chain.openJob("job1", 500, "payer", modelID)).msg
	want = "the model registry is enforced on this chain: name a registered model id " +
		"(read them with `dendrad query modelregistry current-models`); accepted: text-a, text-b"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	f = modelFixtureWith(t, enforcedParams, `{"height":"100"}`)
	got = refusedAs(t, f.chain.openJob("job1", 500, "payer", "m")).msg
	want = `the model "m" is not accepted on this chain: only a registered text or image model ` +
		"that is active now can be named; the chain lists no such model now"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}
