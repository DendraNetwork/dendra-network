package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

type chatMessage struct {
	role       *string
	rawContent json.RawMessage
	isObject   bool
}

// contentText flattens one message's content: a string as it is, a list of segments joined
// with spaces (a segment without text contributes nothing), anything else as empty.
func (m *chatMessage) contentText() string {
	if len(m.rawContent) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(m.rawContent, &s) == nil {
		return s
	}
	var segs []json.RawMessage
	if json.Unmarshal(m.rawContent, &segs) == nil {
		var parts []string
		for _, raw := range segs {
			var seg map[string]any
			if json.Unmarshal(raw, &seg) != nil || seg == nil {
				continue
			}
			t := ""
			if value, present := seg["text"]; present {
				var valid bool
				t, valid = value.(string)
				if !valid {
					panic(http.ErrAbortHandler)
				}
			}
			parts = append(parts, t)
		}
		return strings.Join(parts, " ")
	}
	var value any
	json.Unmarshal(m.rawContent, &value)
	if pythonTruthy(value) {
		panic(http.ErrAbortHandler)
	}
	return ""
}

// capLen is the length the prompt cap counts for this message: the text itself, or the raw
// bytes of a structured content.
func (m *chatMessage) capLen() int {
	if !m.isObject {
		return 0
	}
	if len(m.rawContent) == 0 {
		return 0
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(m.rawContent))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return 0
	}
	if text, ok := value.(string); ok {
		return runeLen(text)
	}
	return pythonReprLen(value)
}

// Count structured segment notation too, since it contributes to the prompt length.
func pythonReprLen(value any) int {
	switch item := value.(type) {
	case nil:
		return 4
	case bool:
		if item {
			return 4
		}
		return 5
	case string:
		quote := '\''
		if strings.Contains(item, "'") && !strings.Contains(item, `"`) {
			quote = '"'
		}
		n := 2
		for _, r := range item {
			switch {
			case r == quote || r == '\\' || r == '\n' || r == '\r' || r == '\t':
				n += 2
			case r == ' ' || unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r):
				n++
			case r <= 255:
				n += 4
			case r <= 65535:
				n += 6
			default:
				n += 10
			}
		}
		return n
	case json.Number:
		text := string(item)
		if text == "-0" {
			return 1
		}
		if strings.ContainsAny(text, ".eE") {
			if number, err := strconv.ParseFloat(text, 64); err == nil {
				text = strconv.FormatFloat(number, 'g', -1, 64)
				if !strings.ContainsAny(text, ".eE") {
					text += ".0"
				}
			}
		}
		return len(text)
	case []any:
		n := 2
		for index, part := range item {
			if index > 0 {
				n += 2
			}
			n += pythonReprLen(part)
		}
		return n
	case map[string]any:
		n := 2
		for key, part := range item {
			n += pythonReprLen(key) + 2 + pythonReprLen(part) + 2
		}
		if len(item) > 0 {
			n -= 2
		}
		return n
	}
	return 0
}

func (g *gateway) authorized(r *http.Request) bool {
	if g.cfg.apiKey == "" {
		return true // no key: local development mode
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")),
		[]byte("Bearer "+g.cfg.apiKey)) == 1
}

// bodyReadTimeout bounds the reading of a request body, once its headers are in.
var bodyReadTimeout = 15 * time.Second // a variable for the benches alone

// guardBody puts a request that carries a body under bodyReadTimeout from its first byte, and has
// any answer sent before that body is read whole close the connection: net/http would otherwise
// discard the unread body before it writes the header, with no deadline (net/http server.go,
// response.WriteHeader: the discard is skipped only when Connection: close is set), and a client
// that never ends its body would get no answer and hold the connection (security review R6).
// bodyRead lifts both once the body is in.
func guardBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

