package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

type freeClientStub struct {
	*freeStub
	try func(prompt, model string, limit int64, meter *txMeter) (*jobResult, error)
}

func (s freeClientStub) quickPriced(prompt string, _, limit int64, _, model string, _ int, meter *txMeter) (*jobResult, error) {
	return s.try(prompt, model, limit, meter)
}

func TestFreeClientAutoModel(t *testing.T) {
	const question = `"messages":[{"role":"user","content":"hi"}]}`
	for name, body := range map[string]string{
		"absent": "{" + question, "empty": `{"model":"",` + question, "auto": `{"model":"auto",` + question,
	} {
		t.Run(name, func(t *testing.T) {
			g, stub := freeGateway(t, nil)
			stub.infos[0], stub.infos[1] = stub.infos[1], stub.infos[0]
			stub.infos = append(stub.infos, modelInfo{id: "text-over-full", priced: true, minFee: 1, priceIn: 5_000_000, priceOut: 1})
			token := takeToken(t, g, freeTestAddress)
			if status, doc := freeBearer(g, token, freeTestAddress, body); status != 200 || doc["model"] != "text-8gb" || stub.callCount() != 1 {
				t.Fatalf("auto model: %d, served %v, %d jobs", status, doc["model"], stub.callCount())
			}
		})
	}
	t.Run("unknown", func(t *testing.T) {
		g, stub := freeGateway(t, nil)
		token := takeToken(t, g, freeTestAddress)
		status, doc := freeBearer(g, token, freeTestAddress, `{"model":"text-unknown",`+question)
		if status != 400 || errCode(doc) != "model_not_accepted" || stub.callCount() != 0 {
			t.Fatalf("unknown model: %d, code %s, %d jobs", status, errCode(doc), stub.callCount())
		}
		msg, _ := doc["error"].(map[string]any)["message"].(string)
		for _, name := range []string{"auto", "text-8gb", "text-48gb", "text-dear", "image-x"} {
			if !strings.Contains(msg, name) {
				t.Errorf("model error misses %s", name)
			}
		}
	})
}

func TestFreeClientDoesNotRetryAnUnprovenSequenceRefusal(t *testing.T) {
	for _, free := range []bool{true, false} {
		testSequenceRefusal(t, free)
	}
}

// The free tier never sends again what may have opened a job; the paid mode keeps its retry.
func testSequenceRefusal(t *testing.T, free bool) {
	f := modelFixture(t, "{}")
	f.cfg.freeBudget = free
	script := `#!/bin/sh
if [ -f "$GW_LOG" ]; then
  echo '{"txhash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","code":4,"raw_log":"fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over its open jobs"}'
else
  echo 'account sequence mismatch, expected 8, got 7'
fi
echo "$*" >> "$GW_LOG"
`
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.log), "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	output, err := f.chain.txFrom("payer", "open-job", []string{"job1", "500"}, nil, &txMeter{})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := f.chain.txVerdict(output, 0)
	if calls := f.calls(openJobPrefix); !free {
		if len(calls) != 2 {
			t.Fatalf("%d sends in paid mode, want 2", len(calls))
		}
	} else if len(calls) != 1 || rec.class != txUnknown {
		t.Fatalf("%d sends for an unproven refusal, outcome %v", len(calls), rec.class)
	}
}

