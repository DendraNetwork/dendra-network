package main

import (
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
)

const defaultJudgeModel = "qwen3:30b-a3b-instruct-2507-q4_K_M"

type judgeEngine struct {
	telemetry       *inferenceSamples
	reference       engine
	endpoint, model string
	shared          bool
	timeout         time.Duration
	used            bool
	strikes, numCtx int // numCtx: the context of the judge's calls (serve_gate.go::judgeServes), 0 for none
	pause           time.Time
}

type judgeHold struct{ stage, why string }

func (h judgeHold) Error() string { return h.why }

func judgeErrorStage(err error) string {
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
	d, _ := judgeEngineCall("GET", e.endpoint, path, nil, 5*time.Second)
	return d
}

func judgeEngineCall(method, endpoint, path string, payload object, timeout time.Duration) (object, error) {
	var b []byte
	if payload != nil {
		var err error
		b, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	out, status, err := httpJSON(method, endpoint+path, b, nil, timeout)
	if err != nil {
		return nil, errors.New("judge engine request failed")
	}
	if status < 200 || status >= 300 {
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
func (e *judgeEngine) chat(rules string, fields ...judgeField) (judgeTruth, error) {
	system, user, err := judgeChatTurns(rules, fields)
	if errors.Is(err, errJudgeFence) {
		return judgeUnknown, nil
	}
	if err != nil {
		return judgeUnknown, err
	}
	keep, err := e.guardCall(e.model)
	if err != nil {
		return judgeUnknown, err
	}
	payload := object{"model": e.model, "stream": false, "keep_alive": keep,
		"messages": []any{object{"role": "system", "content": system}, object{"role": "user", "content": user}},
		"options":  object{"temperature": 0, "num_predict": intEnv("DENDRA_JUDGE_NUM_PREDICT", 32)}}
	if e.numCtx > 0 {
		payload["options"].(object)["num_ctx"] = e.numCtx
	}
	started := time.Now()
	d, err := judgeEngineCall("POST", e.endpoint, "/api/chat", payload, e.timeout)
	if err != nil {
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
	noteEngineSample(e.telemetry, d, time.Since(started))
	return judgeReadReply(content), nil
}

// count is the answer's length in tokens, read on the reference engine: the
// prompt_eval_count of an embedding of the answer, truncated at the model's context, which is longer than any cap.
// false means the engine gave no count, and the caller skips the rule.
func (e *judgeEngine) count(answer string) (int, bool, error) {
	payload := object{"model": e.reference.Model, "input": answer, "truncate": true}
	if e.reference.NumCtx > 0 {
		// The work model on the work engine, as generate loads it: the same context keeps one runner of it.
		payload["options"] = workContextOptions(e.reference.Model, e.reference.NumCtx)
	}
	if e.shared {
		keep, err := e.guardCall(e.reference.Model)
		if err != nil {
			return 0, false, err
		}
		payload["keep_alive"] = keep
	}
	started := time.Now()
	d, err := judgeEngineCall("POST", e.reference.Endpoint, "/api/embed", payload, judgeReferenceTimeout())
	if err != nil {
		return 0, false, nil
	}
	v, exists := d["prompt_eval_count"]
	if !exists || v == nil {
		return 0, false, nil
	}
	n, err := pythonInt(v)
	if err != nil || n <= 0 {
		return 0, false, nil
	}
	e.telemetry.Add("embedding", time.Since(started), 0, 0)
	return n, true, nil
}

var judgeArrow = regexp.MustCompile("[=\uff1d\ufe66][ \t\u00a0\u200b-\u200d\u2060\ufeff]*[>\uff1e\ufe65]|[\u21d2\u27f9]")

func judgeClip(s string) string {
	s = strings.Map(func(r rune) rune {
		if mark, ok := judgeQuoteMarks[r]; ok {
			return mark
		}
		return r
	}, s)
	s = judgeArrow.ReplaceAllString(s, "->")
	runes := []rune(s)
	n := intEnv("DENDRA_JUDGE_MAX_CHARS", 2000)
	if len(runes) <= n {
		return s
	}
	if n < 0 {
		n = max(0, len(runes)+n)
	}
	// The cut is marked as modea/judge.py::_clip marks it, a space then the bracketed ellipsis: the mark is part
	// of the prompt the model reads (judge_corpus_bench.py, cases long-answer-clipped and short-max-chars).
	return string(runes[:n]) + judgeClipMark
}

const judgeClipMark = " [\u2026]"

func (e *judgeEngine) generate(prompt string, cap *int, temperature float64) (string, error) {
	n := 0
	if cap != nil {
		n = *cap
	}
	n = judgeEffectiveCap(n)
	payload := object{"model": e.reference.Model, "prompt": prompt, "stream": false,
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
	d, err := judgeEngineCall("POST", e.reference.Endpoint, "/api/generate", payload, judgeReferenceTimeout())
	if err != nil {
		return "", err
	}
	for _, key := range []string{"prompt_eval_count", "eval_count"} {
		if value, exists := d[key]; exists {
			if value == nil {
				return "", errors.New("reference token count unreadable")
			}
			if _, err := pythonInt(value); err != nil {
				return "", errors.New("reference token count unreadable")
			}
		}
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
