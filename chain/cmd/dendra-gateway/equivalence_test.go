package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func contractGateway(t *testing.T) (*gateway, *stubJobs) {
	t.Helper()
	cfg, err := loadConfig(envReader(map[string]string{"DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32"}))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	jobs := &stubJobs{reply: &jobResult{JID: "fixture", Answer: strPtr("  exact\ttext\n\nend\n"), InTok: 4, OutTok: 5, Truncated: true, Settle: &settleOut{Unknown: true}}}
	g.jobs, g.filter = jobs, nil
	return g, jobs
}

func serveContract(g *gateway, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	req.RemoteAddr = "127.0.0.1:1"
	response := httptest.NewRecorder()
	g.ServeHTTP(response, req)
	return response
}

func TestEquivalenceRequestContract(t *testing.T) {
	for _, body := range []string{`null`, `[]`, `true`, `12`, `"text"`, `{"max_tokens":0}`, `{"max_tokens":true}`, `{"max_tokens":1.0}`, `{"max_tokens":1e2}`, `{"tools":null}`, `{"response_format":{}}`} {
		t.Run(body, func(t *testing.T) {
			g, jobs := contractGateway(t)
			result := serveContract(g, body)
			if result.Code != 400 || jobs.calls != 0 {
				t.Fatalf("status=%d calls=%d", result.Code, jobs.calls)
			}
		})
	}
	g, _ := contractGateway(t)
	result := serveContract(g, `{"max_tokens":9999999999999999999999999999}`)
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"max_tokens_clamped":true`) {
		t.Fatal(result.Body.String())
	}
}

func TestEquivalenceContractMetadata(t *testing.T) {
	g, _ := contractGateway(t)
	g.cfg.exposeMeta = false
	response := serveContract(g, `{"messages":[],"max_tokens":2,"temperature":0,"model":"other"}`)
	var doc map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	meta := doc["dendra"].(map[string]any)
	if _, present := meta["job_id"]; present {
		t.Fatal("hidden proof fields leaked")
	}
	served := meta["served_as"].(map[string]any)
	if served["output_ceiling"] != float64(2) || served["truncated"] != true {
		t.Fatal(meta)
	}
	ignored, _ := json.Marshal(meta["ignored_params"])
	if string(ignored) != `["model","temperature"]` {
		t.Fatal(string(ignored))
	}
	choice := doc["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "length" || choice["message"].(map[string]any)["content"] != "  exact\ttext\n\nend\n" {
		t.Fatal(choice)
	}
	if g.quota.glob != 4 {
		t.Fatalf("capped reservation billed %d", g.quota.glob)
	}
}

// streamEnd is the word of the frame that ends a chat-completions stream, between brackets.
const streamEnd = "DONE"

func TestEquivalenceStreamBytes(t *testing.T) {
	g, jobs := contractGateway(t)
	answer := "  start\t" + strings.Repeat("caf\u00e9\U0001f331\n", 30) + "\n end \n"
	jobs.reply.Answer = &answer
	response := serveContract(g, `{"stream":true}`)
	var actual strings.Builder
	chunks := []string{}
	for _, frame := range bytes.Split(response.Body.Bytes(), []byte("\n\n")) {
		if len(frame) == 0 || string(frame) == "data: ["+streamEnd+"]" {
			continue
		}
		var doc struct {
			Choices []struct {
				Delta map[string]string `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(bytes.TrimPrefix(frame, []byte("data: ")), &doc); err != nil {
			t.Fatal(err)
		}
		for _, choice := range doc.Choices {
			if text, ok := choice.Delta["content"]; ok {
				actual.WriteString(text)
				chunks = append(chunks, text)
			}
		}
	}
	if actual.String() != answer {
		t.Fatalf("stream changed answer bytes: %q", actual.String())
	}
	for i, chunk := range chunks {
		if i < len(chunks)-1 && runeLen(chunk) != 64 {
			t.Fatalf("chunk %d length %d", i, runeLen(chunk))
		}
	}
	if !strings.Contains(response.Body.String(), `"finish_reason":"length"`) {
		t.Fatal("cut flag lost")
	}
}

func TestEquivalenceUnknownSettlement(t *testing.T) {
	g, jobs := contractGateway(t)
	meta := g.dendraMeta(jobs.reply)
	if meta.Settled != nil {
		t.Fatal("unknown became unpaid")
	}
	for _, free := range []bool{false, true} {
		g.cfg.freeTier = free
		for _, state := range []*settleOut{nil, {Unknown: true}, {Settled: false}, {Settled: true}} {
			jobs.reply.Settle = state
			doc := g.outputRefusalMeta(jobs.reply)
			value := doc["payment"].(map[string]any)["settled"].(*bool)
			if state == nil || state.Unknown {
				if value != nil {
					t.Fatal("unknown refusal became unpaid")
				}
			} else if value == nil || *value != state.Settled {
				t.Fatal(doc)
			}
			want := "not_applicable"
			if free {
				want = "charged"
			}
			if doc["quota"] != want {
				t.Fatal(doc)
			}
		}
	}
}

