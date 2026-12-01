// Package judgeseat is the judge's seat that the miner daemon keeps: the judge declaration on chain kept in
// step with the judge role and the drain, a declared judge the chain no longer draws sent back once its judge
// can answer, the memory guard of the judge model, and the wait for that model before the judge starts.
//
// It is the port of miner.py::JudgeSeat, judge_action, read_judge_declaration, read_judge_limits,
// judge_exclusion, judge_return_action, judge_answer_ready, memwatch_for with modea/memwatch.py::Watcher and
// MemWatch, main's _drain_check and _judge_turn, and of the wait for the judge model in
// docker/entrypoint-services.sh (G73 step 5). The judge worker itself is the main package's judge_*.go.
//
// Two named channels leave this package (G73 section 1.1): Memory, the memory decision the judge reads
// (judge_memory.go::judgeDaemonMemory), and Drain, the drain signal of the key directory. Judge is what the
// judge task says of itself (the model it resolved), which the seat reads where the Python daemon read a
// judge_worker.py process in /proc.
package judgeseat

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Runner runs one CLI call and keeps its exit code apart (miner.py::run_rc).
type Runner func(args ...string) presence.Answer

func firstLine(text string, limit int) string {
	for _, ln := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(ln); s != "" {
			r := []rune(s)
			if len(r) > limit {
				r = r[:limit]
			}
			return string(r)
		}
	}
	return ""
}

// failed is miner.py::_failed.
func failed(what string, a presence.Answer) string {
	why := firstLine(a.Err, 200)
	if why == "" {
		why = firstLine(a.Out, 200)
	}
	if why == "" {
		code := "None"
		if a.Ran {
			code = strconv.Itoa(a.Code)
		}
		why = "exit " + code
	}
	return fmt.Sprintf("`%s` failed (%s)", what, why)
}

// jsonObject is miner.py::_json_object: the JSON object the text holds as a whole, or nil.
func jsonObject(text string) wire.Object {
	d, err := wire.Parse([]byte(strings.TrimSpace(text)))
	if err != nil {
		return nil
	}
	return d
}

// uintOf is miner.py::_uint: a non-negative integer from a JSON value (a 64-bit integer prints as a
// string), or false. A boolean is not one.
func uintOf(v any) (uint64, bool) {
	if _, isBool := v.(bool); isBool {
		return 0, false
	}
	return wire.UintValue(v)
}

// pyInt is Python's int() on the JSON values the reference reads: a whole JSON number, a float truncated, a
// string of an optionally signed integer, a boolean as 0 or 1; anything else is not read.
func pyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if n, err := strconv.ParseInt(string(x), 10, 64); err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil || f != f || f >= 1<<63 || f < -(1<<63) {
			return 0, false
		}
		return int64(f), true
	case string:
		n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(x), "+"), 10, 64)
		if err != nil || strings.HasPrefix(strings.TrimSpace(x), "+-") {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// falsy is Python's truth test on a decoded JSON value.
func falsy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 0
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// pyRepr is Python's repr() of a decoded JSON value, for the reasons the reference prints.
func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return pyStr(x)
	case json.Number:
		return string(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyStr(k) + ": " + pyRepr(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

// pyStr is Python's repr() of a string: single quotes unless the text holds one and no double quote.
func pyStr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteByte(q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// pyG is Python's format(f, "g").
func pyG(f float64) string { return strconv.FormatFloat(f, 'g', 6, 64) }
