package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const defaultJudgeModel = "qwen3:30b-a3b-instruct-2507-q4_K_M"

var errJudgeContextFull = judgeHold{"context-full", "the judge's context cannot hold the full input and its reply"}
var errJudgeContextUnreadable = judgeHold{"context-unreadable", "the judge's context or input token count could not be read"}

// errJudgeOutOfTime ends the engine calls of a judgement whose time is over (judge_sealed.go::boundJudgement).
var errJudgeOutOfTime = judgeHold{"out-of-time", "the judgement did not end before its seat had to be sealed"}

// errJudgeCommitOver ends a judgement whose seat can no longer be sealed. It counts apart from the abstentions sealed late.
var errJudgeCommitOver = judgeHold{"commit-over", "the commit phase ended before this seat held a vote, so nothing was sealed; check that this judge and its node stay up"}

type judgeContextOverflow struct{ promptTokens any }

func (e judgeContextOverflow) Error() string { return errJudgeContextFull.Error() }
func (e judgeContextOverflow) Unwrap() error { return errJudgeContextFull }

type judgeEngine struct {
	telemetry       *inferenceSamples
	reference       engine
	endpoint, model string
	shared          bool
	timeout         time.Duration
	used            bool
	strikes, numCtx int // numCtx: the context of the judge's calls (serve_gate.go::judgeServes), 0 for none
	pause           time.Time
	ctx             context.Context // the time of the judgement under way; nil outside one
}

type judgeHold struct{ stage, why string }

func (h judgeHold) Error() string { return h.why }

func judgeErrorStage(err error) string {
	var split judgeSplitFailed
	if errors.As(err, &split) {
		return judgeSplitUnmatched
	}
	var h judgeHold
	if errors.As(err, &h) {
		return h.stage
	}
	return "judge-error"
}

func newJudgeEngine() (judgeEngine, error) {
	var e judgeEngine
	t := strings.TrimSpace(os.Getenv("DENDRA_JUDGE_TIMEOUT_S"))
	if t == "" {
		t = "120"
	}
	seconds, err := strconv.ParseFloat(t, 64)
	if err != nil || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return e, judgeUsageError("DENDRA_JUDGE_TIMEOUT_S must be positive and finite")
	}
	e.timeout = max(time.Nanosecond, judgeDuration(seconds))
	e.reference = engine{Name: "ollama", Endpoint: env("OLLAMA_ENDPOINT", "http://localhost:11434"), Model: env("OLLAMA_MODEL", "llama3.1:8b-instruct-q4_K_M"),
		EmbedMode: strings.ToLower(env("DENDRA_EMBED_MODE", "hash")), EmbedModel: os.Getenv("DENDRA_EMBED_API_MODEL")}
	if e.reference.EmbedMode == "st" {
		return e, errors.New("sentence-transformers embedding is outside this port")
	}
	explicit := judgeEndpoint(os.Getenv("DENDRA_JUDGE_ENDPOINT"))
	e.reference.Endpoint = judgeEndpoint(e.reference.Endpoint)
	e.endpoint = explicit
	if e.endpoint == "" {
		e.endpoint = e.reference.Endpoint
	}
	e.shared = explicit != "" && e.reference.Endpoint == explicit
	return e, nil
}

func judgeEndpoint(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }

func judgeFloat(name string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return fallback
	}
	return f
}

func (e *judgeEngine) probe() error {
	if e.shared {
		if judgeListed(e.get("/api/tags"), e.reference.Model) == nil {
			return errors.New("reference model is absent or its model list is unreadable")
		}
		return nil
	}
	_, _, _, err := e.reference.Generate("ok", 0, judgeReferenceTimeout())
	return err
}

func judgeReferenceTimeout() time.Duration {
	return judgeDuration(float64(max(1, intEnv("OLLAMA_TIMEOUT", 600))))
}

func judgeModelRef(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.Contains(s[strings.LastIndexByte(s, '/')+1:], ":") {
		s += ":latest"
	}
	return s
}

func judgeListed(d object, model string) object {
	rows, _ := d["models"].([]any)
	want := judgeModelRef(model)
	for _, row := range rows {
		m := obj(row)
		if want != "" && (judgeModelRef(text(m["name"])) == want || judgeModelRef(text(m["model"])) == want) {
			return m
		}
	}
	return nil
}

func (e *judgeEngine) get(path string) object {
	d, _ := e.call("GET", e.endpoint, path, nil, 5*time.Second)
	return d
}

