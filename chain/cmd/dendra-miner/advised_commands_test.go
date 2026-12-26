package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"gopkg.in/yaml.v3"
)

// The miner's binary lives in a container, so a message that advises `dendra-miner status` gives a command the machine
// does not have (H80). These tests hold the messages of the kit to commands that run as they are printed:
//   - no source writes such a command by hand: internal/hostcmd writes it for the place the message is read from, and
//     install.sh has the same rule in shell (host_line, miner_line);
//   - every command so written, found in the sources, runs in a fabricated kit whose docker only knows the containers,
//     the programs, the verbs and the options that exist. One layout after the other: one card, a shared node, the
//     second card, Windows, and settings an older kit wrote.

// minerCommand matches this binary with a verb it answers, an option, or a verb that is only known when it runs.
func minerCommand(t *testing.T) string {
	var known []string
	for _, v := range knownVerbs(t) {
		if regexp.MustCompile(`^[a-z][a-z0-9-]+$`).MatchString(v) {
			known = append(known, v)
		}
	}
	return `dendra-miner (?:--[a-z]|%[a-z]|(?:` + strings.Join(known, "|") + `)\b)`
}

// advisedLiteral matches a command of the kit written by hand.
func advisedLiteral(t *testing.T) *regexp.Regexp {
	return regexp.MustCompile(minerCommand(t) + `|dendrad (?:tx|query|keys|init|start)\b|` +
		`docker (?:compose|exec|logs|start|stop|restart|ps|cp|rm|inspect|volume|system|run) |bash deploy/|(?:install|kit_update|network-boot|control)\.sh`)
}

// synopsis is the line of a usage text that names the program and its verb, not a line to copy.
var synopsis = regexp.MustCompile(`(?m)^(?:usage: | +)dendra-miner [a-z-]+`)

// notAdvice are the literals that name a command without asking anyone to type it here, by file and by their whole
// text: a sentence added to one of them is read again. A line that no source uses any more fails, so the list only
// shrinks.
var notAdvice = []struct{ file, text, why string }{
	{"chain.go", "dendrad tx jobs prove-availability", "names the transaction whose answer is reported"},
	{"chain.go", "dendrad tx jobs prove-availability ", "names the transaction whose answer is reported"},
	{"node_init.go", "dendrad init: %w", "says which program failed"},
	{"node_init.go", "node-init: dendrad start:", "says which program failed"},
	{"run_verb.go", "%s refused: user: dendra-miner %s does not run as root (uid 0); run it as the image's user 65532\n", "names the process that was started as root"},
	{"wallet_cli.go", "  dendrad keys add wallet --recover", "typed on a trusted computer, never on the miner"},
	{"internal/identity/autostake.go", ", not this machine's key: only that key adds stake. On the computer that holds it, run `dendrad tx jobs add-stake ", "signed by the creator's key, on the computer that holds it"},
	{"internal/identity/payout.go", "[daemon] %s: the wallet setting names %s, but the record is the creator %s's: only that key changes the payout (dendrad tx jobs update-miner %s %s %s 0 --payout-address %s --from <that key>).", "signed by the creator's key, on the computer that holds it"},
	{"internal/identity/registry.go", "    dendrad tx jobs update-miner %s %s %s 0 --from <that key>", "signed by the creator's key, whose name the kit cannot know"},
	{"internal/identity/keystate.go", "dendrad keys show %s exited %d: %s", "says what a reading of the keyring answered"},
	{"internal/identity/keystate.go", "dendrad keys list exited %d: %s", "says what a reading of the keyring answered"},
	{"internal/identity/keystate.go", "dendrad keys list did not answer a JSON list", "says what a reading of the keyring answered"},
	{"internal/judgeseat/declaration.go", "the help of `dendrad query jobs %s` could not be read", "says what a reading of the chain answered"},
	{"internal/judgeseat/declaration.go", "dendrad query jobs ", "says what a reading of the chain answered"},
	{"internal/judgeseat/declaration.go", "the answer of `dendrad query jobs %s` is not a JSON object", "says what a reading of the chain answered"},
	{"internal/judgeseat/declaration.go", "dendrad query jobs params", "says what a reading of the chain answered"},
	{"internal/judgeseat/declaration.go", "the answer of `dendrad query jobs params` is not its response", "says what a reading of the chain answered"},
	{"internal/presence/epoch.go", "dendrad query upgrade applied", "says what a reading of the chain answered"},
	{"internal/presence/epoch.go", "the answer of `dendrad query upgrade applied` is not its response", "says what a reading of the chain answered"},
	{"internal/presence/epoch.go", "dendrad query upgrade module-versions jobs", "says what a reading of the chain answered"},
	{"internal/presence/epoch.go", "the answer of `dendrad query upgrade module-versions jobs` is not its response", "says what a reading of the chain answered"},
	{"internal/presence/epoch.go", "the answer of `dendrad query upgrade module-versions jobs` names no jobs module", "says what a reading of the chain answered"},
	{"internal/selftest/selftest.go", "docker compose -p dendra-miner-mainnet ", "slot 0's project, for a miner the kit did not tell its own"},
	{"internal/minerapp/roles.go", "control.sh", "the script the miner app runs itself"},
	{"internal/minerapp/earnings.go", "/install.sh", "joined to the kit's folder"},
}

// writers are the functions of hostcmd that write a command, with how to call each on fabricated arguments.
var writers = map[string]func(w hostcmd.Where, a []string) string{
	"Miner":          func(w hostcmd.Where, a []string) string { return w.Miner(a[0]) },
	"Dendrad":        func(w hostcmd.Where, a []string) string { return w.Dendrad(a[0]) },
	"Stopped":        func(w hostcmd.Where, a []string) string { return w.Stopped(a[0]) },
	"StoppedDendrad": func(w hostcmd.Where, a []string) string { return w.StoppedDendrad(a[0]) },
	"Signed":         func(w hostcmd.Where, a []string) string { return w.Signed(a[0]) },
	"Move":           func(w hostcmd.Where, a []string) string { return w.Move(a[0], a[1]) },
	"Docker":         func(w hostcmd.Where, a []string) string { return w.Docker(a[0]) },
	"Compose":        func(w hostcmd.Where, a []string) string { return w.Compose(a[0]) },
	"Service":        func(w hostcmd.Where, a []string) string { return w.Service(a[0], a[1], a[2]) },
	"Logs":           func(w hostcmd.Where, a []string) string { return w.Service("logs", a[0], "") },
	"Update":         func(w hostcmd.Where, a []string) string { return w.Update(a[0]) },
	"Search":         func(w hostcmd.Where, a []string) string { return w.Search(a[0]) },
	"Reinstall":      func(w hostcmd.Where, a []string) string { return w.Reinstall(a[0]) },
	"Option":         func(w hostcmd.Where, a []string) string { return w.Option(a[0], a[1]) },
	"Install":        func(w hostcmd.Where, a []string) string { return w.Install(a[0]) },
	"InstallHelp":    func(w hostcmd.Where, _ []string) string { return w.Install("--help") },
	"Feed":           func(w hostcmd.Where, a []string) string { return w.Feed(a[0], a[1]) },
	"CopyOut":        func(w hostcmd.Where, a []string) string { return w.CopyOut("/data/keys/"+a[0], a[1]) },
}

