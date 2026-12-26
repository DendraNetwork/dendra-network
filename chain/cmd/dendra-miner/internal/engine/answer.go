package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The reasoning of a job has its own allowance: it never uses the tokens the client asked for. The time starts with
// the first token, so loading a model does not count, and stays well under the wait of the gateway (240 seconds). A
// card that loses much of that time without an answer does not reason for a while, so as not to lose it on each job.
const (
	reasoningTokens = 1024
	reasoningRest   = 10 * time.Minute
)

var reasoningTime = 30 * time.Second // a variable for the tests alone

var (
	errReasoning = errors.New("the reasoning ended without an answer")
	resting      sync.Map // of an engine's endpoint and model, the time until which it does not reason
)

// Answer serves a job: the model reasons first, and only its final answer is returned and counted. When the reasoning
// is refused by the engine or passes its allowance, the job is asked again without it, within the same bound.
func (e *Engine) Answer(prompt string, limit int, bound time.Duration) (string, int, int, error) {
	return e.AnswerLive(prompt, limit, bound, nil)
}

// AnswerLive is Answer, and tells what the model is doing while it does it. A nil tell hears nothing, and the engine gets
// the same requests as before. The answer returned is the only one: the words told are the same, or were withdrawn.
func (e *Engine) AnswerLive(prompt string, limit int, bound time.Duration, tell Tell) (string, int, int, error) {
	if e.Name == "mock" {
		return e.direct(prompt, limit, bound, tell)
	}
	if bound == 0 {
		bound = inferenceTimeout()
	}
	started := time.Now()
	if until, ok := resting.Load(e.restKey()); ok && started.Before(until.(time.Time)) {
		return e.direct(prompt, limit, bound, tell)
	}
	words := newTeller(tell, true)
	answer, inTok, outTok, err := e.reason(prompt, OutputLimit(limit), bound, words)
	words.end(answer, err)
	if err == nil {
		return answer, inTok, outTok, nil
	}
	left := bound - time.Since(started)
	if left <= 0 {
		return "", 0, 0, err
	}
	return e.direct(prompt, limit, left, tell)
}

func (e *Engine) restKey() [2]string { return [2]string{e.Endpoint, e.Model} }

func (e *Engine) rest() { resting.Store(e.restKey(), time.Now().Add(reasoningRest)) }

// openStream asks the engine for a streamed generation. The caller closes the body.
func openStream(ctx context.Context, url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, errors.New("inference engine refused")
	}
	return resp, nil
}

// reason streams one generation, so that the reasoning and the answer are each held to their own limit.
func (e *Engine) reason(prompt string, limit int, bound time.Duration, words *teller) (string, int, int, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	tokens := reasoningTokens + limit
	if e.NumCtx > 0 {
		// A context that fills loses the question, so the generation stops before. The template adds to the prompt, and
		// text rarely takes more than a token for two bytes. The engine's "shift" would do the same, but it reloads the
		// model each time a request without it, such as a probe, follows one with it.
		tokens = min(tokens, e.NumCtx-64-len(prompt)/2)
	}
	if tokens <= reasoningTokens {
		return "", 0, 0, errReasoning
	}
	options := generationOptions(tokens, e.NumCtx)
	body, err := json.Marshal(wire.Object{"model": e.Model, "prompt": prompt, "stream": true, "think": true,
		"options": options})
	if err != nil {
		return "", 0, 0, err
	}
	resp, err := openStream(ctx, strings.TrimRight(e.Endpoint, "/")+"/api/generate", body)
	if err != nil {
		return "", 0, 0, err
	}
	defer resp.Body.Close()
	var last struct {
		Model           string `json:"model"`
		Response        string `json:"response"`
		Thinking        string `json:"thinking"`
		Done            bool   `json:"done"`
		DoneReason      string `json:"done_reason"`
		PromptEvalCount uint32 `json:"prompt_eval_count"`
		EvalCount       uint32 `json:"eval_count"`
		EvalDuration    int64  `json:"eval_duration"`
		PromptEvalTime  int64  `json:"prompt_eval_duration"`
	}
	var thinking, response strings.Builder
	var thought, visible int
	var patience *time.Timer
	var first time.Time
	stream := json.NewDecoder(io.LimitReader(resp.Body, wire.MaxHTTPBody))
	for !last.Done && visible < limit {
		last.Response, last.Thinking = "", ""
		if err := stream.Decode(&last); err != nil {
			return "", 0, 0, err
		}
		if patience == nil {
			first = time.Now()
			patience = time.AfterFunc(reasoningTime, func() {
				e.rest()
				cancel()
			})
			defer patience.Stop()
		}
		if last.Thinking != "" {
			words.reasoning()
			thinking.WriteString(last.Thinking)
			if thought++; thought > reasoningTokens {
				if time.Since(first) > reasoningTime*2/3 {
					e.rest()
				}
				return "", 0, 0, errReasoning
			}
		}
		if last.Response != "" {
			patience.Stop()
			response.WriteString(last.Response)
			words.write(last.Response)
			visible++
		}
	}
	// A full context cuts an answer the client's limit still allows. Without the reasoning there is more room, but a
	// long answer is not worth its time twice: the gateway would stop waiting.
	if last.Done && last.DoneReason == "length" && visible < limit && time.Since(started) < reasoningTime {
		return "", 0, 0, errReasoning
	}
	answer, err := finalAnswer(response.String())
	if err != nil {
		return "", 0, 0, err
	}
	if strings.Contains(answer, "</think>") { // a reasoning the engine did not recognise
		return "", 0, 0, errReasoning
	}
	tokens, spent := int(last.EvalCount), time.Duration(last.EvalDuration)
	if !last.Done || spent < 0 || spent > 24*time.Hour {
		tokens, spent = 0, 0
	}
	e.Telemetry.NoteRate(last.Model, uint64(tokens), spent, time.Now())
	e.noteReading(uint64(last.PromptEvalCount), time.Duration(last.PromptEvalTime), time.Now())
	e.Telemetry.Add("generation", time.Since(started), tokens, spent)
	if spent > 0 {
		// The speed covers every word generated; the duration does too.
		words, _ := json.Marshal(wire.Object{"response": thinking.String() + " " + response.String(), "eval_duration": spent.Nanoseconds()})
		hwsend.NoteSpeed(hwsend.SpeedFile(os.Getenv), e.Model, words, time.Now())
	}
	inTok := int(last.PromptEvalCount)
	if inTok == 0 {
		inTok = max(1, utf8.RuneCountInString(prompt)/4)
	}
	return answer, inTok, visible, nil
}