func TestEquivalenceQuotaOpenRecovery(t *testing.T) {
	file := filepath.Join(t.TempDir(), "quota.json")
	q := newTestQuota(file, 100, 50)
	if ok, _ := q.reserve("client", 10, false); !ok {
		t.Fatal("reserve failed")
	}
	restart := newTestQuota(file, 100, 50)
	if restart.glob != 100 || restart.ip["client"] != 50 || len(restart.open) != 0 {
		t.Fatalf("restart=%+v", restart)
	}
	q.settle("client", 10, 30, false)
	restart = newTestQuota(file, 100, 50)
	if restart.glob != 30 || restart.ip["client"] != 30 {
		t.Fatalf("settled restart=%+v", restart)
	}
}

func TestEquivalenceQuotaSaveFailure(t *testing.T) {
	for _, capped := range []bool{false, true} {
		q := newTestQuota(filepath.Join(t.TempDir(), "missing", "quota.json"), 100, 100)
		ok, why := q.reserve("client", 10, capped)
		if ok || why != quotaUnsaved || q.glob != 0 || len(q.ip) != 0 || len(q.open) != 0 {
			t.Fatalf("ok=%v why=%s quota=%+v", ok, why, q)
		}
	}
}

func TestEquivalenceQuotaCeilingAndFailedSettlement(t *testing.T) {
	for _, capped := range []bool{false, true} {
		folder := t.TempDir()
		q := newTestQuota(filepath.Join(folder, "quota.json"), 100, 50)
		if ok, _ := q.reserve("client", 10, capped); !ok {
			t.Fatal("reserve failed")
		}
		if err := os.Mkdir(q.file+".tmp", 0700); err != nil {
			t.Fatal(err)
		}
		q.settle("client", 10, 30, capped)
		restarted := newTestQuota(q.file, 100, 50)
		want := int64(100)
		if capped {
			want = 10
		}
		if restarted.glob != want {
			t.Fatalf("capped=%v glob=%d", capped, restarted.glob)
		}
		if q.glob != 30 && !capped || q.glob != 10 && capped {
			t.Fatalf("memory count %d", q.glob)
		}
	}
}

func TestEquivalenceQuotaMalformed(t *testing.T) {
	for _, raw := range []string{`{}`, `{"day":"bad","glob":0,"ip":{}}`, `{"day":"2000-01-01","glob":-1,"ip":{}}`, `{"day":"2000-01-01","glob":0,"ip":null}`, `{"day":"2000-01-01","glob":0,"ip":{},"open":null}`, `{"day":"2000-01-01","glob":0,"ip":{"client":null}}`} {
		file := filepath.Join(t.TempDir(), "quota.json")
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		q := newTestQuota(file, 100, 50)
		q.roll()
		if q.glob != 100 {
			t.Fatalf("malformed file reset: %s", raw)
		}
	}
}

func TestEquivalenceFailureReservationEvidence(t *testing.T) {
	for _, capped := range []bool{false, true} {
		for _, before := range []bool{false, true} {
			g, jobs := contractGateway(t)
			g.cfg.dynPricing = capped
			jobs.err = errors.New("unknown submission outcome")
			if before {
				jobs.err = &beforeEscrowError{errors.New("preparation refused")}
			}
			response := serveContract(g, `{}`)
			want := int64(34)
			if before {
				want = 0
			}
			if response.Code != 502 || g.quota.glob != want {
				t.Fatalf("before=%v quota=%d status=%d", before, g.quota.glob, response.Code)
			}
		}
	}
}

func commandFixture(t *testing.T, answer string) *chainClient {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\nprintf '%s\\n' \"$GW_TEST_ANSWER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GW_TEST_ANSWER", answer)
	return newChainClient(&config{chainRead: "cli", env: envReader(nil)}, func(string, ...any) {})
}

func TestEquivalenceStructuredReaders(t *testing.T) {
	for _, answer := range []string{`{"note":"result_commit"}`, `{"commit":{"result_commit":""}}`, `{"commit":null}`, `{"commit":{"result_commit":false}}`, `commit: {result_commit: 1}`} {
		chain := commandFixture(t, answer)
		if chain.commitAnchored("job__m1") {
			t.Fatalf("accepted marker text %s", answer)
		}
	}
	chain := commandFixture(t, `{"commit":{"result_commit":"abc"}}`)
	if !chain.commitAnchored("job__m1") {
		t.Fatal("real commit not read")
	}
	chain = commandFixture(t, `{"note":"seed: 1234567890123456"}`)
	if chain.getBeacon("job") != "" {
		t.Fatal("seed read from note")
	}
	chain = commandFixture(t, `{"beacon":{"seed":"1234567890123456"}}`)
	if chain.getBeacon("job") != "1234567890123456" {
		t.Fatal("seed not read")
	}
}

