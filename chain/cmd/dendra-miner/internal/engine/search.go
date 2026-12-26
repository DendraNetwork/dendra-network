package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// A question that the model may search the web for. The model is given one tool, or none, and never runs anything: a call is
// a text that the miner reads (search_loop.go). Every request has the options of the usual ones, so the engine keeps the
// model it loaded. The usual path (answer.go) stays as it is and answers when this one cannot.

const (
	searchTool     = "web_search"
	searchPreamble = 32   // tokens that a model may write before its call; past them it is answering
	searchContext  = 4096 // tokens, when the registry does not say how many the model has
	searchToolRoom = 256  // tokens of the tool and of the template
	searchLeast    = 512  // tokens that an answer needs, unless its limit is lower
)

var (
	errSearchCall = errors.New("the model called a tool in a way that cannot be read")
	errCalled     = errors.New("the model called the tool instead of writing its answer")
	errCut        = errors.New("the context is full: the answer stops before its limit")
)

// callForm is a call for the tool written as a text, as the models know them. An engine that was sent no tool leaves such a
// call in the answer.
var callForm = regexp.MustCompile(`(?i)<[|\x{ff5c}]?/?tool[_\x{2581}]call|<function=|<\|python_tag\|>|\[TOOL_CALLS\]` +
	`|["'](?:name|function|tool)["']\s*:\s*["']web_search["']|\bweb_search\s*\(`)

const callFormSize = 64 // bytes that hold any of them

// SearchCall is what the model asks to look for, as it wrote it.
type SearchCall struct {
	Query string
	Kind  websearch.Kind
	Lang  string
}

// SearchChat is the talk with the model about one question.
type SearchChat struct {
	Limit int // tokens of the answer

	engine   *Engine
	messages []wire.Object
	size     int // bytes of the messages
}

// NewSearchChat begins with the rules and the question. When the whole talk is too long the oldest turns go. It is false when
// the question itself leaves no room for a search: only the limit can be read then.
func (e *Engine) NewSearchChat(rules, prompt string, limit int) (*SearchChat, bool) {
	c := &SearchChat{Limit: OutputLimit(limit), engine: e}
	room := e.searchContext() - 64 - searchToolRoom - websearch.MaxRounds*websearch.MaxCallTokens - min(c.Limit, searchLeast)
	prompt, ok := recentTurns(prompt, 2*room-websearch.MaxMessageBytes-len(rules)) // two bytes a token, as in Engine.reason
	if !ok {
		return c, false
	}
	c.add(wire.Object{"role": "system", "content": rules}, len(rules))
	c.add(wire.Object{"role": "user", "content": prompt}, len(prompt))
	return c, true
}

func (e *Engine) searchContext() int {
	if e.NumCtx > 0 {
		return e.NumCtx
	}
	return searchContext
}

func (c *SearchChat) add(message wire.Object, size int) {
	c.messages, c.size = append(c.messages, message), c.size+size
}

// recentTurns keeps what comes before the first turn, then the turns that fit in room, the last ones. A turn begins with a
// line of the user that follows a line of the assistant. Two lines of the same side in a row mean that a message holds a line
// that begins like a turn: where the last question starts is not certain then, and nothing is cut.
func recentTurns(prompt string, room int) (string, bool) {
	if len(prompt) <= room {
		return prompt, true
	}
	head, cut, at, side := -1, -1, 0, ""
	for line := range strings.SplitAfterSeq(prompt, "\n") {
		if name, _, ok := strings.Cut(line, ": "); ok && (name == "User" || name == "Assistant") {
			switch {
			case name == side:
				return "", false
			case head < 0:
				head = at
			case name == "User" && cut < 0 && head+len(prompt)-at <= room:
				cut = at
			}
			side = name
		}
		at += len(line)
	}
	if cut < 0 {
		return "", false
	}
	return prompt[:head] + prompt[cut:], true
}

