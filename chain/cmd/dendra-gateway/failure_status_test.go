package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Bench for the gateway's failure shape: an inference that failed must not read as an answer.
// A total failure returned as a 200 with finish_reason stop and an apology in the assistant's
// message is the worst shape an error can take: no client raises on it, none retries it, and
// a caller cannot tell it from a model that really replied that sentence. The stubbed runner
// replaces the two client entry points (which one runs depends on the pricing mode), and the
// real handler is questioned over real HTTP. The streaming branch is asked too: it sends its
// 200 and its headers before any content exists. Every case has its twin: a real answer must
// keep its 200, its content, its finish_reason and a non-zero usage, so a fix that turned
// every response into an error fails as well.

// stubJobs replaces the client engine the way the prototype's bench replaces the two module
// functions: whatever the reply holds, both pricing modes answer with it.
type stubJobs struct {
	reply *jobResult
	err   error
	calls int
	model string // the model of the last call
}

func (s *stubJobs) quick(_ string, _, _ int64, _, model string, _ int) (*jobResult, error) {
	s.calls++
	s.model = model
	return s.reply, s.err
}

func (s *stubJobs) quickMetered(_ string, _, _, _ int64, _, model string, _ int) (*jobResult, error) {
	s.calls++
	s.model = model
	return s.reply, s.err
}

// failureBench boots a paid-mode gateway, whose quota path never runs, with the meta on, and
// hands back the server URL and the stub to retarget per case.
func failureBench(t *testing.T) (string, *stubJobs) {
	t.Helper()
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_FREE_TIER": "0", "DENDRA_SCREEN_OUTPUT": "0", "DENDRA_EXPOSE_META": "1",
	}))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	jobs := &stubJobs{}
	g.jobs = jobs
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv.URL, jobs
}

// post sends one chat request and returns the status and the body.
func post(t *testing.T, url, text string, stream bool) (int, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model": "dendra", "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", url+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func requireErrorShape(t *testing.T, status int, body string, wantCode int) {
	t.Helper()
	if status != wantCode {
		t.Fatalf("status = %d, want %d (body: %s)", status, wantCode, body)
	}
	// The body must be an error object, never a completion carrying the error as text.
	var doc struct {
		Error   map[string]any `json:"error"`
		Choices []any          `json:"choices"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("the body is not JSON: %s", body)
	}
	if doc.Error == nil {
		t.Errorf("the body carries no error object: %s", body)
	}
	if len(doc.Choices) != 0 {
		t.Errorf("a failure carries choices: %s", body)
	}
}

// errBoom is the raised-exception shape of the stub: the engine itself failed.
type errBoom struct{}

func (errBoom) Error() string { return "boom" }

func strPtr(s string) *string { return &s }

func Test_gateway_failure_status(t *testing.T) {
	url, jobs := failureBench(t)

	t.Run("what must fail, and must be seen to fail", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			reply *jobResult
			err   error
			want  int
		}{
			{"the engine raised -> 502", nil, errBoom{}, 502},
			{"no result at all -> 502", nil, nil, 502},
			{"result carries an error -> 502", &jobResult{Err: "no miner"}, nil, 502},
			{"result without an answer -> 504", &jobResult{JID: "j1", Answer: strPtr("")}, nil, 504},
		} {
			t.Run(c.name, func(t *testing.T) {
				jobs.reply, jobs.err = c.reply, c.err
				status, body := post(t, url, "hello", false)
				requireErrorShape(t, status, body, c.want)
			})
		}
	})

	t.Run("the streaming branch, which cannot retract a 200 once its headers are out", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			reply *jobResult
			err   error
			want  int
		}{
			{"stream + the engine raised -> 502", nil, errBoom{}, 502},
			{"stream + no result -> 502", nil, nil, 502},
			{"stream + empty answer -> 504", &jobResult{JID: "j1", Answer: strPtr("")}, nil, 504},
		} {
			t.Run(c.name, func(t *testing.T) {
				jobs.reply, jobs.err = c.reply, c.err
				status, _ := post(t, url, "hello", true)
				if status != c.want {
					t.Errorf("streaming status = %d, want %d", status, c.want)
				}
			})
		}
	})

	t.Run("and what must still pass: a real success stays a success", func(t *testing.T) {
		jobs.reply, jobs.err = &jobResult{
			JID: "j9", Answer: strPtr("forty-two"), InTok: 3, OutTok: 5,
			Committee: []string{"m1"}, Settle: &settleOut{Settled: true},
		}, nil
		status, body := post(t, url, "hello", false)
		if status != 200 {
			t.Fatalf("success status = %d, want 200", status)
		}
		var doc struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				TotalTokens int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("the body is not JSON: %s", body)
		}
		if len(doc.Choices) != 1 || doc.Choices[0].Message.Content != "forty-two" {
			t.Errorf("the answer is not served: %s", body)
		}
		if len(doc.Choices) != 1 || doc.Choices[0].FinishReason != "stop" {
			t.Errorf("finish_reason is not stop: %s", body)
		}
		if doc.Usage.TotalTokens != 8 {
			t.Errorf("usage.total_tokens = %d, want 8", doc.Usage.TotalTokens)
		}

		status, body = post(t, url, "hello", true)
		if status != 200 {
			t.Errorf("streaming success status = %d, want 200", status)
		}
		if !strings.Contains(body, "forty-two") {
			t.Errorf("the stream carries no content: %s", body)
		}
		if !strings.Contains(body, "data: ["+streamEnd+"]") {
			t.Errorf("the stream does not close with its end frame: %s", body)
		}
	})
}

// Test_quota_block_is_a_429 pins the one failure the quota writes, at the unit the quota
// decides: a blocked free-tier request is an error status naming the exhausted quota, never
// an assistant message reading like one.
func Test_quota_block_is_a_429(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_FREE_TIER": "1", "DENDRA_FREE_TOK_DAY": "10", "DENDRA_FREE_TOK_IP": "5",
		"DENDRA_SCREEN_OUTPUT": "0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	g.jobs = &stubJobs{reply: &jobResult{JID: "j2", Answer: strPtr("x")}}
	msgs := []chatMessage{{role: strPtr("user"), rawContent: json.RawMessage(`"hi"`), isObject: true}}
	answer, out := g.runDendra(msgs, "", "192.0.2.11", "192.0.2.11")
	if out.fail == nil || out.fail.http != 429 || out.fail.code != "quota_exhausted" {
		t.Errorf("quota block = %+v, want 429 quota_exhausted", out.fail)
	}
	if !strings.HasPrefix(answer, "[Free tier] ") {
		t.Errorf("the blocked answer = %q, want the free-tier notice", answer)
	}
}