func TestFreeClientAutoRetriesOnlyProvenRefusal(t *testing.T) {
	const secondSend = txClass(-1) // the opening was sent twice, both times refused before any broadcast
	tokens := promptTokens("User: hi\nAssistant:") + 32
	for _, tc := range []struct {
		name, model, refusal string
		class                txClass
		budget               string
		wantStatus, attempts int
		wantSpent            int64
		wantCharged          bool
	}{
		{"simulation", "auto", "no_covering_miner", txNotSent, "5600", 200, 2, 3100, true},
		{"check refused", "auto", "no_covering_miner", txCheckRefused, "5600", 200, 2, 3100, true},
		{"included failed", "auto", "no_covering_miner", txIncludedFailed, "5600", 200, 2, 3200, true},
		{"fallback over budget", "auto", "no_covering_miner", txIncludedFailed, "5499", 429, 1, 100, true},
		{"second send", "auto", "no_covering_miner", secondSend, "5600", 502, 1, 0, false},
		{"already opened", "auto", "no_covering_miner", txIncludedOK, "9600", 502, 1, 1100, true},
		{"unknown outcome", "auto", "no_covering_miner", txUnknown, "9600", 502, 1, 3400, true},
		{"pool unavailable", "auto", "work_pool_unavailable", txNotSent, "5600", 200, 2, 3100, true},
		{"pool unavailable with unknown outcome", "auto", "work_pool_unavailable", txUnknown, "9600", 502, 1, 3400, true},
		{"explicit model", "text-8gb", "no_covering_miner", txNotSent, "5600", 502, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stub := freeGateway(t, map[string]string{
				"DENDRA_FREE_UDNDR_DAY": tc.budget, "DENDRA_FREE_MAX_FEE_UDNDR": "3000", "DENDRA_MAX_PROMPT_CHARS": "100",
				"DENDRA_FREE_TOK_IP": fmt.Sprint(tokens),
			})
			var tried []string
			g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
				tried = append(tried, model)
				if len(tried) == 1 {
					class := tc.class
					if class == secondSend {
						class = txNotSent
						meter.add(txRecord{sub: "open-job", class: class})
					}
					meter.add(txRecord{sub: "open-job", class: class, fee: 100})
					return nil, &openJobRefusal{errors.New("opening refused"), tc.refusal, "opening refused"}
				}
				meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
				answer := "second model answer"
				return &jobResult{ServedModel: model, Answer: &answer}, nil
			}}
			key := takeFreeKey(t, g, freeTestAddress)
			credential, ok := g.checkFreeKey(key)
			if !ok {
				t.Fatal("the test key did not validate")
			}
			body := strings.Replace(freeTestChat, "text-8gb", tc.model, 1)
			status, doc := freeBearer(g, key, freeTestAddress, body)
			if status != tc.wantStatus || len(tried) != tc.attempts || (len(tried) > 0 && tried[0] != "text-8gb") {
				t.Errorf("auto opening: status %d, want %d, attempts %v, code %s", status, tc.wantStatus, tried, errCode(doc))
			}
			if len(tried) == 2 && (tried[1] != "text-48gb" || doc["model"] != tried[1]) {
				t.Errorf("fallback tried %v, served %v", tried, doc["model"])
			}
			if tc.name == "fallback over budget" && errCode(doc) != "free_budget_daily" {
				t.Errorf("fallback refused with %s, want free_budget_daily", errCode(doc))
			}
			spent, todayHeld, held, _ := g.quota.budgetState()
			if spent != tc.wantSpent || todayHeld != 0 || held != 0 || g.quota.busyAll != 0 {
				t.Errorf("spent %d, want %d, held %d/%d, busy %d", spent, tc.wantSpent, todayHeld, held, g.quota.busyAll)
			}
			var wantTokens int64
			if tc.wantCharged {
				wantTokens = tokens
			}
			bucket, _ := addressBucket(freeTestAddress)
			if byIP, byKey := g.quota.ip["ip:"+g.quota.privateKey(bucket)], g.quota.ip[credential]; byIP != wantTokens || byKey != wantTokens {
				t.Errorf("charged %d address tokens and %d key tokens, want %d each", byIP, byKey, wantTokens)
			}
		})
	}
}

func TestFreeClientNoOpsAndCompletionLimit(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		limit        int64
		ignored      []any
	}{
		{"null", `"tools":null,"tool_choice":null,"response_format":null,"max_tokens":null,"max_completion_tokens":5`, 5,
			[]any{"response_format", "tool_choice", "tools"}},
		{"empty tools", `"tools":[],"tool_choice":"auto","response_format":{"type":"text"},"max_completion_tokens":7`, 7,
			[]any{"response_format", "tool_choice", "tools"}},
		{"max tokens wins", `"tool_choice":"none","max_tokens":3,"max_completion_tokens":14`, 3,
			[]any{"max_completion_tokens", "tool_choice"}},
		{"null limits", `"max_tokens":null,"max_completion_tokens":null`, 32, []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stub := freeGateway(t, nil)
			var limit int64
			g.jobs = freeClientStub{stub, func(_, model string, out int64, meter *txMeter) (*jobResult, error) {
				limit = out
				answer := "answer"
				return &jobResult{ServedModel: model, Answer: &answer}, nil
			}}
			body := strings.TrimSuffix(freeTestChat, "}") + "," + tc.fields + "}"
			status, doc := freeBearer(g, takeToken(t, g, freeTestAddress), freeTestAddress, body)
			if status != 200 || limit != tc.limit {
				t.Fatalf("completion: status %d, code %s, limit %d", status, errCode(doc), limit)
			}
			meta := doc["dendra"].(map[string]any)
			if !reflect.DeepEqual(meta["ignored_params"], tc.ignored) {
				t.Errorf("ignored parameters %v, want %v", meta["ignored_params"], tc.ignored)
			}
		})
	}
}