type chatChunk struct {
	Model   string
	Error   string
	Message struct {
		Content   string
		ToolCalls []struct {
			Function struct {
				Name      string
				Arguments map[string]any
			}
		} `json:"tool_calls"`
	}
	Done            bool
	DoneReason      string `json:"done_reason"`
	PromptEvalCount uint32 `json:"prompt_eval_count"`
	PromptEvalTime  int64  `json:"prompt_eval_duration"`
	EvalCount       uint32 `json:"eval_count"`
	EvalDuration    int64  `json:"eval_duration"`
}

// stream sends the talk and hands each chunk to take, until it has enough or the engine is done. It returns the last one.
func (c *SearchChat) stream(ctx context.Context, tools []wire.Object, tokens int, take func(chatChunk) (enough bool)) (chatChunk, error) {
	options := baseOptions(tokens, c.engine.NumCtx)
	ApplyTuning(options, c.engine.Model, c.engine.NumCtx)
	ask := wire.Object{"model": c.engine.Model, "messages": c.messages, "stream": true, "think": false, "options": options}
	if tools != nil {
		ask["tools"] = tools
	}
	body, err := json.Marshal(ask)
	if err != nil {
		return chatChunk{}, err
	}
	var resp *http.Response
	if resp, err = openStream(ctx, strings.TrimRight(c.engine.Endpoint, "/")+"/api/chat", body); err != nil {
		return chatChunk{}, err
	}
	defer resp.Body.Close()
	for d := json.NewDecoder(io.LimitReader(resp.Body, wire.MaxHTTPBody)); ; {
		var chunk chatChunk
		if err := d.Decode(&chunk); err != nil {
			return chatChunk{}, err
		}
		if chunk.Error != "" {
			return chatChunk{}, errors.New("inference engine refused")
		}
		if enough := take(chunk); enough || chunk.Done {
			c.engine.noteReading(uint64(chunk.PromptEvalCount), time.Duration(chunk.PromptEvalTime), time.Now())
			return chunk, nil
		}
	}
}

// Call lets the model ask for a search. It is nil when the model begins to answer instead: the engine is then stopped.
func (c *SearchChat) Call(ctx context.Context) (call *SearchCall, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	said := 0
	_, failed := c.stream(ctx, []wire.Object{searchToolForm}, websearch.MaxCallTokens, func(chunk chatChunk) bool {
		if calls := chunk.Message.ToolCalls; len(calls) > 0 {
			call, err = readSearchCall(calls[0].Function.Name, calls[0].Function.Arguments)
			return true
		}
		if chunk.Message.Content != "" {
			said++
		}
		return said > searchPreamble
	})
	if failed != nil {
		return nil, failed
	}
	return call, err
}

func readSearchCall(name string, arguments map[string]any) (*SearchCall, error) {
	query, ok := arguments["query"].(string)
	if name != searchTool || !ok {
		return nil, errSearchCall
	}
	call := &SearchCall{Query: query}
	word, _ := arguments["kind"].(string)
	if kind := websearch.Kind(strings.ToLower(strings.TrimSpace(word))); kind.Valid() {
		call.Kind = kind
	}
	word, _ = arguments["lang"].(string)
	word, _, _ = strings.Cut(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(word)), "_", "-"), "-") // "en-us" is "en"
	if websearch.ValidLang(word) {
		call.Lang = word
	}
	return call, nil
}

// Found adds a search to the talk, with what the model reads of it (websearch.ToolMessage).
func (c *SearchChat) Found(call SearchCall, message string) {
	arguments := wire.Object{"query": call.Query}
	if call.Kind != websearch.KindAny {
		arguments["kind"] = string(call.Kind)
	}
	if call.Lang != "" {
		arguments["lang"] = call.Lang
	}
	c.add(wire.Object{"role": "assistant", "content": "", "tool_calls": []wire.Object{{"function": wire.Object{"name": searchTool, "arguments": arguments}}}},
		len(call.Query)+64)
	c.add(wire.Object{"role": "tool", "tool_name": searchTool, "content": message}, len(message))
}

