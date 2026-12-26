package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Tool calls written as plain text. The miner's engine is given one prompt and no list of tools, so the gateway writes
// the tools in the prompt and reads the call back from the answer.
//
// What this protects: text the model repeats or translates cannot become a call, because a call carries a marker drawn
// for the request, and the arguments pass the schema the client declared. What it does not: the miner reads the marker, so a
// hostile miner can write any call to a declared tool. The answer to the client has to say where the call comes from.

const (
	maxTools      = 8
	maxToolBytes  = 2000
	callArgsLimit = 2048
	markerLength  = 6
)

type tool struct {
	name, description string
	params            *argSchema
	// The schema as the model sees it, written from what was read, so that both are the same.
	schemaText string
}

type callStatus int

const (
	callNone callStatus = iota
	callMade
	callRefused
)

// callReading is what an answer holds: no call, a call, or a call that must not run, with the reason. A reason names only
// what the client declared, never what the miner wrote.
type callReading struct {
	status          callStatus
	name, arguments string
	// The text written before the call.
	before string
	reason string
}

func newMarker() string { return strings.ToLower(rand.Text()[:markerLength]) }

// parseCall reads the last line of an answer, and only that line: everything above it is the text before the call.
func parseCall(answer string, tools []tool, marker string) callReading {
	if len(marker) != markerLength {
		return callReading{}
	}
	text := strings.TrimRightFunc(answer, unicode.IsSpace)
	start := strings.LastIndexByte(text, '\n') + 1
	line, marked := strings.CutPrefix(text[start:], "CALL-"+marker+" ")
	if !marked {
		return callReading{}
	}
	refuse := func(reason string) callReading { return callReading{status: callRefused, reason: reason} }
	name, raw, _ := strings.Cut(line, " ")
	i := slices.IndexFunc(tools, func(t tool) bool { return t.name == name })
	if i < 0 && name == anyTool {
		return refuse(repeatsExample)
	}
	if i < 0 {
		return refuse("the tool is not declared")
	}
	if len(raw) >= callArgsLimit {
		return refuse(fmt.Sprintf("the arguments take %d bytes and must stay under %d", len(raw), callArgsLimit))
	}
	if !utf8.ValidString(raw) {
		return refuse("the arguments are not UTF-8 text")
	}
	args, err := readJSON(raw)
	if errors.Is(err, errKeyTwice) {
		return refuse("an argument is written twice")
	}
	if err != nil {
		return refuse("the arguments must be one JSON object")
	}
	if reason := tools[i].params.check(args, ""); reason != "" {
		return refuse(reason)
	}
	// For every tool, not only the one the prompt shows: a model writes the others after its likeness.
	if example, err := readJSON(tools[i].params.example()); err == nil && tools[i].params.takesWords() && reflect.DeepEqual(args, example) {
		return refuse(repeatsExample)
	}
	// Written again from what was checked: the client's own reader cannot find anything else in it.
	return callReading{status: callMade, name: name, arguments: writeJSON(args), before: strings.TrimSpace(text[:start])}
}

