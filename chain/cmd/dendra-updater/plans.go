package main

// plansOfTree is deploy/shared/upgrade-plans.sh::plans_of_tree, rule for rule (kit_update.sh sources it): the plan
// names a tree's binary can apply, read from chain/app/upgrades.go (chain/app/upgrades.go when the tree has no
// chain), the variable upgradePlans: string literals or constants of that file (const X = "name", alone or in a
// const block). Any other item, a name outside planNameRE, or no such variable, is unreadable: a halt is never
// matched against a guessed list. The equivalence bench feeds both readers the same files, byte for byte.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type plansRead struct {
	Plans string // space-separated
	State string // read | none | unreadable
	Why   string
}

var (
	constOpenRE  = regexp.MustCompile(`^const[ \t]*[(][ \t]*$`)
	constCloseRE = regexp.MustCompile(`^[ \t]*[)]`)
	constLineRE  = regexp.MustCompile(`^const[ \t]+`)
	constDeclRE  = regexp.MustCompile(`^[ \t]*[A-Za-z_][A-Za-z0-9_]*[ \t]*(string[ \t]*)?=[ \t]*"[^"]*"[ \t]*$`)
	varOpenRE    = regexp.MustCompile(`^var[ \t]+upgradePlans[ \t]*=[ \t]*\[\][ \t]*string[ \t]*[{]`)
	varEmptyRE   = regexp.MustCompile(`^var[ \t]+upgradePlans[ \t]+\[\][ \t]*string[ \t]*$`)
	identRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	quotedRE     = regexp.MustCompile(`^"[^"]*"$`)
)

func trimBlank(s string) string { return strings.Trim(s, " \t") }

func plansOfTree(tree string) plansRead {
	f := filepath.Join(tree, "chain", "app", "upgrades.go")
	if _, err := os.Stat(filepath.Join(tree, "chain")); err != nil {
		f = filepath.Join(tree, "chain", "app", "upgrades.go")
	}
	pr := plansRead{State: "unreadable"}
	b, err := os.ReadFile(f)
	if err != nil {
		pr.Why = "app/upgrades.go is not readable in the supplied tree"
		return pr
	}
	return readPlans(string(b))
}

func readPlans(source string) plansRead {
	pr := plansRead{State: "unreadable"}
	out := plansAwk(strings.ReplaceAll(source, "\r", ""))
	for _, l := range out {
		if strings.Contains(l, "ERR ") {
			why := ""
			for _, m := range out {
				if strings.HasPrefix(m, "ERR ") {
					why = m[4:]
					break
				}
			}
			pr.Why = "app/upgrades.go: " + why
			return pr
		}
	}
	var plans []string
	for _, l := range out {
		if l == "" {
			continue
		}
		p := strings.TrimPrefix(l, "PLAN ")
		if !planNameRE.MatchString(p) {
			pr.Why = "a name in upgradePlans is outside the alphabet this kit reads (letters, digits and . _ -): " + p
			return pr
		}
		plans = append(plans, p)
	}
	if len(plans) > 0 {
		pr.State, pr.Plans = "read", strings.Join(plans, " ")
	} else {
		pr.State, pr.Why = "none", "upgradePlans of the staged tree is empty"
	}
	return pr
}

// plansAwk is the awk program of plans_of_tree: its output lines, "PLAN <name>" or "ERR <why>".
func plansAwk(text string) []string {
	lines := strings.Split(text, "\n")
	if strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	cst := map[string]string{}
	inconst, invar, found, done := false, false, false, false
	body := ""
	for _, raw := range lines {
		l := raw
		if i := strings.Index(l, "//"); i >= 0 {
			l = l[:i]
		}
		if inconst && constCloseRE.MatchString(l) {
			inconst = false
		}
		if constOpenRE.MatchString(l) {
			inconst = true
			continue
		}
		c := ""
		if loc := constLineRE.FindStringIndex(l); loc != nil {
			c = l[loc[1]:]
		} else if inconst {
			c = l
		}
		if constDeclRE.MatchString(c) {
			name := trimBlank(c)
			if i := strings.IndexFunc(name, func(r rune) bool {
				return !(r == '_' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z')
			}); i >= 0 {
				name = name[:i]
			}
			val := c[strings.Index(c, `"`)+1:]
			val = strings.TrimRight(val, " \t")
			val = strings.TrimSuffix(val, `"`)
			cst[name] = val
		}
		if invar {
			body += " " + l
			if strings.Contains(l, "}") {
				invar, done = false, true
			}
			continue
		}
		if varOpenRE.MatchString(l) {
			found = true
			body = l[strings.Index(l, "{")+1:]
			if strings.Contains(body, "}") {
				done = true
			} else {
				invar = true
			}
			continue
		}
		if varEmptyRE.MatchString(l) {
			found, done, body = true, true, ""
			continue
		}
	}
	if !found || !done {
		return []string{"ERR it declares no var upgradePlans = []string{...}"}
	}
	if i := strings.Index(body, "}"); i >= 0 {
		body = body[:i]
	}
	var out []string
	if body == "" {
		return out
	}
	for _, it := range strings.Split(body, ",") {
		x := trimBlank(it)
		if x == "" {
			continue
		}
		if quotedRE.MatchString(x) {
			out = append(out, "PLAN "+x[1:len(x)-1])
			continue
		}
		if v, ok := cst[x]; ok && identRE.MatchString(x) {
			out = append(out, "PLAN "+v)
			continue
		}
		out = append(out, "ERR an item of upgradePlans is neither a string literal nor a constant of the file: "+x)
		return out
	}
	return out
}