type advisedCall struct {
	at, writer string
	args       []string
}

// minerSources parses the miner's own files, the tests aside.
func minerSources(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	set, files := token.NewFileSet(), map[string]*ast.File{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return err
		}
		files[filepath.ToSlash(path)], err = parser.ParseFile(set, path, nil, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return set, files
}

func literal(n ast.Node) (string, bool) {
	if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
		v, err := strconv.Unquote(l.Value)
		return v, err == nil
	}
	return "", false
}

// readArgument gives the values an argument can take: its literals, the literals its variables receive in the same
// function, and a stand-in for what is only known when the miner runs.
func readArgument(e ast.Expr, body ast.Node) []string {
	if v, ok := literal(e); ok {
		return []string{v}
	}
	switch x := e.(type) {
	case *ast.BinaryExpr:
		var out []string
		for _, l := range readArgument(x.X, body) {
			for _, r := range readArgument(x.Y, body) {
				out = append(out, l+r)
			}
		}
		return out
	case *ast.SelectorExpr:
		if x.Sel.Name == "Container" {
			return []string{theContainer}
		}
	case *ast.CallExpr:
		if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "KeysVolume" {
			return []string{theKeysVolume}
		}
	case *ast.Ident:
		if x.Name == "network" {
			return []string{"mainnet"}
		}
		var out []string
		ast.Inspect(body, func(n ast.Node) bool {
			if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
				for k := range a.Lhs {
					if id, ok := a.Lhs[k].(*ast.Ident); ok && id.Name == x.Name {
						if v, ok := literal(a.Rhs[k]); ok && v != "" {
							out = append(out, v)
						}
					}
				}
			}
			return true
		})
		if len(out) > 0 {
			return out
		}
	}
	return []string{onlyKnownThen}
}

// onlyKnownThen stands for a value that is only known when the miner runs: an amount, or the name of a file.
const onlyKnownThen = "1000000"

const theContainer, theKeysVolume = "(the slot's container)", "(the slot's keys volume)"

// advisedCalls finds every command the sources ask hostcmd for.
func advisedCalls(t *testing.T) []advisedCall {
	t.Helper()
	set, files := minerSources(t)
	var calls []advisedCall
	for path, file := range files {
		if strings.HasPrefix(path, "internal/hostcmd/") {
			continue
		}
		for _, decl := range file.Decls {
			places := map[string]bool{"hostcmd": true}
			ast.Inspect(decl, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok {
					for k, r := range a.Rhs {
						if isPlace(r) && k < len(a.Lhs) {
							places[a.Lhs[k].(*ast.Ident).Name] = true
						}
					}
				}
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				s, ok := c.Fun.(*ast.SelectorExpr)
				if !ok || writers[s.Sel.Name] == nil {
					return true
				}
				if id, ok := s.X.(*ast.Ident); (!ok || !places[id.Name]) && !isPlace(s.X) {
					return true
				}
				all := [][]string{nil}
				for _, a := range c.Args {
					var next [][]string
					for _, before := range all {
						for _, v := range readArgument(a, decl) {
							next = append(next, append(append([]string(nil), before...), v))
						}
					}
					all = next
				}
				for _, args := range all {
					calls = append(calls, advisedCall{set.Position(c.Pos()).String(), s.Sel.Name, args})
				}
				return true
			})
		}
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].at < calls[j].at })
	return calls
}

// isPlace says whether an expression is a hostcmd.Where: Here(), the miner app's commands(slot), or one built by hand.
func isPlace(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.CompositeLit:
		s, ok := x.Type.(*ast.SelectorExpr)
		return ok && s.Sel.Name == "Where"
	case *ast.CallExpr:
		s, ok := x.Fun.(*ast.SelectorExpr)
		return ok && (s.Sel.Name == "Here" || s.Sel.Name == "commands")
	}
	return false
}

// TestNoCommandIsWrittenByHand refuses a command of the kit in a message of the miner or of its app that hostcmd did
// not write.
func TestNoCommandIsWrittenByHand(t *testing.T) {
	set, files := minerSources(t)
	used := make([]bool, len(notAdvice))
	advised := advisedLiteral(t)
	check := func(path, at, value string) {
		read := value
		if strings.HasPrefix(value, "usage: dendra-miner ") {
			read = synopsis.ReplaceAllString(value, "")
		}
		found := advised.FindAllString(read, -1)
		if len(found) == 0 {
			return
		}
		for k, e := range notAdvice {
			if e.file == path && value == e.text {
				used[k] = true
				return
			}
		}
		t.Errorf("%s: %q is written by hand, so it does not run where the message is read: use internal/hostcmd, or say in notAdvice why nobody types this:\n%s", at, found[0], strconv.Quote(value))
	}
	for path, file := range files {
		if strings.HasPrefix(path, "internal/hostcmd/") {
			continue
		}
		names := map[ast.Node]bool{} // the name of a set of options is no sentence
		ast.Inspect(file, func(n ast.Node) bool {
			if c, ok := n.(*ast.CompositeLit); ok && len(c.Elts) > 0 {
				if _, words := c.Type.(*ast.ArrayType); words {
					if v, _ := literal(c.Elts[0]); v == "docker" {
						t.Errorf("%s: a docker command is written word by word, so no slot and no distribution is in it: use internal/hostcmd", set.Position(n.Pos()))
					}
				}
			}
			if c, ok := n.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "NewFlagSet" || writers[s.Sel.Name] != nil) {
					for _, a := range c.Args {
						names[a] = true
					}
				}
			}
			if v, ok := literal(n); ok && !names[n] && v != "dendra-miner selftest" { // the tool's name in its report
				check(path, set.Position(n.Pos()).String(), v)
			}
			return true
		})
	}
	page := "internal/minerapp/ui/index.html"
	raw, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	for k, line := range strings.Split(string(raw), "\n") {
		check(page, fmt.Sprintf("%s:%d", page, k+1), line)
	}
	for k, ok := range used {
		if !ok {
			t.Errorf("%s no longer holds %q: remove this line of notAdvice", notAdvice[k].file, notAdvice[k].text)
		}
	}
}

