// Package netinfo reads the network-info file, which the project publishes and every kit reads: KEY=VALUE lines, a small
// character set, nothing interpreted. The miner's kit and the gateway read it with this one parser. It fetches nothing.
package netinfo

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// infoValue is the character set of a value (miner.py::_NETWORK_INFO_VALUE, deploy/join.sh::_load_config_url).
var infoValue = regexp.MustCompile(`^[A-Za-z0-9:/._@,-]+$`)

// splitLines is Python's str.splitlines: every line boundary Python knows, not only "\n".
func splitLines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			return true
		}
		return false
	})
}

func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

// Parse returns the values of the named keys. A line that is not KEY=VALUE, another key, or a value outside the character
// set is dropped, and a later line wins.
func Parse(text string, keys ...string) map[string]string {
	out := map[string]string{}
	for _, line := range splitLines(text) {
		line = pyStrip(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		k, v = pyStrip(k), pyStrip(v)
		if v != "" && slices.Contains(keys, k) && infoValue.MatchString(v) {
			out[k] = v
		}
	}
	return out
}

// WebSearchKey is the line that opens the web engines for the miners: "brave:20,bing:20:12", or "none".
const WebSearchKey = "WEB_SEARCH"

// Engine is one web engine that the network file opens: how many requests a day one machine may send it, and the lowest kit
// that may, 0 for any.
type Engine struct {
	Name   string
	Figure uint64
	Kit    uint64
}

// Engines reads the value of WebSearchKey. An entry that cannot be read, a name outside known and a figure of zero close
// that engine and leave the others as they are. The first entry of a name counts.
func Engines(value string, known []string) []Engine {
	var out []Engine
	for entry := range strings.SplitSeq(value, ",") {
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || len(parts) > 3 || !slices.Contains(known, parts[0]) ||
			slices.ContainsFunc(out, func(e Engine) bool { return e.Name == parts[0] }) {
			continue
		}
		e := Engine{Name: parts[0]}
		var err error
		if e.Figure, err = strconv.ParseUint(parts[1], 10, 32); err != nil || e.Figure == 0 {
			continue
		}
		if len(parts) == 3 {
			if e.Kit, err = strconv.ParseUint(parts[2], 10, 32); err != nil {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}
