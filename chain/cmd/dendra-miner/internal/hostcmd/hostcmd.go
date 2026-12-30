// Package hostcmd formats commands for the operator's host and installation.
package hostcmd

import (
	"os"
	"path"
	"regexp"
	"strings"
)

// Where is what the kit knows about the place its reader types commands in. An empty field is one the kit was not
// told, or one that is not a plain name: it is never put into a command.
type Where struct {
	Container string // the miner container of this card slot
	Image     string // its image, for a command that runs while the miner is stopped
	Network   string // the network a one-off container joins to reach the same node
	Tools     string // the engine's image, which has the shell tools the miner's lacks
	Distro    string // the WSL distribution that holds the kit, on a Windows PC
	Kit       string // deploy/mainnet-miner of the installed clone, on the machine
	Settings  string // the settings file of this slot, on the machine
}

var (
	name     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	image    = regexp.MustCompile(`^[a-z0-9][A-Za-z0-9._/:@-]{0,255}$`)
	network  = regexp.MustCompile(`^(container:)?[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	filePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
	cardSlot = regexp.MustCompile(`/gpu/[0-9]+$`)
	terminal = regexp.MustCompile(`^wallet( |$)`)
)

// variables are the settings a place is read from, each with the form its value must have.
var variables = []struct {
	key   string
	form  *regexp.Regexp
	field func(*Where) *string
}{
	{"DENDRA_MINER_CONTAINER", name, func(w *Where) *string { return &w.Container }},
	{"DENDRA_MINER_IMAGE", image, func(w *Where) *string { return &w.Image }},
	{"DENDRA_TOOLS_IMAGE", image, func(w *Where) *string { return &w.Tools }},
	{"DENDRA_MINER_NETWORK", network, func(w *Where) *string { return &w.Network }},
	{"DENDRA_WSL_DISTRO", name, func(w *Where) *string { return &w.Distro }},
	{"DENDRA_KIT_DIR", filePath, func(w *Where) *string { return &w.Kit }},
	{"DENDRA_HOST_SETTINGS", filePath, func(w *Where) *string { return &w.Settings }},
}

// From reads the place from the environment docker-compose.yml gives the miner, or a slot's .env for the miner app.
func From(get func(string) string) Where {
	var w Where
	for _, v := range variables {
		if value := strings.TrimSpace(get(v.key)); v.form.MatchString(value) {
			*v.field(&w) = value
		}
	}
	return w
}

// told gives this place to a one-off container: --volumes-from carries no environment, and the messages of the verb
// it runs name this same slot.
func (w Where) told() string {
	var b strings.Builder
	for _, v := range variables {
		if value := *v.field(&w); value != "" {
			b.WriteString("-e " + v.key + "=" + value + " ")
		}
	}
	return b.String()
}

// Here is the place this process runs for.
func Here() Where { return From(os.Getenv) }

func (w Where) host(command string) string {
	if w.Distro != "" {
		return "wsl.exe -d " + w.Distro + " --exec " + command
	}
	return command
}

func (w Where) inside(program, args string) string {
	command := strings.TrimRight(program+" "+args, " ")
	if w.Container == "" {
		return command
	}
	tty := ""
	if program == "dendra-miner" && terminal.MatchString(args) {
		tty = "-it " // the words are only read on a terminal (internal/wallet/terminal.go)
	}
	return w.host("docker exec " + tty + w.Container + " " + command)
}

// Miner runs a verb of this binary in the running miner.
func (w Where) Miner(args string) string { return w.inside("dendra-miner", args) }

// Dendrad runs the chain's client in the running miner.
func (w Where) Dendrad(args string) string { return w.inside("dendrad", args) }

// oneOff is docker run on the volumes of this slot's miner, or "" when the kit did not say enough to write it.
func (w Where) oneOff(options string) string {
	if w.Container == "" || w.Image == "" || w.Network == "" {
		return ""
	}
	return "docker run --rm " + options + "--volumes-from " + w.Container + " --network " + w.Network + " "
}

// Stopped runs a verb on the volumes of a miner that is stopped or cannot start, where docker exec has nothing to
// enter. The image's entry point is this binary.
func (w Where) Stopped(args string) string {
	run := w.oneOff(w.told())
	if run == "" {
		return w.Miner(args)
	}
	return w.host(run + w.Image + " " + args)
}

// StoppedDendrad runs the chain's client the same way, on a terminal: it asks for words and passphrases.
func (w Where) StoppedDendrad(args string) string {
	run := w.oneOff("-it --entrypoint dendrad ")
	if run == "" {
		return w.Dendrad(args)
	}
	return w.host(run + w.Image + " " + args)
}

// Signed hands a signed transaction to the exit verb of a stopped miner. The file is on the machine, so it goes
// through the standard input.
func (w Where) Signed(file string) string {
	run := w.oneOff("-i " + w.told())
	if run == "" {
		return "dendra-miner exit --yes --signed " + file
	}
	return w.fed(run+w.Image+" exit --yes --signed -", file)
}

func (w Where) fed(command, file string) string {
	command += " < " + file
	if w.Distro != "" {
		command = "bash -c '" + command + "'" // PowerShell has no input redirection
	}
	return w.host(command)
}

// Feed hands a file of the reader's folder to the chain's client in the running miner.
func (w Where) Feed(args, file string) string {
	if w.Container == "" {
		return "dendrad " + args + " < " + file
	}
	return w.fed("docker exec -i "+w.Container+" dendrad "+args, file)
}

func (w Where) CopyOut(from, to string) string {
	if w.Container == "" {
		return "cp " + from + " " + to
	}
	return w.Docker("cp " + w.Container + ":" + from + " " + to)
}

var unusual = regexp.MustCompile(`[^A-Za-z0-9@%+=:,./_-]`)

// Words writes the values of one command. An unusual character gets a backslash, not quotes: the command may itself
// stand between single quotes.
func Words(values []string) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = unusual.ReplaceAllString(v, `\$0`)
	}
	return strings.Join(out, " ")
}

// Move renames a file of the miner's volumes. The miner's image has no shell tools, the engine's has them.
func (w Where) Move(from, to string) string {
	run := w.oneOff("--user 65532:65532 --entrypoint mv ")
	if run == "" || w.Tools == "" {
		return "mv " + from + " " + to
	}
	return w.host(run + w.Tools + " " + from + " " + to)
}

func (w Where) project() string { return strings.TrimSuffix(w.Container, "-miner-1") }

// KeysVolume is the volume that holds this slot's keys (docker-compose.yml, volumes).
func (w Where) KeysVolume() string {
	return "dendra-" + strings.TrimPrefix(w.project(), "dendra-miner-") + "-miner-keys"
}

// Compose reaches this slot's compose project.
func (w Where) Compose(args string) string {
	project := ""
	if w.Container != "" {
		project = "-p " + w.project() + " "
	}
	return w.host(strings.TrimRight("docker compose "+project+args, " "))
}

// Service is a Docker command on one service of this slot: exec, start, stop or logs.
func (w Where) Service(command, service, args string) string {
	if w.Container == "" {
		return strings.TrimRight("docker compose "+command+" "+service+" "+args, " ")
	}
	return w.host(strings.TrimRight("docker "+command+" "+w.project()+"-"+service+"-1 "+args, " "))
}

// Docker is a command of Docker itself.
func (w Where) Docker(args string) string { return w.host("docker " + args) }

// kit runs a script of the installed clone. Without its path, the command is the one the guide gives from the clone.
func (w Where) kit(script, args string) string {
	dir := "deploy/mainnet-miner"
	if w.Kit != "" {
		dir = w.Kit
	}
	return w.host(strings.TrimRight("bash "+dir+"/"+script+" "+args, " "))
}

// installed is the folder of slot 0, <the installation folder>/<the chain id>: every other slot is under its gpu/.
func (w Where) installed() string {
	if w.Settings == "" {
		return ""
	}
	return cardSlot.ReplaceAllString(path.Dir(w.Settings), "")
}

// Update measures the machine again and applies the newest signed release.
func (w Where) Update(args string) string {
	if dir := w.installed(); dir != "" {
		args = strings.TrimRight("--dir "+path.Dir(dir)+" "+args, " ")
	}
	return w.kit("kit_update.sh", args)
}

// Search changes or reads the web search of the machine, which is one for all its card slots.
func (w Where) Search(args string) string {
	args = "search " + args
	if dir := w.installed(); dir != "" {
		args = "--dir " + path.Dir(dir) + " " + args
	}
	return w.kit("control.sh", args)
}

func (w Where) Reinstall(args string) string {
	if w.Kit == "" || w.Settings == "" {
		return w.kit("install.sh", strings.TrimRight("--network mainnet "+args, " "))
	}
	// Every slot is installed from slot 0's options.
	line := "bash " + w.Kit + "/install.sh $(sed -n s/^DENDRA_INSTALL_ARGS=//p " + w.installed() + "/.env)"
	if args != "" {
		line += " " + args
	}
	return w.host("bash -c '" + line + "'")
}

// Option runs the installer again with its recorded options and this one given a new value: the installer refuses an
// option given twice, so the recorded one is taken out. It prints the plan, as the installer does without --yes.
func (w Where) Option(option, value string) string {
	added := strings.TrimRight(option+" "+value, " ")
	if w.Kit == "" || w.Settings == "" {
		return w.kit("install.sh", "--network mainnet "+added)
	}
	drop := "-e s/.--" + strings.TrimPrefix(option, "--") + ".[a-z0-9]*// "
	if value == "" {
		drop = ""
	}
	return w.host("bash -c 'bash " + w.Kit + "/install.sh $(sed -n " + drop + "-e s/^DENDRA_INSTALL_ARGS=//p " + w.installed() + "/.env) " + added + "'")
}

// VerifyBackup runs from a fresh release folder in a Linux or WSL shell, even when the old kit is gone.
func VerifyBackup() string {
	return `read -r -p "Backup path: " archive && bash deploy/shared/backup-keys.sh verify "$archive"`
}

// Install runs the installer with the options given here.
func (w Where) Install(args string) string { return w.kit("install.sh", args) }

// The functions below are for a sentence: the command of this process's own place, between backquotes, so that a
// reader sees where it starts and ends.
func quoted(command string) string { return "`" + command + "`" }

func Miner(args string) string           { return quoted(Here().Miner(args)) }
func Dendrad(args string) string         { return quoted(Here().Dendrad(args)) }
func Stopped(args string) string         { return quoted(Here().Stopped(args)) }
func Docker(args string) string          { return quoted(Here().Docker(args)) }
func Update(args string) string          { return quoted(Here().Update(args)) }
func Reinstall(args string) string       { return quoted(Here().Reinstall(args)) }
func InstallHelp() string                { return quoted(Here().Install("--help")) }
func StoppedDendrad(args string) string  { return quoted(Here().StoppedDendrad(args)) }
func Signed(file string) string          { return quoted(Here().Signed(file)) }
func Option(option, value string) string { return quoted(Here().Option(option, value)) }
func Move(from, to string) string        { return quoted(Here().Move(from, to)) }
func Logs(service string) string         { return quoted(Here().Service("logs", service, "")) }
func Service(command, service, args string) string {
	return quoted(Here().Service(command, service, args))
}