// layout is one way the kit is installed.
type layout struct {
	name    string
	suffix  string   // the compose project's, for a second card
	files   []string // the compose files install.sh gives this slot
	windows bool
	older   bool // settings written by a kit that did not record its own folder
}

var layouts = []layout{
	{name: "one card", files: []string{"docker-compose.yml", "docker-compose.gpu.yml"}},
	{name: "one card and a node", files: []string{"docker-compose.yml", "docker-compose.card.yml", "docker-compose.node.yml"}},
	{name: "first of several cards", files: []string{"docker-compose.yml", "docker-compose.card.yml", "docker-compose.node.yml", "docker-compose.node-share.yml"}},
	{name: "second card on a shared node", suffix: "-g2", files: []string{"docker-compose.yml", "docker-compose.card.yml", "docker-compose.node-link.yml"}},
	{name: "judge on the processor", files: []string{"docker-compose.yml", "docker-compose.cpu.yml"}},
	{name: "Windows", windows: true, files: []string{"docker-compose.yml", "docker-compose.gpu.yml", "docker-compose.node.yml"}},
	{name: "second card on Windows", windows: true, suffix: "-g2", files: []string{"docker-compose.yml", "docker-compose.card.yml", "docker-compose.node-link.yml"}},
	{name: "settings of an older kit", older: true, files: []string{"docker-compose.yml", "docker-compose.gpu.yml"}},
}

type kitOnDisk struct {
	layout
	project, clone, kit, install, settings string
	env                                    map[string]string // the miner's, as compose gives it
	dotenv                                 map[string]string
	services                               []string
	path, cwd                              string
}

func (k kitOnDisk) where() hostcmd.Where {
	return hostcmd.From(func(key string) string { return k.env[key] })
}

var composeVariable = regexp.MustCompile(`\$\{([A-Z0-9_]+)(?:(:?[-?])([^}]*))?\}`)