func (e *judgeEngine) call(method, endpoint, path string, payload object, timeout time.Duration) (object, error) {
	var b []byte
	if payload != nil {
		var err error
		b, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	ctx := e.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	out, status, err := wire.HTTPJSONContext(ctx, method, endpoint+path, b, nil, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errJudgeOutOfTime
		}
		return nil, errors.New("judge engine request failed")
	}
	if status < 200 || status >= 300 {
		if status == 400 && payload["truncate"] == false {
			// The engine wraps the runner's error object as JSON text.
			if outer, err := parse(out); err == nil {
				if inner, err := parse([]byte(text(outer["error"]))); err == nil {
					detail := obj(inner["error"])
					if detail["type"] == "exceed_context_size_error" {
						return nil, judgeContextOverflow{promptTokens: detail["n_prompt_tokens"]}
					}
				}
			}
		}
		if judgeOOM(string(out)) {
			return nil, errors.New("judge engine out of memory")
		}
		return nil, fmt.Errorf("judge engine HTTP %d", status)
	}
	if !utf8.Valid(out) {
		return nil, errors.New("judge engine response is not UTF-8")
	}
	d, err := parse(out)
	if err != nil {
		return nil, errors.New("judge engine response unreadable")
	}
	return d, nil
}

// cut names the end of the judgement's time as the cause of a call that failed after it, wherever the call was.
func (e *judgeEngine) cut(err error) error {
	if err != nil && e.ctx != nil && e.ctx.Err() != nil {
		return errJudgeOutOfTime
	}
	return err
}

func judgeResponse(d object) (string, error) {
	v, exists := d["response"]
	if !exists {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New("judge engine response is not text")
	}
	return s, nil
}

func (e *judgeEngine) calls(c *chain) judgeCalls {
	return judgeCalls{
		fields: c.judgeCommitFields, root: c.judgeRoot, embed: e.reference.Embedding, generate: e.generate,
		count:    e.count,
		coherent: func(s string) (judgeTruth, error) { return e.chat(judgeCoherenceRules, judgeField{"TEXT", s}) },
		relevant: func(p, s string) (judgeTruth, error) {
			return e.chat(judgeRelevanceRules, judgeField{"QUESTION", p}, judgeField{"ANSWER", s})
		},
		compare: func(q, a, b string) (judgeTruth, error) {
			return e.chat(judgeSameRules, judgeField{"QUESTION", q}, judgeField{"REFERENCE", a}, judgeField{"CANDIDATE", b})
		},
		open: func(q string) (judgeTruth, error) { return e.chat(judgeOpenRules, judgeField{"QUESTION", q}) },
	}
}

// chat makes one stage call through the engine's chat route: the rules and the fence of
// the call in the system turn, the fenced data in the user turn. The reply is one verdict word or unreadable.
func (e *judgeEngine) chat(rules string, fields ...judgeField) (reading judgeTruth, err error) {
	defer func() { err = e.cut(err) }()
	system, user, err := judgeChatTurns(rules, fields)
	if errors.Is(err, errJudgeFence) {
		return judgeUnknown, nil
	}
	if err != nil {
		return judgeUnknown, err
	}
	keep, loaded, err := e.guardModel(e.model)
	if err != nil {
		return judgeUnknown, err
	}
	predict, err := strconv.Atoi(env("DENDRA_JUDGE_NUM_PREDICT", "32"))
	if err != nil || predict <= 0 {
		return judgeUnknown, errJudgeContextUnreadable
	}
	options := e.loadOptions()
	options["temperature"], options["num_predict"] = 0, predict
	payload := object{"model": e.model, "stream": false, "truncate": false, "keep_alive": keep,
		"messages": []any{object{"role": "system", "content": system}, object{"role": "user", "content": user}},
		"options":  options}
	started := time.Now()
	d, err := e.call("POST", e.endpoint, "/api/chat", payload, e.timeout)
	if err != nil {
		return judgeUnknown, err
	}
	elapsed := time.Since(started)
	window, loadedWindow := judgeWhole(loaded["context_length"], false)
	if loaded == nil || (loadedWindow && e.numCtx > 0 && window != uint64(e.numCtx)) {
		// The call loaded the model, or reloaded it in the context it asks for: read the window of the runner that
		// answered. The earlier reading stands when the model has left memory since.
		if row, err := e.loaded(e.model); err == nil && row != nil {
			window, loadedWindow = judgeWhole(row["context_length"], false)
		}
	}
	if err := judgeCheckContext(d, window, loadedWindow, e.numCtx, uint64(predict)); err != nil {
		return judgeUnknown, err
	}
	msg, exists := d["message"]
	if !exists {
		return judgeUnknown, nil
	}
	content, ok := obj(msg)["content"].(string)
	if !ok {
		return judgeUnknown, errors.New("judge engine message is not text")
	}
	noteEngineSample(e.telemetry, d, elapsed)
	return judgeReadReply(content), nil
}

