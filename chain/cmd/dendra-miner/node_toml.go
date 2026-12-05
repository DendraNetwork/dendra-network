package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// tomlSet is one value node-init writes into a configuration file of the node: key in section ("" is the top of the
// file, before the first section), and value as a TOML literal (tomlString, tomlInt, tomlBool).
type tomlSet struct{ section, key, value string }

var (
	tomlKeyLine     = regexp.MustCompile(`^(\s*)([A-Za-z0-9_.-]+)\s*=\s*(.*?)\s*$`)
	tomlSafeString  = regexp.MustCompile(`^[A-Za-z0-9.:,@/_~\[\]-]*$`)
	tomlSectionLine = regexp.MustCompile(`^\s*(\[\[?)\s*([A-Za-z0-9_.-]+)\s*(\]\]?)\s*(#.*)?$`)
)

// tomlString is s as a TOML basic string. Only the characters of the values node-init writes are taken (addresses,
// peers, hashes, prices, paths): a quote, a backslash or a control character would need an escape, and is refused
// instead of escaped.
func tomlString(s string) (string, error) {
	if !tomlSafeString.MatchString(s) {
		return "", fmt.Errorf("%q holds a character node-init does not write into a TOML string", s)
	}
	return `"` + s + `"`, nil
}

func tomlInt(n uint64) string { return strconv.FormatUint(n, 10) }

func tomlBool(b bool) string { return strconv.FormatBool(b) }

// applyTOML writes sets into content, a configuration file the node's own `init` wrote (CometBFT's config.toml or the
// SDK's app.toml), line by line: the line of each key in its section is replaced, every other line is kept as it is,
// comments included. A key that is absent from its section, or present twice, is a refusal: the template of this
// dendrad is not the one node-init was written for, and appending a key it may not read would be a silent default.
// It answers the new content and one line per value that changed ("[p2p] seeds: old -> new"), none when nothing did.
func applyTOML(name string, content []byte, sets []tomlSet) ([]byte, []string, error) {
	lines := strings.Split(string(content), "\n")
	type place struct{ section, key string }
	where := map[place]int{}
	section := ""
	for i, l := range lines {
		if m := tomlSectionLine.FindStringSubmatch(l); m != nil {
			if (m[1] == "[") != (m[3] == "]") {
				return nil, nil, fmt.Errorf("%s: line %d is not a section header", name, i+1)
			}
			section = m[2]
			if m[1] == "[[" {
				// An array of tables holds keys node-init never writes; a key of the same name there is not the one sought.
				section = "[[" + m[2] + "]]"
			}
			continue
		}
		m := tomlKeyLine.FindStringSubmatch(l)
		if m == nil || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		p := place{section, m[2]}
		if _, twice := where[p]; twice {
			for _, s := range sets {
				if s.section == section && s.key == m[2] {
					return nil, nil, fmt.Errorf("%s: %s is written twice in %s", name, m[2], sectionName(section))
				}
			}
		}
		where[p] = i
	}
	var changed []string
	for _, s := range sets {
		i, ok := where[place{s.section, s.key}]
		if !ok {
			return nil, nil, fmt.Errorf("%s: %s has no %s key: this dendrad writes another template than the one node-init knows", name, sectionName(s.section), s.key)
		}
		m := tomlKeyLine.FindStringSubmatch(lines[i])
		if m[3] == s.value {
			continue
		}
		changed = append(changed, fmt.Sprintf("%s %s: %s -> %s", sectionName(s.section), s.key, m[3], s.value))
		lines[i] = m[1] + s.key + " = " + s.value
	}
	if changed == nil {
		return content, nil, nil
	}
	return []byte(strings.Join(lines, "\n")), changed, nil
}

func sectionName(s string) string {
	if s == "" {
		return "the top of the file"
	}
	if strings.HasPrefix(s, "[[") {
		return s
	}
	return "[" + s + "]"
}