// composeEnvironment reads the environment the delivered compose files give a service, and where its network is.
func composeEnvironment(t *testing.T, root string, l layout, dotenv map[string]string, reader string) (env map[string]string, services []string, network string) {
	t.Helper()
	fill := func(v string) string {
		return composeVariable.ReplaceAllStringFunc(v, func(m string) string {
			p := composeVariable.FindStringSubmatch(m)
			if set := dotenv[p[1]]; set != "" || p[2] == "" {
				return set
			}
			return p[3]
		})
	}
	env = map[string]string{}
	project := "dendra-miner-mainnet" + l.suffix
	network = project + "_default"
	seen := map[string]bool{}
	for _, name := range l.files {
		raw, err := os.ReadFile(filepath.Join(root, "deploy/mainnet-miner", name))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				Environment map[string]string `yaml:"environment"`
				NetworkMode string            `yaml:"network_mode"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for service := range doc.Services {
			if !seen[service] {
				seen[service] = true
				services = append(services, service)
			}
		}
		for key, v := range doc.Services[reader].Environment {
			env[key] = fill(v)
		}
		if holder, ok := strings.CutPrefix(doc.Services[reader].NetworkMode, "service:"); ok {
			network = "container:" + project + "-" + holder + "-1"
		}
	}
	return env, services, network
}

// between cuts the text of a delivered file from one mark to another, both of which must be there once.
func between(t *testing.T, text, from, to string) string {
	t.Helper()
	a := strings.Index(text, from)
	if a < 0 || strings.Count(text, from) != 1 {
		t.Fatalf("%q is not once in the file", from)
	}
	b := strings.Index(text[a:], to)
	if b < 0 {
		t.Fatalf("%q does not follow %q", to, from)
	}
	return text[a : a+b+len(to)]
}

func delivered(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(composeRepoRoot(t), "deploy/mainnet-miner", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// kitFor fabricates a machine: the clone, the installed folders, docker and, on Windows, wsl.exe. The stand-in scripts
// of the kit read their options with the delivered lines.
func kitFor(t *testing.T, l layout) kitOnDisk {
	t.Helper()
	home := t.TempDir()
	root := composeRepoRoot(t)
	k := kitOnDisk{layout: l, project: "dendra-miner-mainnet" + l.suffix, clone: filepath.Join(home, "dendra-network-mainnet"),
		install: filepath.Join(home, "dendra-miner"), cwd: "/"}
	k.kit = filepath.Join(k.clone, "deploy/mainnet-miner")
	slot := filepath.Join(k.install, "dendra")
	if l.suffix != "" {
		slot = filepath.Join(slot, "gpu", strings.TrimPrefix(l.suffix, "-g"))
	}
	k.settings = filepath.Join(slot, "dendra-miner.conf")
	write := func(path, text string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	dotenv := map[string]string{"DENDRA_NETWORK": "mainnet", "DENDRA_SLOT_SUFFIX": l.suffix, "DENDRA_MINER_CONF": k.settings,
		"DENDRA_MINER_GO_IMAGE": "ghcr.io/dendranetwork/miner-go@sha256:" + strings.Repeat("a", 64)}
	if !l.older {
		dotenv["DENDRA_KIT_DIR"] = k.kit
		if l.windows {
			dotenv["DENDRA_WSL_DISTRO"] = "Ubuntu-24.04"
		}
	} else {
		k.cwd = k.clone // the guide has the reader type the kit's own commands from the clone
	}
	// Every setting this place is read from is one the installer writes.
	installer := delivered(t, "install.sh")
	var lines strings.Builder
	for key, v := range dotenv {
		if !strings.Contains(installer, key+"=%s") {
			t.Fatalf("install.sh does not write %s in the settings", key)
		}
		fmt.Fprintf(&lines, "%s=%s\n", key, v)
	}
	write(filepath.Join(slot, ".env"), lines.String(), 0o600)
	recorded := "DENDRA_INSTALL_ARGS=--network mainnet --wallet dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq --stake-max 5000000 --dir " + k.install + "\n"
	write(filepath.Join(k.install, "dendra/.env"), lines.String()+recorded, 0o600)
	write(filepath.Join(k.install, "dendra/app/kit-clone"), k.clone+"\n", 0o600)
	env, services, network := composeEnvironment(t, root, l, dotenv, "miner")
	k.env, k.services, k.dotenv = env, services, dotenv

	options := between(t, installer, "GPUS=\"\"; NETWORK=\"\"", "\ndone\n")
	stub := "#!/usr/bin/env bash\nset -u\nusage(){ :; }\nrefuse(){ echo \"$*\" >&2; exit 2; }\n"
	write(filepath.Join(k.kit, "install.sh"), stub+options+"[ \"$NETWORK\" = mainnet ] || refuse 'no network'\n", 0o644)
	options = between(t, delivered(t, "kit_update.sh"), "  while [ $# -gt 0 ]; do case \"$1\" in\n    --check-cards)", "\n  esac; done\n")
	write(filepath.Join(k.kit, "kit_update.sh"), stub+"DIR=$HOME/dendra-miner; NET=mainnet\n"+options+"[ -f \"$DIR/dendra/.env\" ] || refuse \"$DIR holds no miner\"\n", 0o644)
	control := delivered(t, "network-boot.sh")
	start := `  recover_networks mainnet "$1" "" "${2:-}" "${3:-}"`
	if strings.Count(control, start) != 1 {
		t.Fatal("network-boot.sh does not start its work where expected")
	}
	write(filepath.Join(k.kit, "network-boot.sh"), strings.Replace(control, start, "  true", 1), 0o644)
	options = between(t, delivered(t, "control.sh"), "root=\"${HOME:?}/dendra-miner\"\n", "\n  *) usage ;;\nesac\n")
	write(filepath.Join(k.kit, "control.sh"), "set -eu\nusage(){ echo \"$*\" >&2; exit 2; }\n"+options+"case $action in watch|search) ;; *) exit 2 ;; esac\n[ -d \"$root/dendra\" ]\n", 0o644)

	linux := filepath.Join(home, "linux")
	write(filepath.Join(home, "verbs"), strings.Join(knownVerbs(t), "\n")+"\n", 0o644)
	var containers strings.Builder
	for _, s := range services {
		fmt.Fprintf(&containers, "%s-%s-1\n", k.project, s)
	}
	fmt.Fprintln(&containers, "dendra-miner-mainnet-node-1") // the node another slot or another kit runs here
	write(filepath.Join(home, "containers"), containers.String(), 0o644)
	write(filepath.Join(home, "facts"), fmt.Sprintf("network=%s\nminer=%s\ntools=%s\nproject=%s\n",
		network, env["DENDRA_MINER_IMAGE"], env["DENDRA_TOOLS_IMAGE"], k.project), 0o644)
	write(filepath.Join(linux, "docker"), standInDocker, 0o755)
	if l.windows {
		write(filepath.Join(home, "windows/wsl.exe"), "#!/bin/bash\n[ \"$1 $2 $3\" = '-d Ubuntu-24.04 --exec' ] || exit 1\nshift 3\nPATH="+linux+":/usr/bin:/bin exec \"$@\"\n", 0o755)
		k.path = filepath.Join(home, "windows")
	} else {
		k.path = linux + ":/usr/bin:/bin"
	}
	return k
}

// standInDocker knows what the fabricated machine runs and refuses everything else, as docker would: 127 for a program
// or a verb that does not exist, 1 for an unknown container.
const standInDocker = `#!/bin/bash
here=$(cd "$(dirname "$0")/.." && pwd)
. "$here/facts"
no(){ echo "docker: $1" >&2; exit "$2"; }
known(){ grep -Fxq -- "$1" "$here/containers" || no "No such container: $1" 1; }
inside(){ # <the image's kind> <on a terminal, or reading the standard input> <program> <arguments...>
  local kind=$1 tty=$2 program=$3; shift 3
  [[ "$* " != *" - "* || $tty != 0 ]] || no "nothing reaches the standard input without -i" 1
  case $kind:$program in
    miner:dendra-miner)
      [[ ${1:-} == --help ]] || grep -Fxq -- "${1:-}" "$here/verbs" || no "dendra-miner has no verb ${1:-}" 127
      [[ $1 != wallet || $tty == it ]] || no "the words are only read on a terminal" 1 ;;
    miner:dendrad) [[ ${1:-} =~ ^(tx|query|keys)$ ]] || no "dendrad has no command ${1:-}" 127; echo "$*" > "$here/said" ;;
    engine:ollama|engine:nvidia-smi|engine:mv) ;;
    *) no "exec: $program: executable file not found" 127 ;;
  esac
}
kind(){ case $1 in "$project"-miner-1) echo miner ;; "$project"-ollama*-1) echo engine ;; *) echo other ;; esac; }
command=$1; shift
case $command in
  exec)
    tty=0; while [[ ${1:-} == -* ]]; do [[ $1 == -i || $1 == -it ]] || no "unknown option $1" 125; tty=${1#-}; shift; done
    known "$1"; c=$1; shift; inside "$(kind "$c")" "$tty" "$@" ;;
  run)
    tty=0 program=dendra-miner volumes='' joined=''
    while [[ ${1:-} == -* ]]; do case $1 in
      --rm) shift ;; -i|-it) tty=${1#-}; shift ;;
      -e) [[ $2 =~ ^[A-Z_]+=[^=]+$ ]] || no "-e $2 is not a setting" 125; shift 2 ;;
      --entrypoint) program=$2; shift 2 ;; --user) shift 2 ;;
      --volumes-from) volumes=$2; shift 2 ;; --network) joined=$2; shift 2 ;;
      *) no "unknown option $1" 125 ;;
    esac; done
    known "$volumes"
    [[ $joined == "$network" ]] || no "the miner's network is $network, not $joined" 125
    case $1 in "$miner") k=miner ;; "$tools") k=engine ;; *) no "no such image: $1" 125 ;; esac
    shift; inside "$k" "$tty" "$program" "$@" ;;
  start|stop|restart|unpause) known "$1" ;;
  cp) [[ $# == 2 && $1 == *:/* ]] || no "cp needs a file of a container and a name here" 1; known "${1%%:*}" ;;
  inspect|logs) while [[ ${1:-} == -* ]]; do case $1 in -f) shift ;; *) shift 2 ;; esac; done; known "$1" ;;
  ps) ;;
  volume) [[ $1 == ls || "$1 $2" == "rm dendra-${project#dendra-miner-}-miner-keys" ]] || no "volume $*" 1 ;;
  system) [[ $1 == df ]] || no "system $*" 1 ;;
  compose)
    [[ $1 == -p && $2 == "$project" ]] || no "no configuration file provided: not found" 14
    [[ ${3:-} =~ ^(restart|logs|exec|down|ps|)$ ]] || no "compose $*" 1 ;;
  *) no "unknown command $command" 1 ;;