func judgeCheckContext(d object, window uint64, loaded bool, requested int, replyTokens uint64) error {
	tokens, counted := judgeWhole(d["prompt_eval_count"], false)
	if !counted || !loaded {
		return errJudgeContextUnreadable
	}
	if requested > 0 {
		window = min(window, uint64(requested))
	}
	if tokens > window || replyTokens > window-tokens {
		return errJudgeContextFull
	}
	return nil
}

// count runs the reference model on the answer without a template and decodes at most one token.
// The engine reports the full prompt count even when the answer exceeds the window.
func (e *judgeEngine) count(answer string) (int, bool, error) {
	options := object{}
	if e.reference.NumCtx > 0 {
		options = workContextOptions(e.reference.Model, e.reference.NumCtx)
	}
	options["num_predict"] = 1
	payload := object{"model": e.reference.Model, "prompt": answer, "raw": true, "stream": false,
		"truncate": false, "options": options}
	if e.shared {
		keep, err := e.guardCall(e.reference.Model)
		if err != nil {
			return 0, false, err
		}
		payload["keep_alive"] = keep
	}
	started := time.Now()
	d, err := e.call("POST", e.reference.Endpoint, "/api/generate", payload, judgeReferenceTimeout())
	value := d["prompt_eval_count"]
	if err != nil {
		var overflow judgeContextOverflow
		if !errors.As(err, &overflow) {
			return 0, false, nil
		}
		value = overflow.promptTokens
	}
	n, ok := judgeWhole(value, false)
	if !ok || n > math.MaxInt {
		return 0, false, nil
	}
	if err == nil {
		e.telemetry.Add("generation", time.Since(started), 0, 0)
	}
	return int(n), true, nil
}

var judgeArrow = regexp.MustCompile("[=\uff1d\ufe66][ \t\u00a0\u200b-\u200d\u2060\ufeff]*[>\uff1e\ufe65]|[\u21d2\u27f9]")

// judgeClip normalizes prompt punctuation without dropping any of the field.
func judgeClip(s string) string {
	s = strings.Map(func(r rune) rune {
		if mark, ok := judgeQuoteMarks[r]; ok {
			return mark
		}
		return r
	}, s)
	return judgeArrow.ReplaceAllString(s, "->")
}

func (e *judgeEngine) generate(prompt string, cap *int, temperature float64) (answer string, err error) {
	defer func() { err = e.cut(err) }()
	n := 0
	if cap != nil {
		n = *cap
	}
	n = judgeEffectiveCap(n)
	if n <= 0 {
		return "", fmt.Errorf("the reference engine output ceiling must be a positive integer: %w", errJudgeContextUnreadable)
	}
	payload := object{"model": e.reference.Model, "prompt": prompt, "stream": false, "truncate": false,
		"options": object{"temperature": temperature, "num_predict": n}}
	if e.reference.NumCtx > 0 {
		setWorkContext(payload["options"].(object), e.reference.Model, e.reference.NumCtx)
	}
	if e.shared {
		keep, err := e.guardCall(e.reference.Model)
		if err != nil {
			return "", err
		}
		payload["keep_alive"] = keep
	}
	d, err := e.call("POST", e.reference.Endpoint, "/api/generate", payload, judgeReferenceTimeout())
	if err != nil {
		return "", err
	}
	models, err := e.call("GET", e.reference.Endpoint, "/api/ps", nil, 5*time.Second)
	if err != nil {
		return "", errJudgeContextUnreadable
	}
	row := judgeListed(models, e.reference.Model)
	window, loaded := judgeWhole(row["context_length"], false)
	generated, ok := judgeWhole(d["eval_count"], d["response"] == "")
	if !ok {
		return "", errJudgeContextUnreadable
	}
	if err := judgeCheckContext(d, window, loaded, e.reference.NumCtx, generated); err != nil {
		return "", err
	}
	if d["done_reason"] == "length" && generated < uint64(n) {
		return "", errJudgeContextFull
	}
	return judgeResponse(d)
}

func judgeOOM(s string) bool {
	s = strings.ToLower(s)
	for _, pattern := range []string{"out of memory", "out-of-memory", "cannot allocate memory", "failed to allocate", "unable to allocate", "requires more system memory", "signal: killed"} {
		if strings.Contains(s, pattern) {
			return true
		}
	}
	return false
}