// bodyDone runs when the handler returns: a body not read whole is not read further. net/http
// reads up to 256 KiB of what is left after the handler (net/http transfer.go, body.Close), and
// would wait for it until the deadline.
func bodyDone(w http.ResponseWriter) {
	if w.Header().Get("Connection") == "close" {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
}

// bodyRead is called once a body is read whole: the connection may stay open, and the answer that
// follows, which may stream for long, is under no read deadline.
func bodyRead(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	w.Header().Del("Connection")
}

// clientIP is the socket address, unless the proxy is trusted: behind one trusted hop the
// only X-Forwarded-For entry the client cannot forge is the last one, the one the proxy
// appended. The first entry is whatever the client sent, and trusting it would let anyone
// bypass the per-device quotas.
func (g *gateway) clientIP(r *http.Request) string {
	// With DENDRA_TRUSTED_PROXY the header is read only from that peer: any other peer that
	// reaches the port is counted at its own socket address.
	trusted := g.cfg.trustProxy
	if trusted && g.cfg.trustedProxy != nil {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		peer := net.ParseIP(host)
		trusted = err == nil && peer != nil && g.cfg.trustedProxy.Contains(peer)
	}
	if trusted {
		// Every line of the header, in order: a proxy that adds its own line after the client's
		// appends the last entry too (security review S2a).
		xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		if strings.TrimSpace(xff) != "" {
			parts := strings.Split(xff, ",")
			last := strings.TrimSpace(parts[len(parts)-1])
			if last != "" {
				return last
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// acct keys the per-device quota: the hash of the key plus the IP, so that one greedy client
// cannot exhaust the whole per-device allowance for everyone sharing the key.
func (g *gateway) acct(r *http.Request) string {
	ip := g.quota.privateKey(g.clientIP(r))
	if g.cfg.apiKey != "" {
		sum := sha256.Sum256([]byte(g.cfg.apiKey))
		return "acct:" + hex.EncodeToString(sum[:])[:12] + "|" + ip
	}
	return ip
}

// isJSONBody is true when the media type of a Content-Type value is application/json;
// parameters such as charset are accepted. A missing header is a refusal: a browser sends
// text/plain, form or multipart bodies from any page without a preflight, and only
// application/json forces one.
func isJSONBody(contentType string) bool {
	if contentType == "" {
		return false
	}
	media := strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	return strings.EqualFold(media, "application/json")
}

func (g *gateway) writeJSON(w http.ResponseWriter, code int, obj any) {
	b, err := json.Marshal(obj)
	if err != nil {
		b = []byte(`{"error": "internal"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	if g.cfg.corsOrigin != "" {
		w.Header().Set("Access-Control-Allow-Origin", g.cfg.corsOrigin)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	guardBody(w, r)
	defer bodyDone(w)
	if g.cfg.sealedMode == "disposable" && strings.HasPrefix(p, "/v1/chat/sealed/") {
		g.handleSealedChat(w, r, strings.TrimPrefix(p, "/v1/chat/sealed/"))
		return
	}
	if g.cfg.freeBudget && (p == "/v1/chat/completions" || p == "/chat/completions") &&
		r.Method != "POST" && r.Method != "OPTIONS" {
		w.Header().Set("Allow", "POST, OPTIONS")
		g.freeError(w, 405, "method_not_allowed", "send chat completions with POST")
		return
	}
	if (r.Method == "GET" || r.Method == "POST") && g.handleFree(w, r, p) {
		return
	}
	switch r.Method {
	case "OPTIONS":
		if g.cfg.corsOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", g.cfg.corsOrigin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Dendra-Trial")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		}
		w.WriteHeader(204)
	case "GET":
		g.handleGet(w, r, p)
	case "POST":
		if g.cfg.workloadGate && (p == workloadPath || p == "/internal/workload/identity" || p == "/internal/workload/reconcile" || p == "/internal/workload/ack" || p == "/internal/workload/settle" || p == "/internal/workload/declare") {
			g.workloadRequest(w, r)
			return
		}
		g.handlePost(w, r, p)
	default:
		unsupportedMethod(w, r)
	}
}

func (g *gateway) handleGet(w http.ResponseWriter, r *http.Request, p string) {
	if p == "/" || p == "/health" || p == "/v1" { // public health, no secret in it
		search, models := g.share.serves()
		g.writeJSON(w, 200, map[string]any{"status": "ok", "service": "dendra-gateway", "relay": g.cfg.relay, "web_search": search, "web_search_models": models})
		return
	}
	// The models are public with the free budget: the page reads them before it holds a token,
	// and they carry nothing the chain does not publish.
	isModels := p == "/v1/models" || p == "/models"
	if !g.authorized(r) && !(isModels && g.cfg.freeBudget) {
		g.writeJSON(w, 401, map[string]any{"error": "unauthorized"})
		return
	}
	if isModels {
		// Registry not enforced: the gateway's own alias. Enforced: the work models in force, the
		// only ids the chain takes; a list that cannot be read is a 503, never an invented one.
		models := []modelInfo{{id: modelID}}
		listed := false
		if engine, ok := g.jobs.(modelLister); ok {
			rows, enforced, err := listedModels(engine)
			if err != nil {
				g.writeJSON(w, 503, map[string]any{"error": map[string]any{
					"message": "[Dendra] the models of this chain could not be read (please retry).",
					"type":    "upstream_unavailable",
					"code":    "models_unavailable",
					"param":   nil,
				}})
				return
			}
			if enforced {
				models, listed = rows, true
			}
		}
		entries := make([]modelEntry, 0, len(models))
		searches := g.cfg.freeBudget && g.share != nil
		if jobs, ok := g.jobs.(*networkJobs); searches && ok && jobs.chain.verificationMode() != 1 {
			searches = false // runFreeSearch would refuse each of them
		}
		for _, info := range models {
			id := info.id
			entry := modelEntry{
				ID: id, Object: "model", Created: 0, OwnedBy: "dendra",
				MaxPromptChars: g.cfg.maxPromptChars, MaxMessages: g.cfg.maxMessages,
				MaxOutputTokens: g.cfg.outputLimit(),
			}
			if listed {
				g.priceEntry(&entry, info)
			}
			if searches && g.share.permits(id, info.replaces != "") && g.searchFits(listed, info) {
				entry.WebSearch, entry.WebSearchEngines = g.share.announced(id)
			}
			entries = append(entries, entry)
		}
		g.writeJSON(w, 200, modelsResponse{Object: "list", Data: entries})
		return
	}
	g.writeJSON(w, 404, map[string]any{"error": "not found"})
}

type modelEntry struct {
	ContextTokens   any    `json:"context_tokens"`
	MaxPromptChars  int    `json:"max_prompt_chars"`
	MaxMessages     int    `json:"max_messages"`
	MaxOutputTokens int64  `json:"max_output_tokens"`
	ID              string `json:"id"`
	Object          string `json:"object"`
	Created         int64  `json:"created"`
	OwnedBy         string `json:"owned_by"`

	// What the registry says of the model (pricing.go::modelInfo), when the chain enforces it.
	Name                 string    `json:"name,omitempty"`
	Aliases              *[]string `json:"aliases,omitempty"`
	Kind                 string    `json:"kind,omitempty"`
	ParamCount           int64     `json:"param_count,omitempty"`
	License              string    `json:"license,omitempty"`
	MinJobFeeUdndr       *int64    `json:"min_job_fee_udndr,omitempty"`
	PriceInPerMtokUdndr  *int64    `json:"price_in_per_mtok_udndr,omitempty"`
	PriceOutPerMtokUdndr *int64    `json:"price_out_per_mtok_udndr,omitempty"`
	// With the free budget: whether a free question may run on it, and the escrow of a full one.
	Free                 *bool  `json:"free,omitempty"`
	FreeQuestionMaxUdndr *int64 `json:"free_question_max_udndr,omitempty"`
	// The search a free question on it can ask for now, and the web engines that are open (search_share.go).
	WebSearch        string   `json:"web_search,omitempty"`
	WebSearchEngines []string `json:"web_search_engines,omitempty"`
}

// priceEntry adds the registry's fields to one entry, and, with the free budget, whether a full
// free question on it fits the cap of one question.
func (g *gateway) priceEntry(e *modelEntry, info modelInfo) {
	e.Name = info.name
	if !info.retiredUnread {
		e.Aliases = &info.aliases
	}
	e.Kind, e.ParamCount, e.License = info.kind, info.paramCount, info.license
	if info.priced {
		minFee, in, out := info.minFee, info.priceIn, info.priceOut
		e.MinJobFeeUdndr, e.PriceInPerMtokUdndr, e.PriceOutPerMtokUdndr = &minFee, &in, &out
	}
	if !g.cfg.freeBudget {
		return
	}
	free := false
	if fee, ok := g.freeModelMaxFee(info); ok {
		e.FreeQuestionMaxUdndr = &fee
		free = fee <= g.cfg.freeMaxFee
	}
	e.Free = &free
}

func (g *gateway) freeModelMaxFee(info modelInfo) (int64, bool) {
	return questionFee(max(1, int64(g.cfg.maxPromptChars)/4), g.cfg.outAllow, info)
}

type modelsResponse struct {
	Object string       `json:"object"`
	Data   []modelEntry `json:"data"`
}

type completionResp struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   usage              `json:"usage"`
	// The non-secret verifiability block, added only when the job completed and the
	// exposition is on: a strict client ignores a field it does not know.
	Dendra *dendraMeta `json:"dendra,omitempty"`
}

func (g *gateway) chatError(w http.ResponseWriter, status int, code, message string) {
	if g.cfg.freeBudget {
		g.freeError(w, status, code, message)
		return
	}
	g.writeJSON(w, status, map[string]any{"error": message})
}

type chatReply struct {
	answer  string
	out     outcome
	private *workloadReceipt
	words   *liveReply
	search  *searchAsk
}

func (g *gateway) handlePost(w http.ResponseWriter, r *http.Request, p string) {
	if (g.cfg.workloadGate && p != workloadPath) || (!g.cfg.workloadGate && p != "/v1/chat/completions" && p != "/chat/completions") {
		g.writeJSON(w, 404, map[string]any{"error": "not found"})
		return
	}
	var credential string
	if g.cfg.freeBudget {
		if key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && strings.HasPrefix(key, freeKeyPrefix) {
			if credential, ok = g.checkFreeKey(key); !ok {
				g.freeError(w, 401, "invalid_api_key", "[Free tier] the free API key is invalid or expired.")
				return
			}
		} else {
			id, ok := g.trial.check(trialToken(r))
			if !ok {
				g.freeError(w, 401, "trial_token_required",
					"[Free tier] a valid trial token is required: ask one at /v1/free/challenge, then /v1/free/token.")
				return
			}
			credential = "tok:" + id
		}
	} else if !g.authorized(r) { // Bearer
		g.writeJSON(w, 401, map[string]any{"error": "unauthorized"})
		return
	}
	req := g.readChat(w, r, credential)
	if req == nil {
		return
	}
	limit, clamped, ok := g.chatOptions(w, req)
	if !ok {
		return
	}
	msgs, ok := g.chatMessages(w, r, req["messages"])
	if !ok {
		return
	}
	var streamValue any
	json.Unmarshal(req["stream"], &streamValue)
	stream := pythonTruthy(streamValue)
	if g.cfg.workloadGate && stream {
		g.writeJSON(w, 400, map[string]string{"error": "workload streaming is unavailable"})
		return
	}
	// The model the caller asked for: a registry-enforcing chain judges it, any other chain ignores it.
	// Older modes treat a value that is not a string as an empty model name.
	var model string
	if raw, present := req["model"]; present && json.Unmarshal(raw, &model) != nil {
		if g.cfg.freeBudget {
			g.freeError(w, 400, "model_not_accepted", "model must be a model name or auto")
			return
		}
		model = ""
	}
	var reply chatReply
	if g.cfg.workloadGate {
		if buf, ok := w.(*replyBuffer); ok {
			buf.ran = true
		}
		var receipt workloadReceipt
		reply.answer, reply.out, receipt = g.runWorkload(r, msgs, model, limit)
		reply.private = &receipt
	} else if g.cfg.freeBudget {
		bucket, _ := addressBucket(g.clientIP(r))
		bucket = g.quota.privateKey(bucket)
		if stream {
			reply.words = g.liveReplyFor(w, r, req[liveParam], limit)
			defer reply.words.close()
		}
		reply.search = g.readSearch(req[searchParam], bucket, credential)
		if reply.words != nil {
			reply.words.search = reply.search
		}
		reply.answer, reply.out = reply.search.with(reply.words.with(g)).runFree(msgs, model, bucket, credential, limit)
	} else {
		if _, present := req["max_tokens"]; present {
			copyGateway := *g
			copyConfig := *g.cfg
			copyConfig.outAllow, copyConfig.paidOutAllow = limit, limit
			copyGateway.cfg = &copyConfig
			if jobs, ok := g.jobs.(*networkJobs); ok {
				copyJobs := *jobs
				copyJobs.cfg = &copyConfig
				copyGateway.jobs = &copyJobs
			}
			reply.answer, reply.out = copyGateway.runDendra(msgs, model, g.clientIP(r), g.acct(r))
		} else {
			reply.answer, reply.out = g.run(msgs, model, g.clientIP(r), g.acct(r))
		}
		reply.search = g.readSearch(req[searchParam], "", "")
	}
	if g.chatFailed(w, r, reply) {
		return
	}
	g.writeCompletion(w, req, model, reply, stream, limit, clamped)
}

func (g *gateway) readChat(w http.ResponseWriter, r *http.Request, credential string) map[string]json.RawMessage {
	if !isJSONBody(r.Header.Get("Content-Type")) {
		g.chatError(w, 415, "unsupported_media_type", "unsupported media type: send Content-Type: application/json")
		return nil
	}
	n := r.ContentLength
	if !g.cfg.freeBudget {
		n = 0
		if cl := r.Header.Get("Content-Length"); cl != "" {
			if v, err := strconv.Atoi(cl); err == nil {
				n = int64(v)
			}
		}
	}
	// net/http removes Content-Length on chunked requests and sets ContentLength to -1.
	unknownLength := g.cfg.freeBudget && n == -1
	if (n < 0 && !unknownLength) || n > g.cfg.maxBody {
		g.chatError(w, 413, "payload_too_large", "payload too large")
		return nil
	}
	if n == 0 {
		return map[string]json.RawMessage{}
	}
	body := g.readChatBody(w, r, credential, n)
	if body == nil {
		return nil
	}
	if len(body) == 0 {
		body = []byte("{}")
	}
	var req map[string]json.RawMessage
	if !json.Valid(body) {
		g.chatError(w, 400, "invalid_json", "invalid json")
		return nil
	}
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		g.chatError(w, 400, "invalid_json", "request must be a JSON object")
		return nil
	}
	return req
}

func (g *gateway) readChatBody(w http.ResponseWriter, r *http.Request, credential string, n int64) []byte {
	// A token can span many address buckets.
	var slotKeys []string
	if credential != "" {
		var slotCaps []int
		slotKeys, slotCaps = g.bodyKeys(r)
		slotKeys, slotCaps = append(slotKeys, credential), append(slotCaps, g.cfg.freeMaxInflightIP)
		if !g.bodies.take(slotKeys, slotCaps, 4*g.cfg.freeMaxInflight) {
			g.freeError(w, 503, "free_busy", "[Free tier] too many questions are being sent from here now (please retry).")
			return nil
		}
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
	reader := io.LimitReader(r.Body, n)
	if g.cfg.freeBudget {
		reader = http.MaxBytesReader(w, r.Body, g.cfg.maxBody)
	}
	body, err := io.ReadAll(reader)
	if credential != "" {
		g.bodies.give(slotKeys)
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		g.chatError(w, 413, "payload_too_large", "payload too large")
		return nil
	}
	if err != nil {
		// Cut by the deadline or by the client: the deadline and Connection: close stay
		// (guardBody), so the 400 is sent and the connection closed.
		g.chatError(w, 400, "invalid_json", "invalid json")
		return nil
	}
	bodyRead(w)
	return body
}

func (g *gateway) chatOptions(w http.ResponseWriter, req map[string]json.RawMessage) (limit int64, clamped, ok bool) {
	refused := []string{}
	for _, key := range []string{"response_format", "tool_choice", "tools"} {
		if raw, ok := req[key]; ok && (!g.cfg.freeBudget || !freeNoOp(key, raw, req["tools"])) {
			refused = append(refused, key)
		}
	}
	if len(refused) > 0 {
		message := "unsupported parameters: " + strings.Join(refused, ", ")
		if raw := req[searchParam]; raw != nil && !jsonNull(raw) && slices.Contains(refused, "tools") {
			message += ". " + searchParam + " cannot be used with tools"
		}
		g.chatError(w, 400, "unsupported_parameters", message)
		return 0, false, false
	}
	if raw := req[searchParam]; raw != nil && !jsonNull(raw) && !g.cfg.workloadGate {
		if _, ok := searchOptions(raw); !ok {
			g.chatError(w, 400, "invalid_web_search_options", searchParam+" must be an object. {} asks for a web search")
			return 0, false, false
		}
	}
	limit = g.cfg.outputLimit()
	limitParam := "max_tokens"
	if g.cfg.freeBudget {
		for _, name := range []string{"max_tokens", "max_completion_tokens"} {
			if jsonNull(req[name]) {
				delete(req, name)
			}
		}
		if req["max_tokens"] == nil && req["max_completion_tokens"] != nil {
			limitParam = "max_completion_tokens"
			req["max_tokens"] = req[limitParam]
			delete(req, limitParam)
		}
	}
	if raw, present := req["max_tokens"]; present {
		// Keep JSON integer syntax distinct from bool, decimal and exponent forms.
		if !reDigits.Match(raw) || string(raw) == "0" {
			g.chatError(w, 400, "invalid_output_limit", limitParam+" must be a positive integer")
			return 0, false, false
		}
		requested, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || requested > limit {
			clamped = true
		} else {
			limit = requested
		}
	}
	return limit, clamped, true
}

func (g *gateway) chatMessages(w http.ResponseWriter, r *http.Request, raw json.RawMessage) ([]chatMessage, bool) {
	msgs, msgsOK := parseMessages(raw)
	if g.cfg.freeBudget && (!msgsOK || len(msgs) == 0) {
		g.chatError(w, 400, "invalid_messages", "messages must be a non-empty array of message objects")
		return nil, false
	}
	if !msgsOK || len(msgs) > g.cfg.maxMessages {
		g.chatError(w, 400, "invalid_messages", "too many messages")
		return nil, false
	}
	total, hasText := 0, false
	for _, m := range msgs {
		if g.cfg.freeBudget && !validFreeMessage(m) {
			g.chatError(w, 400, "invalid_messages", "each message must be an object and its content may contain only text")
			return nil, false
		}
		total += m.capLen()
		hasText = hasText || strings.TrimSpace(m.contentText()) != ""
	}
	if g.cfg.freeBudget && !hasText {
		g.chatError(w, 400, "invalid_messages", "at least one message must have text")
		return nil, false
	}
	if total > g.cfg.maxPromptChars { // a giant prompt means an inflated escrow
		g.chatError(w, 413, "prompt_too_long", "prompt too long")
		return nil, false
	}
	for _, m := range msgs {
		if !m.isObject {
			panic(http.ErrAbortHandler)
		}
	}
	if g.filter != nil { // the illegal-content floor, before any escrow, on the cleartext
		flat := messagesToPrompt(msgs)
		v := g.filter.screen(flat)
		if v.blocked {
			g.filter.logRefusal(g.acct(r), v, flat) // the hash of the text, never the text
			if g.cfg.freeBudget {
				g.freeError(w, 403, "illegal_content", "content refused")
			} else {
				g.writeJSON(w, 403, map[string]any{"error": "content refused", "code": "illegal_content"})
			}
			return nil, false
		}
	}
	return msgs, true
}

func (g *gateway) chatFailed(w http.ResponseWriter, r *http.Request, reply chatReply) bool {
	answer, out := reply.answer, reply.out
	private, words, search := reply.private, reply.words, reply.search
	withheld := out.refused
	if withheld {
		g.logf("job %s: the content check of the miner kept the answer", out.res.JID)
	} else if g.filter != nil && out.fail == nil && (out.res == nil || !out.res.screened) {
		if ov := g.filter.screenOutput(answer); ov.blocked {
			g.filter.logRefusal(g.acct(r), ov, answer)
			withheld = true
		}
	}
	if withheld {
		meta := map[string]any{"error": "content refused", "code": "illegal_content", "dendra": g.outputRefusalMeta(out.res)}
		if g.cfg.freeBudget {
			meta["error"] = freeErrorDetails(403, "illegal_content", "content refused")
			delete(meta, "code")
		}
		if private != nil {
			meta["workload"] = private
		}
		if words.isBegun() {
			words.fail(meta, true, answer)
			return true
		}
		g.writeJSON(w, 403, meta)
		return true
	}
	// Decide the status before starting a stream.
	if out.fail != nil {
		typ := "upstream_unavailable"
		switch out.fail.http {
		case 429:
			typ = "insufficient_quota"
		case 400:
			typ = "invalid_request_error"
		}
		if private != nil {
			g.writeJSON(w, out.fail.http, map[string]any{"workload": private, "error": map[string]string{"code": out.fail.code, "message": answer}})
			return true
		}
		failure := map[string]any{"error": map[string]any{
			"message": answer,
			"type":    typ,
			"code":    out.fail.code,
			"param":   nil,
		}}
		if search != nil && search.unreadable {
			failure["dendra"] = map[string]any{"search": search.meta(g, "")}
		}
		if words.isBegun() {
			words.fail(failure, false, "")
			return true
		}
		g.writeJSON(w, out.fail.http, failure)
		return true
	}

	return false
}

func (g *gateway) writeCompletion(w http.ResponseWriter, req map[string]json.RawMessage, model string, reply chatReply, stream bool, limit int64, clamped bool) {
	answer, result := reply.answer, reply.out.res
	private, words, search := reply.private, reply.words, reply.search
	cid := "chatcmpl-" + randHex(12)
	created := time.Now().Unix()
	var inTok, outTok int64
	if result != nil {
		inTok, outTok = result.InTok, result.OutTok
	}
	served := modelID
	if private != nil {
		served = private.Model
	} else if result != nil && result.ServedModel != "" {
		served = result.ServedModel
	}
	if words.isBegun() {
		delete(req, liveParam) // not an ignored one
	}
	if search != nil { // what it asks is told in dendra.search, and only its options are ignored
		names, _ := searchOptions(req[searchParam])
		delete(req, searchParam)
		for _, name := range names {
			req[searchParam+"."+name] = nil
		}
	}
	dmeta := g.contractMeta(req, result, stream, limit, clamped, served)
	if model != "" && model != served && served != modelID {
		dmeta.RequestedModel = model
	}
	dmeta.Search = search.meta(g, answer)
	dmeta.Proof = g.proofMeta(result, answer)
	if private == nil && !search.offered() && websearch.IsEnvelope([]byte(answer)) {
		dmeta.Notice = strings.TrimSpace(unaskedNotice + " " + dmeta.Notice)
	}
	finish := "stop"
	if result != nil && result.Truncated {
		finish = "length"
	}
	tokens := usage{PromptTokens: inTok, CompletionTokens: outTok, TotalTokens: inTok + outTok}
	if words.isBegun() {
		words.finish(answer, finish, tokens, dmeta)
		return
	}
	if stream {
		g.streamAnswer(w, cid, created, served, answer, inTok, outTok, dmeta)
		return
	}
	resp := completionResp{
		ID: cid, Object: "chat.completion", Created: created, Model: served,
		Choices: []completionChoice{{
			Index: 0, FinishReason: finish,
			Message: choiceMessage{Role: "assistant", Content: answer},
		}},
		Usage: tokens, Dendra: dmeta,
	}

	if private != nil {
		g.writeJSON(w, 200, struct {
			completionResp
			Workload *workloadReceipt `json:"workload"`
		}{resp, private})
		return
	}
	g.writeJSON(w, 200, resp)

}

func jsonNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func freeNoOp(name string, raw, tools json.RawMessage) bool {
	if jsonNull(raw) {
		return true
	}
	switch name {
	case "tools":
		var list []json.RawMessage
		return json.Unmarshal(raw, &list) == nil && len(list) == 0
	case "tool_choice":
		var choice string
		return (tools == nil || freeNoOp("tools", tools, nil)) &&
			json.Unmarshal(raw, &choice) == nil && (choice == "none" || choice == "auto")
	case "response_format":
		var format map[string]json.RawMessage
		var kind string
		return json.Unmarshal(raw, &format) == nil && len(format) == 1 &&
			json.Unmarshal(format["type"], &kind) == nil && kind == "text"
	}
	return false
}

func validFreeMessage(m chatMessage) bool {
	if !m.isObject {
		return false
	}
	if len(m.rawContent) == 0 {
		return true
	}
	var text string
	if json.Unmarshal(m.rawContent, &text) == nil {
		return true
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(m.rawContent, &parts) != nil {
		return false
	}
	for _, part := range parts {
		var kind string
		var text *string
		if json.Unmarshal(part["type"], &kind) != nil || kind != "text" ||
			json.Unmarshal(part["text"], &text) != nil || text == nil {
			return false
		}
	}
	return true
}

// parseMessages decodes the raw messages field. Absent is empty; a present null or a value
// that is no list is a refusal (ok=false), the same 400 the prototype answers; a member that
// is no object carries nothing at all.
func parseMessages(raw json.RawMessage) ([]chatMessage, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, false
	}
	out := make([]chatMessage, 0, len(list))
	for _, item := range list {
		var m chatMessage
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) == nil && obj != nil {
			m.isObject = true
			if r, has := obj["role"]; has {
				var s string
				if json.Unmarshal(r, &s) == nil {
					m.role = &s
				}
			}
			m.rawContent = obj["content"]
		}
		out = append(out, m)
	}
	return out, true
}

type choiceMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type completionChoice struct {
	Index        int           `json:"index"`
	FinishReason string        `json:"finish_reason"`
	Message      choiceMessage `json:"message"`
}

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

type verifyInfo struct {
	ProofEndpoint string `json:"proof_endpoint"`
	Query         string `json:"query"`
}

// dendraMeta is the verifiability block. Job id, committee, beacon and fees are already on chain,
// and the session keys never appear. proof is for the one who asked and nobody else: it holds the
// salt of the commit and, with a search, all that the miner sealed. So the block is never logged nor
// kept on disk whole (workload_delivery.go keeps the replies of paid jobs, which have no proof).
// audit_state is the
// documented constant: the sampled audit lands after settlement; follow it on the Proof feed
// with the job id. settled is null while the payment is still to come (settle_queue.go) or unknown.
type dendraMeta struct {
	RequestedModel   string         `json:"requested_model,omitempty"`
	ContractOnly     bool           `json:"-"`
	Truncated        bool           `json:"truncated"`
	IgnoredParams    []string       `json:"ignored_params"`
	MaxTokensClamped bool           `json:"max_tokens_clamped"`
	ServedAs         map[string]any `json:"served_as"`
	Notice           string         `json:"notice,omitempty"`
	JobID            string         `json:"job_id"`
	MinerID          *string        `json:"miner_id"`
	Committee        []string       `json:"committee"`
	Beacon           string         `json:"beacon"`
	Settled          *bool          `json:"settled"`
	AuditState       string         `json:"audit_state"`
	CostUdndr        *int64         `json:"cost_udndr"`
	EscrowUdndr      *int64         `json:"escrow_udndr"`
	GasUdndr         *int64         `json:"gas_udndr,omitempty"`
	Verify           verifyInfo     `json:"verify"`
	Live             *liveVerdict   `json:"live,omitempty"`   // when words were shown before the answer (live.go)
	Search           *searchMeta    `json:"search,omitempty"` // when the reader asked for a web search (search_answer.go)
	Proof            *proofMeta     `json:"proof,omitempty"`  // what the reader compares the answer with (proof.go)
}

// dendraMeta extracts the block from a completed job, nil when the job did not complete
// (there is no job id to verify) or when the block is switched off.
func (g *gateway) dendraMeta(r *jobResult) *dendraMeta {
	if (!g.cfg.exposeMeta && !g.cfg.workloadGate) || r == nil || r.JID == "" {
		return nil
	}
	comm := r.Committee
	if comm == nil {
		comm = []string{}
	}
	var minerID *string
	if len(comm) == 1 { // k=1 optimistic: the primary; otherwise see committee
		minerID = &comm[0]
	}
	// Whether the chain accepted the settlement, read from the settlement's own answer. Three
	// states, never two: an answer that does not say is nil, neither true nor false.
	var settled *bool
	if r.Settle != nil && !r.Settle.Unknown {
		s := r.Settle.Settled
		settled = &s
	}
	return &dendraMeta{
		JobID:       r.JID,
		MinerID:     minerID,
		Committee:   comm,
		Beacon:      r.Beacon,
		Settled:     settled,
		AuditState:  "pending",
		CostUdndr:   r.FeeActual,
		EscrowUdndr: r.FeeEscrow,
		GasUdndr:    r.GasUdndr,
		Verify: verifyInfo{
			ProofEndpoint: g.cfg.proofURL,
			Query:         fmt.Sprintf("dendrad query jobs get-job %s", r.JID),
		},
	}
}

type chunkDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

type sseChoice struct {
	Index        int        `json:"index"`
	Delta        chunkDelta `json:"delta"`
	FinishReason *string    `json:"finish_reason"`
}

type sseChunk struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Created int64       `json:"created"`
	Model   string      `json:"model"`
	Choices []sseChoice `json:"choices"`
}

type sseTail struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Created int64       `json:"created"`
	Model   string      `json:"model"`
	Choices []any       `json:"choices"`
	Usage   usage       `json:"usage"`
	Dendra  *dendraMeta `json:"dendra"`
}

// streamAnswer replays Unicode slices without altering whitespace.
func (g *gateway) streamAnswer(w http.ResponseWriter, cid string, created int64, served, answer string, inTok, outTok int64, dmeta *dendraMeta) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if g.cfg.corsOrigin != "" {
		w.Header().Set("Access-Control-Allow-Origin", g.cfg.corsOrigin)
	}
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	write := func(obj any) {
		b, err := json.Marshal(obj)
		if err != nil {
			return
		}
		_, _ = w.Write(append(append([]byte("data: "), b...), '\n', '\n'))
		if flusher != nil {
			flusher.Flush()
		}
	}
	send := func(delta chunkDelta, finish *string) {
		write(sseChunk{
			ID: cid, Object: "chat.completion.chunk", Created: created, Model: served,
			Choices: []sseChoice{{Index: 0, Delta: delta, FinishReason: finish}},
		})
	}
	stop := "stop"
	send(chunkDelta{Role: "assistant"}, nil)
	runes := []rune(answer)
	for start := 0; start < len(runes); start += 64 {
		end := start + 64
		if end > len(runes) {
			end = len(runes)
		}
		send(chunkDelta{Content: string(runes[start:end])}, nil)
	}
	if dmeta != nil && dmeta.Truncated {
		stop = "length"
	}
	send(chunkDelta{}, &stop)
	if dmeta != nil {
		write(sseTail{
			ID: cid, Object: "chat.completion.chunk", Created: created, Model: served,
			Choices: []any{},
			Usage:   usage{PromptTokens: inTok, CompletionTokens: outTok, TotalTokens: inTok + outTok},
			Dendra:  dmeta,
		})
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

func pythonTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) != 0
	case map[string]any:
		return len(x) != 0
	}
	return true
}

func (g *gateway) contractMeta(req map[string]json.RawMessage, result *jobResult, stream bool, limit int64, clamped bool, served string) *dendraMeta {
	meta := g.dendraMeta(result)
	if meta == nil {
		meta = &dendraMeta{ContractOnly: true}
	}
	ignored := []string{}
	for key := range req {
		if key == "model" && (g.cfg.workloadGate || g.cfg.freeBudget || served != modelID) {
			continue
		}
		if key != "messages" && key != "stream" && key != "max_tokens" {
			ignored = append(ignored, key)
		}
	}
	sort.Strings(ignored)
	truncated := result != nil && result.Truncated
	mode := "none"
	if stream {
		mode = "replayed"
	}
	meta.Truncated, meta.IgnoredParams, meta.MaxTokensClamped = truncated, ignored, clamped
	meta.ServedAs = map[string]any{"output_ceiling": limit, "truncated": truncated, "ignored_params": ignored, "stream": mode}
	if truncated {
		meta.Notice = "Output length limit reported by the client; answer returned unchanged."
	}
	return meta
}

func (m dendraMeta) MarshalJSON() ([]byte, error) {
	type plain dendraMeta
	if !m.ContractOnly {
		return json.Marshal(plain(m))
	}
	doc := map[string]any{"truncated": m.Truncated, "ignored_params": m.IgnoredParams,
		"max_tokens_clamped": m.MaxTokensClamped, "served_as": m.ServedAs}
	if m.RequestedModel != "" {
		doc["requested_model"] = m.RequestedModel
	}
	if m.Notice != "" {
		doc["notice"] = m.Notice
	}
	if m.Live != nil {
		doc["live"] = m.Live
	}
	if m.Search != nil {
		doc["search"] = m.Search
	}
	if m.Proof != nil {
		doc["proof"] = m.Proof
	}
	return json.Marshal(doc)
}

func (g *gateway) outputRefusalMeta(result *jobResult) map[string]any {
	var settled *bool
	if result != nil && result.Settle != nil && !result.Settle.Unknown {
		value := result.Settle.Settled
		settled = &value
	}
	payer, quota := "gateway_account", "not_applicable"
	if g.cfg.freeTier {
		payer, quota = "subsidy", "charged"
	}
	return map[string]any{"payment": map[string]any{"settled": settled, "refund_issued": false, "payer": payer},
		"quota": quota, "notice": "Output withheld after accounting. The gateway issues no refund. " +
			"Settlement true confirms acceptance; false records an unpaid job at its latest read; " +
			"null leaves payment unconfirmed. Free-tier usage stays charged."}
}