esac
`

// knownVerbs are the verbs the binary answers: the ones registered by their files, and the ones main reads itself.
func knownVerbs(t *testing.T) []string {
	t.Helper()
	var out []string
	for v := range verbs {
		out = append(out, v)
	}
	_, files := minerSources(t)
	ast.Inspect(files["main.go"], func(n ast.Node) bool {
		if s, ok := n.(*ast.SwitchStmt); ok {
			for _, c := range s.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					if v, ok := literal(e); ok {
						out = append(out, v)
					}
				}
			}
		}
		return true
	})
	return out
}

// paste is what a person does with a printed command: paste it whole in the shell they are in.
func (k kitOnDisk) paste(t *testing.T, command string) error {
	t.Helper()
	if k.windows && strings.Contains(command, `"`) {
		return fmt.Errorf("a double quote does not survive PowerShell")
	}
	c := exec.Command("/bin/bash", "-c", command)
	c.Dir = k.cwd
	c.Env = []string{"PATH=" + k.path, "HOME=" + filepath.Dir(k.clone)}
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// theReaderKnows are the values no kit can print for the reader, with the reason.
var theReaderKnows = map[string]string{
	"<public RPC URL>":      "no RPC is declared for this network when the message is printed",
	"<the owner's address>": "the volume holds an owner's identity and no record names the owner",
	"<the wallet address you wrote down with the words>": "the settings that named the wallet are lost with the machine",
	"dendra1...": "the wallet the reader wants to be paid on",
}

var commandOption = regexp.MustCompile(` --([a-z][a-z-]*)`)

// verbWords reads what each verb answers in the sources: from the function that carries it, through the functions of
// this package it calls, the options it declares and the words it compares its arguments with.
func verbWords(t *testing.T) (options, words map[string]map[string]bool) {
	t.Helper()
	_, files := minerSources(t)
	// A function or a variable of the package: some verbs keep their options in a map (keys_cli.go::keysValued).
	functions, carriers := map[string]ast.Node{}, map[string][]ast.Node{}
	for path, file := range files {
		if strings.Contains(path, "/") {
			continue
		}
		for _, d := range file.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil && f.Name.Name != "init" {
				functions[f.Name.Name] = f
			}
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
				for _, spec := range g.Specs {
					if v := spec.(*ast.ValueSpec); len(v.Names) == len(v.Values) {
						for k, name := range v.Names {
							if m, ok := v.Values[k].(*ast.CompositeLit); ok {
								functions[name.Name] = m
							}
						}
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt: // verbs["exit"] = exitCLI
				if at, ok := x.Lhs[0].(*ast.IndexExpr); ok {
					if id, ok := at.X.(*ast.Ident); ok && id.Name == "verbs" {
						if v, ok := literal(at.Index); ok {
							carriers[v] = append(carriers[v], x.Rhs[0])
						} else { // for _, verb := range []string{...}: every word of the loop's file may be one
							for verb := range verbs {
								if strings.HasPrefix(verb, "app-") {
									carriers[verb] = append(carriers[verb], x.Rhs[0])
								}
							}
						}
					}
				}
			case *ast.CaseClause: // main.go: case "status": os.Exit(statusCLI(...))
				if path == "main.go" {
					for _, e := range x.List {
						if v, ok := literal(e); ok {
							for _, s := range x.Body {
								carriers[v] = append(carriers[v], s)
							}
						}
					}
				}
			}
			return true
		})
	}
	options, words = map[string]map[string]bool{}, map[string]map[string]bool{}
	for verb, start := range carriers {
		options[verb], words[verb] = map[string]bool{"help": true}, map[string]bool{}
		seen := map[string]bool{}
		var read func(ast.Node)
		compared := func(e ast.Expr) {
			if v, ok := literal(e); ok {
				words[verb][v] = true
				if name, option := strings.CutPrefix(v, "--"); option {
					options[verb][name] = true
				}
			}
		}
		read = func(n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if s, ok := x.Fun.(*ast.SelectorExpr); ok && flagMethod.MatchString(s.Sel.Name) {
						for _, a := range x.Args[:min(2, len(x.Args))] {
							if v, ok := literal(a); ok {
								options[verb][v] = true
								break
							}
						}
					}
				case *ast.CaseClause:
					for _, e := range x.List {
						compared(e)
					}
				case *ast.KeyValueExpr:
					if id, _ := x.Value.(*ast.Ident); id != nil && id.Name == "true" {
						if v, ok := literal(x.Key); ok {
							options[verb][v] = true
						}
					}
				case *ast.BinaryExpr:
					compared(x.X)
					compared(x.Y)
				case *ast.Ident:
					if f := functions[x.Name]; f != nil && !seen[x.Name] {
						seen[x.Name] = true
						read(f)
					}
				}
				return true
			})
		}
		for _, n := range start {
			read(n)
		}
	}
	return options, words
}

var flagMethod = regexp.MustCompile(`^(?:Bool|String|Int|Int64|Uint|Uint64|Float64|Duration|Func|Text)(?:Var)?$|^Var$`)

// plainWord is a subcommand: not an option, a path, a number or a name to fill in.
var plainWord = regexp.MustCompile(`^[a-z][a-z-]*$`)

// answered says why the binary would refuse a verb with these arguments, or "".
func answered(command string, options, words map[string]map[string]bool) string {
	parts := strings.Fields(command)
	verb := parts[0]
	if verb == "--help" {
		return "" // the binary's own list of verbs
	}
	if options[verb] == nil {
		return "the binary has no verb " + verb
	}
	if len(parts) > 1 && plainWord.MatchString(parts[1]) && !words[verb][parts[1]] {
		return verb + " has no subcommand " + parts[1]
	}
	for _, o := range commandOption.FindAllStringSubmatch(command, -1) {
		if !options[verb][o[1]] {
			return verb + " has no option --" + o[1]
		}
	}
	return ""
}

func TestAnAdvisedVerbIsHeldToItsOwnWords(t *testing.T) {
	options, words := verbWords(t)
	for _, command := range []string{"stake show", "status --drain", "exit --json", "keys stats", "stats"} {
		if answered(command, options, words) == "" {
			t.Errorf("dendra-miner %s would be refused, and is not seen", command)
		}
	}
	for _, command := range []string{"stake read", "exit --drain", "status --json", "wallet sign", "keys status /data/keys"} {
		if why := answered(command, options, words); why != "" {
			t.Errorf("dendra-miner %s: %s", command, why)
		}
	}
}

// toldPlace is the place a one-off container is given in its own command.
func toldPlace(command string) hostcmd.Where {
	set := map[string]string{}
	for _, m := range regexp.MustCompile(` -e ([A-Z_]+)=(\S+)`).FindAllStringSubmatch(command, -1) {
		set[m[1]] = m[2]
	}
	return hostcmd.From(func(key string) string { return set[key] })
}