// Size is how many bytes the model has to read.
func (c *SearchChat) Size() int { return c.size }

// Write lets the model write its answer, without the tool. A model that calls it all the same has written nothing, whatever
// the form of the call and the words around it. The engine is stopped as soon as the answer is lost.
func (c *SearchChat) Write(ctx context.Context, tell Tell) (string, int, int, error) {
	e := c.engine
	tokens := min(c.Limit, e.searchContext()-64-c.size/2)
	if tokens <= 0 {
		return "", 0, 0, ErrNoFinalAnswer
	}
	ctx, stop := context.WithTimeout(ctx, inferenceTimeout())
	defer stop()
	if tell != nil {
		tell(Writing, "")
	}
	words, started := newTeller(tell, true), time.Now()
	var text strings.Builder
	var lost error
	last, err := c.stream(ctx, nil, tokens, func(chunk chatChunk) bool {
		more := chunk.Message.Content
		text.WriteString(more)
		tail := text.String()
		tail = tail[max(0, len(tail)-len(more)-callFormSize):]
		switch {
		case len(chunk.Message.ToolCalls) > 0 || callForm.MatchString(tail):
			lost = errCalled
		case strings.Contains(tail, endThink):
			if answer, err := finalAnswer(text.String()); err == nil && strings.Contains(answer, endThink) {
				lost = errReasoning
			}
		}
		if lost == nil {
			words.write(more)
		}
		return lost != nil
	})
	if err == nil {
		err = lost
	}
	var answer string
	if err == nil {
		answer, err = finalAnswer(text.String())
	}
	if err == nil && last.DoneReason == "length" && int(last.EvalCount) < c.Limit {
		answer, err = "", errCut
	}
	words.end(answer, err)
	if err != nil {
		return "", 0, 0, err
	}
	written, spent := int(last.EvalCount), time.Duration(last.EvalDuration)
	if spent < 0 || spent > 24*time.Hour {
		written, spent = 0, 0
	}
	e.Telemetry.NoteRate(last.Model, uint64(written), spent, time.Now())
	e.Telemetry.Add("generation", time.Since(started), written, spent)
	if spent > 0 {
		note, _ := json.Marshal(wire.Object{"response": text.String(), "eval_duration": spent.Nanoseconds()})
		hwsend.NoteSpeed(hwsend.SpeedFile(os.Getenv), e.Model, note, time.Now())
	}
	read := int(last.PromptEvalCount)
	if read == 0 {
		read = max(1, c.size/4)
	}
	if written == 0 {
		written = max(1, utf8.RuneCountInString(answer)/4)
	}
	return answer, read, written, nil
}

// Speed is how many tokens a second the model writes on this machine, 0 when that was not measured in the last hours. The
// file of the speeds counts words, which are fewer than the tokens.
func (e *Engine) Speed(now time.Time) float64 {
	if rate := e.Telemetry.ResidentRates([]string{e.Model}, now)[e.Model]; rate > 0 {
		return rate
	}
	return hwsend.ReadSpeeds(hwsend.SpeedFile(os.Getenv), now).Values[e.Model]
}

var searchToolForm = wire.Object{"type": "function", "function": wire.Object{
	"name":        searchTool,
	"description": "Searches the web and returns a few short extracts, each with a number.",
	"parameters": wire.Object{"type": "object", "required": []string{"query"}, "properties": wire.Object{
		"query": wire.Object{"type": "string", "description": "A few words to look for, without a name or a detail of the person who asks unless the question needs it."},
		"kind": wire.Object{"type": "string", "enum": []websearch.Kind{websearch.KindFacts, websearch.KindNews, websearch.KindWeather, websearch.KindCode},
			"description": "What is looked for, when it is one of these."},
		"lang": wire.Object{"type": "string", "description": "The language of the query, such as en or fr."},
	}},
}}