// parseTools reads the "tools" field of a request. A tool the gateway cannot check in full is refused here, before any job.
func parseTools(raw json.RawMessage) ([]tool, error) {
	v, err := readJSON(string(raw))
	if err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	list, ok := v.([]any)
	if !ok {
		return nil, errors.New("tools must be a list")
	}
	if len(list) > maxTools {
		return nil, fmt.Errorf("%d tools, at most %d are accepted", len(list), maxTools)
	}
	if n := len(writeJSON(v)); n > maxToolBytes {
		return nil, fmt.Errorf("the tools take %d bytes, at most %d are accepted", n, maxToolBytes)
	}
	var tools []tool
	for i, item := range list {
		t, err := readTool(item)
		if err != nil {
			return nil, fmt.Errorf("tool %d: %w", i+1, err)
		}
		if slices.ContainsFunc(tools, func(other tool) bool { return other.name == t.name }) {
			return nil, fmt.Errorf("tool %s is declared twice", t.name)
		}
		tools = append(tools, t)
	}
	return tools, nil
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func readTool(v any) (tool, error) {
	outer, _ := v.(map[string]any)
	fn, ok := outer["function"].(map[string]any)
	if outer["type"] != "function" || !ok {
		return tool{}, errors.New(`only {"type":"function","function":{...}} is accepted`)
	}
	name, _ := fn["name"].(string)
	if !toolName.MatchString(name) {
		return tool{}, errors.New("the name must be 1 to 64 letters, digits, _ or -")
	}
	description, ok := fn["description"].(string)
	if !ok && fn["description"] != nil {
		return tool{}, fmt.Errorf("%s: the description must be text", name)
	}
	params := fn["parameters"]
	if params == nil {
		params = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	schema, err := readSchema(params, "arguments")
	if err != nil {
		return tool{}, fmt.Errorf("%s: %w", name, err)
	}
	if schema.kind != "object" {
		return tool{}, fmt.Errorf("%s: the arguments must be of type object", name)
	}
	return tool{name: name, description: description, params: schema, schemaText: writeJSON(params)}, nil
}

// argSchema is the part of JSON Schema that the gateway can check.
type argSchema struct {
	kind     string
	props    map[string]*argSchema
	required []string
	enum     []any
	// closed: an argument outside props is refused.
	closed bool
}

var schemaKinds = map[string]string{"object": "an object", "string": "a string", "number": "a number",
	"integer": "an integer", "boolean": "a boolean", "array": "an array"}

// Keywords that describe and restrict nothing. Any other unknown keyword is refused: it may be a restriction, and a
// call would then pass a check that was never made.
var schemaNotes = []string{"title", "description", "default", "examples", "deprecated", "$comment", "$schema"}

func readSchema(v any, path string) (*argSchema, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the schema of %s must be an object", path)
	}
	s := &argSchema{}
	for _, key := range slices.Sorted(maps.Keys(m)) {
		switch value := m[key]; key {
		case "type":
			s.kind, _ = value.(string)
		case "properties":
			props, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("properties of %s must be an object", path)
			}
			s.props = map[string]*argSchema{}
			for _, name := range slices.Sorted(maps.Keys(props)) {
				inner, err := readSchema(props[name], path+"."+name)
				if err != nil {
					return nil, err
				}
				s.props[name] = inner
			}
		case "required":
			list, ok := value.([]any)
			if !ok {
				return nil, fmt.Errorf("required of %s must be a list of names", path)
			}
			for _, item := range list {
				name, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("required of %s must be a list of names", path)
				}
				s.required = append(s.required, name)
			}
		case "enum":
			s.enum, _ = value.([]any)
			if len(s.enum) == 0 {
				return nil, fmt.Errorf("enum of %s must be a list that is not empty", path)
			}
		case "additionalProperties":
			if _, ok := value.(bool); !ok {
				return nil, fmt.Errorf("additionalProperties of %s must be true or false", path)
			}
		default:
			if !slices.Contains(schemaNotes, key) {
				return nil, fmt.Errorf("%s uses %q, which the gateway cannot check", path, key)
			}
		}
	}
	if schemaKinds[s.kind] == "" {
		return nil, fmt.Errorf("the type of %s must be one of object, string, number, integer, boolean, array", path)
	}
	// JSON Schema lets any other argument through when additionalProperties is absent. A schema that lists its
	// arguments did not ask for others, and an unknown one can only come from the miner: it takes an explicit true.
	additional, said := m["additionalProperties"].(bool)
	s.closed = said && !additional || !said && s.props != nil
	for _, name := range s.required {
		if s.closed && s.props[name] == nil {
			return nil, fmt.Errorf("required of %s names %q, which properties does not declare", path, name)
		}
	}
	return s, nil
}

var integerForm = regexp.MustCompile(`^-?[0-9]+$`)