// TestEveryAdvisedCommandRuns takes each command the messages ask for and pastes it in every layout.
func TestEveryAdvisedCommandRuns(t *testing.T) {
	calls := advisedCalls(t)
	seen := map[string]int{}
	for _, c := range calls {
		seen[c.writer]++
	}
	for writer := range writers {
		if seen[writer] == 0 {
			t.Errorf("no message uses hostcmd's %s, or the search no longer finds it", writer)
		}
	}
	if len(calls) < 120 {
		t.Errorf("only %d advised commands were found in the sources", len(calls))
	}
	options, words := verbWords(t)
	for _, c := range calls {
		if c.writer == "Miner" || c.writer == "Stopped" {
			if why := answered(c.args[0], options, words); why != "" {
				t.Errorf("%s: dendra-miner %s: %s", c.at, c.args[0], why)
			}
		}
	}
	used := map[string]bool{}
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			k := kitFor(t, l)
			w := k.where()
			// A message about a signed transaction names a file of the reader's folder.
			if k.cwd = filepath.Dir(k.clone); l.older {
				k.cwd = k.clone
			}
			for _, name := range []string{"delete-miner.signed.json", onlyKnownThen} {
				if err := os.WriteFile(filepath.Join(k.cwd, name), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			done := map[string]bool{}
			for _, c := range calls {
				args := append([]string(nil), c.args...)
				for i := range args {
					for value := range theReaderKnows {
						if strings.Contains(args[i], value) {
							used[value] = true
							args[i] = strings.ReplaceAll(args[i], value, "dendra1known")
						}
					}
					args[i] = strings.ReplaceAll(args[i], theContainer, w.Container)
					args[i] = strings.ReplaceAll(args[i], theKeysVolume, w.KeysVolume())
					args[i] = strings.ReplaceAll(args[i], "%s", "dendra-miner-mainnet")
				}
				command := writers[c.writer](w, args)
				if done[command] {
					continue
				}
				done[command] = true
				if err := k.paste(t, command); err != nil {
					t.Errorf("%s: %s\n    %v", c.at, command, err)
				}
				// The container of a one-off command starts without the miner's environment, and prints commands too.
				if (c.writer == "Stopped" || c.writer == "Signed") && toldPlace(command) != w {
					t.Errorf("%s: %s\n    the messages of this container would name %+v, not %+v", c.at, command, toldPlace(command), w)
				}
			}
		})
	}
	for value := range theReaderKnows {
		if !used[value] {
			t.Errorf("no advised command asks for %q any more: remove it from theReaderKnows", value)
		}
	}
}

// The stand-in must refuse what the machine would refuse, or the test above proves nothing.
func TestTheFabricatedKitRefusesWhatDoesNotRun(t *testing.T) {
	linux, second, windows := kitFor(t, layouts[1]), kitFor(t, layouts[3]), kitFor(t, layouts[5])
	for _, tc := range []struct {
		k       kitOnDisk
		command string
	}{
		{linux, "dendra-miner status"},
		{linux, "dendrad query jobs params"},
		{linux, "docker compose logs miner"},
		{linux, "docker exec dendra-miner-mainnet-miner-1 dendra-miner stats"},
		{linux, "docker exec dendra-miner-mainnet-miner-1 df -h"},
		{linux, "docker exec dendra-miner-mainnet-miner-1 dendra-miner wallet sign"},
		{linux, "docker exec dendra-miner-mainnet-g2-miner-1 dendra-miner status"},
		{linux, "docker exec dendra-miner-mainnet-miner-1 dendrad tx broadcast - < /dev/null"},
		{linux, "docker cp dendra-miner-mainnet-g2-miner-1:/data/keys/a.json a.json"},
		{linux, "bash deploy/mainnet-miner/kit_update.sh"},
		{linux, "bash " + linux.kit + "/kit_update.sh --dir /nowhere"},
		{linux, "bash " + linux.kit + "/install.sh --network mainnet --stake-max 1 --stake-max 2"},
		{second, "docker exec dendra-miner-mainnet-miner-1 dendra-miner status"},
		{second, "docker cp dendra-miner-mainnet-miner-1:/data/keys/a.json a.json"},
		{windows, "docker exec dendra-miner-mainnet-miner-1 dendra-miner status"},
		{windows, "wsl.exe -d Ubuntu-24.04 --exec dendra-miner status"},
	} {
		if err := tc.k.paste(t, tc.command); err == nil {
			t.Errorf("%s: %s runs in the fabricated kit", tc.k.name, tc.command)
		}
	}
}

var (
	shellWriter  = regexp.MustCompile(`\$\((?:host_line|miner_line) `)
	updateAdvice = regexp.MustCompile(`bash deploy/mainnet-miner/kit_update\.sh(?: --dir (?:\$\{[^}]*\}|\$\w+)| --[a-z][a-z-]*)*`)
	gluedStop    = regexp.MustCompile(`(?:bash deploy/mainnet-miner/\w+\.sh(?: --dir (?:\$\{[^}]*\}|\$\w+)| --[a-z][a-z-]*)*|\$\(host_line [^()]*\))[.,](?:[ "]|\\n)`)
	shellMessage = regexp.MustCompile(`\b(?:say|echo|printf|refuse|fail|failed|unmeasured|hr_say|hr_wait)\b|"\[|='`)
	// The compose project is named, or the words say which step failed or is missing.
	composeNamed = regexp.MustCompile(`docker compose (?:-p |--?[a-z-]+ .*-p |ls\b|(?:pull |up |down )?(?:failed|is still missing|\*))`)
)

// substitution cuts $( ... ) at its own closing bracket.
func substitution(text string) string {
	depth := 0
	for i, r := range text {
		switch r {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return text[:i+1]
			}
		}
	}
	return ""
}