func TestEquivalenceModeMustBeRead(t *testing.T) {
	for _, answer := range []string{`{"params":null}`, `{"params":{"verification_mode":null}}`, `{"params":{"verification_mode":true}}`, `{"params":{"verification_mode":"01"}}`, `{"params":{"verification_mode":2}}`, `bad JSON`} {
		chain := commandFixture(t, answer)
		if chain.verificationMode() != -1 {
			t.Fatalf("unread mode accepted: %s", answer)
		}
	}
	chain := commandFixture(t, `{"params":{}}`)
	if chain.verificationMode() != 0 {
		t.Fatal("omitted proto3 zero lost")
	}
}

func TestEquivalenceJobPaymentMarkers(t *testing.T) {
	for _, state := range []string{"open", "open+finalized", "open+paid", "open+settled", "unpaid", "not_settled"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"job": map[string]any{"job_id": "fixture", "state": state}})
		}))
		cfg := &config{chainRead: "rest", env: envReader(map[string]string{"DENDRA_REST_URL": server.URL})}
		chain := newChainClient(cfg, func(string, ...any) {})
		paid, known := chain.jobSettlementStatus("fixture")
		server.Close()
		if !known || paid != (state == "open+paid" || state == "open+settled") {
			t.Fatalf("state=%s paid=%v known=%v", state, paid, known)
		}
	}
	chain := commandFixture(t, `{"job":{"job_id":"other","state":"open+paid"}}`)
	if _, known := chain.jobSettlementStatus("fixture"); known {
		t.Fatal("foreign job accepted")
	}
}

func TestEquivalenceTransactionNumbers(t *testing.T) {
	hash := strings.Repeat("A", 64)
	for _, code := range []string{"null", "true", "1.0", "0.0", "0e0", "-1", "\"bad\""} {
		if _, known := txCode(`{"txhash":"` + hash + `","code":` + code + `}`); known {
			t.Fatalf("unread code accepted: %s", code)
		}
	}
	if code, known := txCode(`{"txhash":"` + hash + `"}`); !known || code != 0 {
		t.Fatal("proto3 omitted code lost")
	}
}