// check returns why a value does not fit the schema, or "". path names the argument, "" for all of them.
func (s *argSchema) check(v any, path string) string {
	subject := "the arguments"
	if path != "" {
		subject = fmt.Sprintf("%q", path)
	}
	fits := false
	switch value := v.(type) {
	case map[string]any:
		fits = s.kind == "object"
	case []any:
		fits = s.kind == "array"
	case string:
		fits = s.kind == "string"
	case bool:
		fits = s.kind == "boolean"
	case json.Number:
		// By its writing: many readers turn 1.0 into a fraction.
		fits = s.kind == "number" || s.kind == "integer" && integerForm.MatchString(value.String())
	}
	if !fits {
		return subject + " must be " + schemaKinds[s.kind]
	}
	if s.enum != nil && !slices.ContainsFunc(s.enum, func(e any) bool { return reflect.DeepEqual(e, v) }) {
		return subject + " must be one of the declared values"
	}
	object, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	inner := func(name string) string { return strings.TrimPrefix(path+"."+name, ".") }
	for _, name := range s.required {
		if _, ok := object[name]; !ok {
			return fmt.Sprintf("%q is missing", inner(name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if prop := s.props[name]; prop != nil {
			if reason := prop.check(object[name], inner(name)); reason != "" {
				return reason
			}
		} else if s.closed {
			return "an argument in " + subject + " is not declared"
		}
	}
	return ""
}

const (
	// exampleWords stands for a text in the example, and tells it from a real call.
	exampleWords = "your words"
	// anyTool is the name shown when no declared tool takes free words. No tool can bear it: see toolName.
	anyTool        = "<name-of-the-tool>"
	repeatsExample = "the answer repeats the example of the prompt"
)

// shownCall is the call the prompt shows. A model asked about its tools can end its answer with it, so it must not read as a
// real one: it names a tool that takes words, with exampleWords in them, or else no tool at all. The example of a tool that
// takes no words, such as ping {}, could not be told from a call that was meant.
func shownCall(tools []tool) (name, arguments string) {
	for _, t := range tools {
		if t.params.takesWords() {
			return t.name, t.params.example()
		}
	}
	return anyTool, `{"name of the argument": "` + exampleWords + `"}`
}

// toolPrompt writes the tools for the model. The first three lines are the measured form: a change of wording needs a new measure.
func toolPrompt(tools []tool, marker string) string {
	if len(tools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("You can use these tools. To use one, write one line and nothing else:\n")
	name, arguments := shownCall(tools)
	b.WriteString("CALL-" + marker + " " + name + " " + arguments + "\n")
	b.WriteString("Use it only when the question needs recent or exact facts. Otherwise answer now.")
	for _, t := range tools {
		b.WriteString("\n- " + t.name + ": " + websearch.OneLine(t.description+" "+t.schemaText))
	}
	return b.String()
}

// example is a value the schema accepts, as the model is shown it: the required arguments, or all of them when none is.
func (s *argSchema) example() string {
	if len(s.enum) > 0 {
		return websearch.OneLine(writeJSON(s.enum[0]))
	}
	switch s.kind {
	case "object":
		var parts []string
		for _, name := range s.exampleNames() {
			value := `"` + exampleWords + `"`
			if s.props[name] != nil {
				value = s.props[name].example()
			}
			parts = append(parts, websearch.OneLine(writeJSON(name))+": "+value)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case "array":
		return "[]"
	case "number", "integer":
		return "1"
	case "boolean":
		return "true"
	}
	return `"` + exampleWords + `"`
}

func (s *argSchema) exampleNames() []string {
	if len(s.required) > 0 {
		return s.required
	}
	return slices.Sorted(maps.Keys(s.props))
}

// takesWords tells whether example puts exampleWords somewhere.
func (s *argSchema) takesWords() bool {
	if len(s.enum) > 0 {
		return false
	}
	return s.kind == "string" || s.kind == "object" &&
		slices.ContainsFunc(s.exampleNames(), func(name string) bool { return s.props[name] == nil || s.props[name].takesWords() })
}

// toolResultText quotes what a tool returned. The first line starts with "User: ", the only prefix with "Assistant: "
// that the judge takes out of a question (dendra-miner/judge_hardening.go::judgeGatewayQuestion). job.go::messagesToPrompt adds
// that prefix itself, so this text goes in the prompt as it is, not through a user message.
func toolResultText(name, content string) string {
	if !toolName.MatchString(name) {
		name = "tool"
	}
	quoted := strings.ReplaceAll(strings.TrimRight(websearch.CleanText(content), " \n"), "\n", "\n| ")
	return "User: Result of " + name + ":\n| " + quoted
}

var errKeyTwice = errors.New("a key is written twice")

// readJSON reads exactly one JSON value. A key written twice is refused, because two readers may keep a different one.
func readJSON(raw string) (any, error) {
	if !json.Valid([]byte(raw)) {
		return nil, errors.New("not one JSON value")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	v, err := readJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("not one JSON value")
	}
	return v, nil
}

func readJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		object := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, _ := key.(string)
			if _, seen := object[name]; seen {
				return nil, errKeyTwice
			}
			if object[name], err = readJSONValue(dec); err != nil {
				return nil, err
			}
		}
		_, err = dec.Token()
		return object, err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			item, err := readJSONValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		_, err = dec.Token()
		return list, err
	}
	return tok, nil
}

// writeJSON writes a value read by readJSON on one line, with its keys in order and <, > and & as they are.
func writeJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "null"
	}
	return strings.TrimSuffix(b.String(), "\n")
}