// TestInstallerAdviceRuns does the same for the shell files of the kit, and holds the two writers to one answer.
func TestInstallerAdviceRuns(t *testing.T) {
	installer, update := delivered(t, "install.sh"), delivered(t, "kit_update.sh")
	functions := between(t, installer, "wsl_distro(){", "\nWSL_DISTRO=\"$(wsl_distro)\"\n") + between(t, installer, "host_line(){", "\nminer_line(){") +
		between(t, installer, "  local tty=''\n", "\n}\n")
	var lines []string
	for _, line := range strings.Split(installer, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, at := range shellWriter.FindAllStringIndex(line, -1) {
			lines = append(lines, substitution(line[at[0]:]))
		}
	}
	if len(lines) < 15 {
		t.Fatalf("only %d commands of the installer were found", len(lines))
	}
	advised := between(t, update, "advised(){", "\n}\n") + between(t, update, "\nsay(){", "\n}\n") + between(t, update, "\nkitval(){", "; }\n") +
		between(t, update, "\nwsl_host(){", "\n}\n") + between(t, update, "\nthis_script(){", "\n}\n") + between(t, update, "\nupdate_help(){", "\n}\n")
	refusals := regexp.MustCompile(`(?m)printf '\[kit-update\] [^']*'[^\n]*?\$\(this_script[^)]*\)"`).FindAllString(update, -1)
	if len(refusals) != strings.Count(update, "$(this_script --help)") || len(refusals) < 4 {
		t.Fatalf("%d refusals of an option were found", len(refusals))
	}
	inBackquotes := regexp.MustCompile("`([^`]*)`")
	advice := updateAdvice.FindAllString(update, -1)
	if len(advice) < 10 {
		t.Fatalf("only %d commands of the update were found", len(advice))
	}
	// A full stop glued to a path is copied with it: a command that ends a sentence is between backquotes.
	for name, text := range map[string]string{"install.sh": installer, "kit_update.sh": update} {
		for _, bad := range gluedStop.FindAllString(text, -1) {
			t.Errorf("%s: %q ends a sentence without backquotes", name, bad)
		}
	}
	for _, l := range layouts {
		if l.older {
			continue // these two files always run from the kit they belong to
		}
		t.Run(l.name, func(t *testing.T) {
			k := kitFor(t, l)
			version, distro := filepath.Join(k.install, "version"), ""
			kernel := "Linux version 6.8.0-generic\n"
			if l.windows {
				kernel, distro = "Linux version 6.6-microsoft-standard-WSL2\n", "Ubuntu-24.04"
			}
			if err := os.WriteFile(version, []byte(kernel), 0o600); err != nil {
				t.Fatal(err)
			}
			shell := func(script string) string {
				c := exec.Command("/bin/bash", "-c", script)
				c.Env = []string{"PATH=/usr/bin:/bin", "DENDRA_PROC_VERSION=" + version, "WSL_DISTRO_NAME=" + distro,
					"NETWORK=mainnet", "PROJECT=" + k.project, "KITDIR=" + k.kit, "DIR=" + k.install, "ROOT_DIR=" + k.install + "/dendra",
					"CHAINDIR=" + filepath.Dir(k.settings), "ENVF=" + filepath.Dir(k.settings) + "/.env"}
				out, err := c.CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				return strings.TrimSpace(string(out))
			}
			if l.suffix != "" {
				if err := os.MkdirAll(filepath.Join(filepath.Dir(k.settings), "app"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, line := range lines {
				command := shell("set -u\n" + functions + "\nprintf '%s' \"" + line + "\"")
				if err := k.paste(t, command); err != nil {
					t.Errorf("install.sh: %s\n    %s\n    %v", line, command, err)
				}
			}
			for _, line := range advice {
				command := shell("set -u\n" + advised + "\nMODE=run LOG=''\nsay \"" + line + "\"")
				if err := k.paste(t, command); err != nil {
					t.Errorf("kit_update.sh: %s\n    %s\n    %v", line, command, err)
				}
			}
			// What a refusal ends with, and a refusal of an option, are built by printf: they are read as printed.
			for _, line := range append([]string{"update_help 'something else'"}, refusals...) {
				printed := shell("set -u\nMODE=run LOG='' NET=mainnet name=--x\n" + advised + "\n" + line)
				found := inBackquotes.FindAllStringSubmatch(printed, -1)
				if len(found) == 0 {
					t.Errorf("no command is read in %q", printed)
				}
				for _, m := range found {
					if err := k.paste(t, m[1]); err != nil {
						t.Errorf("kit_update.sh: %s\n    %s\n    %v", line, m[1], err)
					}
				}
			}
			help := between(t, installer, "install_help(){", "\n}\n")
			printed := shell("WSL_DISTRO=''\n" + help + "\ninstall_help 'something else' 2>&1")
			if m := inBackquotes.FindStringSubmatch(printed); m == nil {
				t.Errorf("no command is read in %q", printed)
			} else if err := k.paste(t, m[1]); err != nil {
				t.Errorf("install.sh: %s\n    %v", m[1], err)
			}
			for _, args := range []string{"status --json", "wallet sign", "sweep"} {
				if got, want := shell(functions+"\nminer_line "+args), k.where().Miner(args); got != want {
					t.Errorf("install.sh writes %q and the miner %q", got, want)
				}
			}
		})
	}
}

// TestShellMessagesNameTheContainer refuses a bare command in the shell files and the guides of the kit.
func TestShellMessagesNameTheContainer(t *testing.T) {
	root := composeRepoRoot(t)
	shellBare := regexp.MustCompile(`(^|[^/=-])\b` + minerCommand(t))
	var paths []string
	for _, pattern := range []string{"deploy/mainnet-miner/*.sh", "deploy/mainnet-miner/*.md", "deploy/mainnet-miner/docker-compose*.yml", "deploy/hiveos/README.md", "deploy/hiveos/dendra/*.sh", "deploy/install.sh", "deploy/uninstall.sh", "deploy/install.ps1"} {
		found, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil || len(found) == 0 {
			t.Fatalf("%s: %v %v", pattern, found, err)
		}
		paths = append(paths, found...)
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for n, line := range strings.Split(string(raw), "\n") {
			text := strings.TrimSpace(line)
			if strings.HasPrefix(text, "#") && !strings.HasSuffix(path, ".md") {
				continue
			}
			for _, at := range shellBare.FindAllStringIndex(line, -1) {
				before := line[:at[1]-len(line[at[0]:at[1]])+1]
				if !regexp.MustCompile(`(?:-miner-1|exec miner|exec -T miner|"\$miner"|/bin)[ /]?$`).MatchString(before) {
					t.Errorf("%s:%d: %q is not a command of the machine", path, n+1, strings.TrimSpace(line[at[0]:at[1]]))
				}
			}
			for _, at := range regexp.MustCompile(`docker compose [a-z*-]`).FindAllStringIndex(line, -1) {
				if strings.HasSuffix(line[:at[0]], " && ") && strings.Contains(line[:at[0]], "(cd ") {
					continue // the command first goes to the folder of its compose file
				}
				if (shellMessage.MatchString(line[:at[0]]) || strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".md")) &&
					!composeNamed.MatchString(line[at[0]:]) {
					t.Errorf("%s:%d: %q names no project, so it does not run from another folder", path, n+1, line[at[0]:min(len(line), at[1]+30)])
				}
			}
			if strings.HasSuffix(path, "/install.sh") && strings.Contains(path, "mainnet-miner") && shellMessage.MatchString(line) &&
				strings.Contains(line, "bash deploy/mainnet-miner/") && !strings.Contains(line, "cannot resolve the directory") && !strings.Contains(line, "must run from deploy/mainnet-miner/") {
				t.Errorf("%s:%d: a command of the clone is written without its folder: use host_line", path, n+1)
			}
		}
	}
}

// TestComposeAdviceRuns does the same for the messages of the services that fetch the models: their image has no
// dendra-miner to ask, so their shell writes the commands, and must write what internal/hostcmd would.
func TestComposeAdviceRuns(t *testing.T) {
	var doc struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(delivered(t, "docker-compose.yml")), &doc); err != nil {
		t.Fatal(err)
	}
	advice := regexp.MustCompile("\\\\`([^`]*)\\\\`")
	for _, service := range []string{"model-init", "judge-model-init"} {
		if len(doc.Services[service].Command) != 1 {
			t.Fatalf("%s has no single script", service)
		}
		script := strings.ReplaceAll(doc.Services[service].Command[0], "$$", "$")
		writers := between(t, script, "host=\"", "ollama rm\"\n")
		found := advice.FindAllStringSubmatch(script, -1)
		if len(found) < 4 {
			t.Fatalf("%s: only %d commands were found", service, len(found))
		}
		for _, line := range strings.Split(strings.Replace(script, writers, "", 1), "\n") {
			if strings.Contains(line, "deploy/mainnet-miner/") || strings.Contains(line, "install.sh") || strings.Contains(line, "docker ") {
				t.Errorf("%s writes a command by hand: %s", service, strings.TrimSpace(line))
			}
		}
		for _, l := range layouts {
			t.Run(service+" "+l.name, func(t *testing.T) {
				k := kitFor(t, l)
				env, _, _ := composeEnvironment(t, composeRepoRoot(t), l, k.dotenv, service)
				w := k.where()
				told := hostcmd.From(func(key string) string { return env[key] })
				if told.Kit != w.Kit || told.Distro != w.Distro || told.Settings != w.Settings {
					t.Errorf("the model fetcher is told %+v, the miner %+v", told, w)
				}
				shell := func(line string) string {
					c := exec.Command("/bin/sh", "-c", "set -u\n"+writers+"tag=library/a:b id=text-8gb embed=c\nprintf '%s' \""+line+"\"")
					c.Env = []string{"PATH=/usr/bin:/bin"}
					for key, v := range env {
						c.Env = append(c.Env, key+"="+v)
					}
					out, err := c.CombinedOutput()
					if err != nil {
						t.Fatalf("%v: %s", err, out)
					}
					return string(out)
				}
				engine := between(t, env["OLLAMA_HOST"], "://", ":11434")
				engine = strings.TrimSuffix(strings.TrimPrefix(engine, "://"), ":11434")
				for line, want := range map[string]string{"$update": w.Update(""), "$install": w.Reinstall("--yes"), "$remove x": w.Service("exec", engine, "ollama rm x")} {
					if got := shell(line); got != want {
						t.Errorf("%s is\n    %s\nand the miner writes\n    %s", line, got, want)
					}
				}
				for _, m := range found {
					if command := shell(m[1]); k.paste(t, command) != nil {
						t.Errorf("%s: %s\n    %v", m[1], command, k.paste(t, command))
					}
				}
			})
		}
	}
}

// TestTheOwnersProcedureRunsOnItsOwnCard follows the two steps the owner types on the miner's machine, as printed.
func TestTheOwnersProcedureRunsOnItsOwnCard(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			k := kitFor(t, l)
			for key, v := range k.env {
				t.Setenv(key, v)
			}
			// A paid RPC carries characters a shell reads: the printed line still hands them over whole.
			node := "https://rpc.example/?key=a&net=b"
			block := identity.OwnerBlock("/data/keys", "create-miner", identity.OwnerPrepared{OK: true, AccountNumber: "7", Sequence: "0", Generate: []string{"dendrad"}},
				"dendra1owner", "dendra", "create-miner.json", "TITLE", []string{"--node", node})
			folder := t.TempDir()
			if err := os.WriteFile(filepath.Join(folder, "create-miner.signed.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			k.cwd = folder
			lines := strings.Split(block, "\n")
			var typed []string
			for i, line := range lines {
				if strings.Contains(line, "1. copy out") || strings.Contains(line, "3. broadcast") {
					typed = append(typed, strings.TrimSpace(lines[i+1]))
				}
			}
			if len(typed) != 2 {
				t.Fatalf("the two steps are not read:\n%s", block)
			}
			for _, command := range typed {
				if !strings.Contains(command, k.project+"-miner-1") {
					t.Errorf("%s does not name this card's miner", command)
				}
				if err := k.paste(t, command); err != nil {
					t.Errorf("%s\n    %v", command, err)
				}
			}
			if !strings.HasSuffix(strings.TrimSuffix(typed[0], " create-miner.json"), ":/data/keys/owner-create-miner.json") {
				t.Errorf("the copy reads another file: %s", typed[0])
			}
			said := filepath.Join(filepath.Dir(k.clone), "said")
			if raw, err := os.ReadFile(said); err != nil || string(raw) != "tx broadcast - --node "+node+"\n" {
				t.Errorf("dendrad is handed %q (%v)", raw, err)
			}
		})
	}
}