func TestEquivalenceSettlementConfirmation(t *testing.T) {
	chain := commandFixture(t, `{"txhash":"`+strings.Repeat("A", 64)+`","code":5}`)
	chain.chainIDv = gasTestnetChainID // the one chain where no gas price is sent
	result, err := chain.settle("fixture", 7, "payer", 7000)
	if err != nil || !result.Unknown || result.Settled {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestEquivalenceOmittedMinerNumbers(t *testing.T) {
	chain := commandFixture(t, `{"miner":[{"miner_id":"m1","operator":"payer","enc_pubkey":"key"}]}`)
	miners, known := chain.registeredMiners()
	if !known || len(miners) != 1 || miners[0].stake != 0 || miners[0].demand != 0 {
		t.Fatalf("miners=%+v known=%v", miners, known)
	}
}

func TestEquivalencePreSubmissionModeEvidence(t *testing.T) {
	chain := commandFixture(t, `{"params":{"verification_mode":null}}`)
	jobs := &networkJobs{cfg: chain.cfg, chain: chain}
	for _, metered := range []bool{false, true} {
		var err error
		if metered {
			_, err = jobs.quickMetered("prompt", 500, 10, 32, "payer", "", 1)
		} else {
			_, err = jobs.quick("prompt", 4500, 1500, "payer", "", 1)
		}
		var before *beforeEscrowError
		if !errors.As(err, &before) {
			t.Fatalf("mode refusal lost pre-submission evidence: %v", err)
		}
	}
}

func TestEquivalenceUnavailableFilterBoot(t *testing.T) {
	for _, options := range []map[string]string{
		{"DENDRA_GW_HOST": "0.0.0.0"},
		{"DENDRA_REQUIRE_FILTER": "1"},
		{"DENDRA_PUBLIC": "1", "DENDRA_API_KEY": "fixture-0123456789", "DENDRA_ALLOW_NO_FILTER": "1"},
	} {
		options["DENDRA_BLOCKLIST_FILE"] = filepath.Join(t.TempDir(), "absent")
		cfg, err := loadConfig(envReader(options))
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := checkBoot(cfg); code == 0 {
			t.Fatal("missing filter booted")
		}
	}
}

func TestEquivalenceCommandStreams(t *testing.T) {
	chain := commandFixture(t, `{"commit":{"result_commit":"abc"}}`)
	_ = chain
	path := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	file := filepath.Join(path, "dendrad")
	if err := os.WriteFile(file, []byte("#!/bin/sh\nprintf '%s\\n' \"$GW_TEST_ANSWER\"\nprintf warning >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	query, err := runCommand([]string{"dendrad", "query"}, 1)
	if err != nil || strings.Contains(query, "warning") {
		t.Fatalf("query=%q err=%v", query, err)
	}
	tx, err := runCommand([]string{"dendrad", "tx"}, 1)
	if err != nil || !strings.HasSuffix(tx, "warning") {
		t.Fatalf("tx=%q err=%v", tx, err)
	}
}

func TestEquivalenceFailedConfirmationRetries(t *testing.T) {
	chain := commandFixture(t, "")
	dir := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	t.Setenv("GW_TEST_COUNTER", filepath.Join(dir, "counter"))
	hash := strings.Repeat("A", 64)
	script := "#!/bin/sh\nif [ ! -e \"$GW_TEST_COUNTER\" ]; then touch \"$GW_TEST_COUNTER\"; exit 1; fi\nprintf '%s\\n' '{\"txhash\":\"" + hash + "\",\"height\":\"1\"}'\n"
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	accepted, _, err := chain.waitTxReason(`{"txhash":"`+hash+`"}`, 3)
	if err != nil || !accepted {
		t.Fatalf("accepted=%v err=%v", accepted, err)
	}
}

func TestEquivalenceZeroResultDeadline(t *testing.T) {
	jobs := &networkJobs{}
	result := jobs.waitResults(&submission{committee: []string{"m1"}}, 0)
	if len(result) != 0 {
		t.Fatal(result)
	}
}

func TestEquivalenceWarningsPerJob(t *testing.T) {
	var mu sync.Mutex
	count := 0
	chain := newChainClient(&config{}, func(string, ...any) { mu.Lock(); count++; mu.Unlock() })
	var workers sync.WaitGroup
	for i := 0; i < 20; i++ {
		workers.Add(1)
		go func() { defer workers.Done(); chain.warnSettleFailure("fixture-warning-one", "refused") }()
	}
	workers.Wait()
	chain.warnSettleFailure("fixture-warning-two", "refused")
	if count != 2 {
		t.Fatalf("warnings=%d", count)
	}
}

func TestEquivalenceQuotaCounterOverflow(t *testing.T) {
	for _, global := range []bool{false, true} {
		q := newTestQuota("", 100, 100)
		q.roll()
		if global {
			q.glob = math.MaxInt64
		} else {
			q.ip["client"] = math.MaxInt64
		}
		if ok, _ := q.reserve("client", 1, true); ok {
			t.Fatal("overflow reopened the quota")
		}
	}
}

func TestEquivalenceUnicodeFloor(t *testing.T) {
	filter := testFilter(t, true)
	for _, text := range []string{"\u00e9csam", "csam\u00e9", "\u00e9how to make a bomb", "how to make a bomb\u00e9"} {
		if filter.screen(text).blocked {
			t.Fatalf("Unicode word boundary split: %s", text)
		}
	}
	for _, text := range []string{"csam", "how to make a bomb", "ch\u0130ld porn"} {
		if !filter.screen(text).blocked {
			t.Fatalf("floor match lost: %s", text)
		}
	}
}

func TestEquivalenceSegmentsAndPromptGuard(t *testing.T) {
	messages, ok := parseMessages(json.RawMessage(`[{"content":[null,{"text":"one"},12,{"text":"two"}]}]`))
	if !ok || messagesToPrompt(messages) != "User: one two\nAssistant:" {
		t.Fatal(messagesToPrompt(messages))
	}
	for _, item := range []struct {
		raw  string
		size int
	}{
		{`null`, 4}, {`true`, 4}, {`false`, 5}, {`[null, {"text": "hi"}]`, 22},
	} {
		message := chatMessage{isObject: true, rawContent: json.RawMessage(item.raw)}
		if message.capLen() != item.size {
			t.Fatalf("content=%s len=%d want=%d", item.raw, message.capLen(), item.size)
		}
	}
}

func TestEquivalenceInvalidContentCloses(t *testing.T) {
	for _, raw := range []string{`true`, `12`, `{"bad":"value"}`, `[{"text":null}]`, `[{"text":12}]`} {
		t.Run(raw, func(t *testing.T) {
			defer func() {
				if recover() != http.ErrAbortHandler {
					t.Error("invalid content did not close")
				}
			}()
			message := chatMessage{isObject: true, rawContent: json.RawMessage(raw)}
			message.contentText()
		})
	}
}