func TestFreeClientMessagesAreCheckedBeforeEscrow(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_MAX_PROMPT_CHARS": "100"})
	token := takeToken(t, g, freeTestAddress)
	g.filter = testFilter(t, false)
	g.filter.cfg.patterns = []compiledPattern{{cat: "test", re: regexp.MustCompile("reserved phrase")}}
	var gotPrompt string
	g.jobs = freeClientStub{stub, func(prompt, model string, _ int64, _ *txMeter) (*jobResult, error) {
		gotPrompt = prompt
		answer := "answer"
		return &jobResult{ServedModel: model, Answer: &answer}, nil
	}}
	parts := func(value string) string {
		return `{"model":"text-8gb","messages":[{"role":"user","content":` + value + `}]}`
	}
	cases := []struct {
		body, code string
		status     int
	}{
		{`{}`, "invalid_messages", 400},
		{`{"messages":[]}`, "invalid_messages", 400},
		{`{"messages":[2]}`, "invalid_messages", 400},
		{`{"messages":[{}]}`, "invalid_messages", 400},
		{parts(`" "`), "invalid_messages", 400},
		{parts(`null`), "invalid_messages", 400},
		{parts(`[]`), "invalid_messages", 400},
		{parts(`[{"type":"image_url","text":"hi"}]`), "invalid_messages", 400},
		{parts(`[{"type":"image_url"}]`), "invalid_messages", 400},
		{parts(`[{"type":"text","text":null}]`), "invalid_messages", 400},
		{parts(`[{"type":"text","text":"` + strings.Repeat("x", 101) + `"}]`), "prompt_too_long", 413},
		{parts(`[{"type":"text","text":"reserved"},{"type":"text","text":"phrase"}]`), "illegal_content", 403},
		{strings.TrimSuffix(freeTestChat, "}") + `,"tools":[{}]}`, "unsupported_parameters", 400},
		{strings.TrimSuffix(freeTestChat, "}") + `,"tool_choice":{"type":"function"}}`, "unsupported_parameters", 400},
		{strings.TrimSuffix(freeTestChat, "}") + `,"response_format":{"type":"json_object"}}`, "unsupported_parameters", 400},
		{strings.TrimSuffix(freeTestChat, "}") + `,"max_completion_tokens":0}`, "invalid_output_limit", 400},
		{`{`, "invalid_json", 400},
	}
	for _, tc := range cases {
		status, doc := freeBearer(g, token, freeTestAddress, tc.body)
		if status != tc.status || errCode(doc) != tc.code {
			t.Errorf("request %s: %d, code %s, want %d %s", tc.body, status, errCode(doc), tc.status, tc.code)
		}
	}
	if status, doc := serveFree(g, "GET", "/v1/chat/completions", "", freeTestAddress, nil); status != 405 || errCode(doc) != "method_not_allowed" {
		t.Errorf("GET chat: %d, code %s", status, errCode(doc))
	}
	if gotPrompt != "" || g.quota.spent != 0 || len(g.quota.inflight) != 0 {
		t.Fatal("an invalid request reached the job engine or ledger")
	}
	status, doc := freeBearer(g, token, freeTestAddress, parts(`[{"type":"text","text":"hello"},{"type":"text","text":"world"}]`))
	if status != 200 || !strings.Contains(gotPrompt, "User: hello world") {
		t.Errorf("text parts: status %d, code %s, prompt %q", status, errCode(doc), gotPrompt)
	}
}

type freeDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *freeDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

func TestFreeClientChunkedBodyBounds(t *testing.T) {
	g, stub := freeGateway(t, nil)
	g.cfg.maxBody = int64(len(freeTestChat))
	token := takeToken(t, g, freeTestAddress)
	post := func(body string) *freeDeadlineRecorder {
		wire := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: local\r\nContent-Type: application/json\r\n"+
			"Transfer-Encoding: chunked\r\nAuthorization: Bearer %s\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", token, len(body), body)
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(wire)))
		if err != nil || req.ContentLength != -1 || req.Header.Get("Content-Length") != "" {
			t.Fatalf("chunked request normalization: %v", err)
		}
		req.RemoteAddr = freeTestAddress
		rec := &freeDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		g.ServeHTTP(rec, req)
		return rec
	}
	rec := post(freeTestChat)
	if rec.Code != 200 || stub.callCount() != 1 || len(rec.deadlines) < 2 || rec.deadlines[0].IsZero() ||
		!rec.deadlines[len(rec.deadlines)-1].IsZero() || rec.Header().Get("Connection") != "" {
		t.Fatalf("valid chunked request: status %d, jobs %d, deadlines %v", rec.Code, stub.callCount(), rec.deadlines)
	}
	if rec = post(freeTestChat + " "); rec.Code != 413 || rec.Header().Get("Connection") != "close" || stub.callCount() != 1 {
		t.Errorf("oversized chunked request: status %d, jobs %d", rec.Code, stub.callCount())
	}
	cap := 4 * g.cfg.freeMaxInflight
	for range cap {
		if !g.bodies.take([]string{"occupied"}, []int{cap}, cap) {
			t.Fatal("could not fill the read slots")
		}
	}
	if rec = post(freeTestChat); rec.Code != 503 || stub.callCount() != 1 {
		t.Errorf("chunked body with all read slots occupied: status %d, jobs %d", rec.Code, stub.callCount())
	}
}