// TestTheWayOutIsPrintedToItsEnd: a drained miner is told how to stop and how to leave, and so is a running one.
func TestTheWayOutIsPrintedToItsEnd(t *testing.T) {
	k := kitFor(t, layouts[3])
	for key, v := range k.env {
		t.Setenv(key, v)
	}
	w, dir := k.where(), t.TempDir()
	stop, leave := "`"+w.Service("stop", "miner", "")+"`", "`"+w.Stopped("exit --yes")+"`"
	held := func(what, said string) {
		t.Helper()
		if at := strings.Index(said, stop); at < 0 || !strings.Contains(said[at:], leave) {
			t.Errorf("%s does not say to stop the miner with %s, then to leave with %s:\n%s", what, stop, leave, said)
		}
	}
	held("exit --drain", captureMinerStdout(t, exitCLI, []string{"--keydir", dir, "--drain"}))
	args := []string{"--keydir", dir, "--yes", "--config", filepath.Join(dir, "missing")}
	_, said := captureMinerCommand(t, exitCLI, args)
	held("an exit without the stop of a drained miner", said)
	release, err := lockMinerRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, said = captureMinerCommand(t, exitCLI, args)
	held("an exit beside a running miner", said)
}

// The recovery of a lost passphrase removes a volume of keys: it is this card's own, never another's.
func TestPassphraseRecoveryNamesItsOwnCard(t *testing.T) {
	for _, l := range layouts {
		k := kitFor(t, l)
		for key, v := range k.env {
			t.Setenv(key, v)
		}
		w := k.where()
		said := recoverMachineText("passphrase", "dendra1owner", "mainnet")
		for _, want := range []string{"docker compose -p " + k.project + " down\n", "docker volume rm dendra-mainnet" + l.suffix + "-miner-keys\n",
			w.Miner("wallet sign") + "\n"} {
			if !strings.Contains(said, want) {
				t.Errorf("%s: %q is not said:\n%s", l.name, want, said)
			}
		}
		if l.suffix != "" && (strings.Contains(said, "dendra-mainnet-miner-keys") || strings.Contains(said, "-p dendra-miner-mainnet ")) {
			t.Errorf("%s: another card is named:\n%s", l.name, said)
		}
	}
}
