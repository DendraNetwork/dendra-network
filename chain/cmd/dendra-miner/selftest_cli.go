package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/confine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

func init() { verbs["selftest"] = selftestCLI }

func processEnv() selftest.Env {
	env := selftest.Env{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// selftestCLI is `dendra-miner selftest`, the port of miner_selftest.py (G73 step 3, G106). Six modes:
//
//	selftest [--json|--host] [--only C1,C5] [--deadline-s S] ...   the checks; exit 0 ok, 1 ko, 3 unmeasured
//	selftest --serve-guard                                         serve_guard.py; exit 0 pass, 2 refused, 3 unmeasured
//	selftest --kit [--config-url URL] [--network-info FILE]        the kit against the network's, and its floor (JSON)
//	selftest --confinement                                         the process confinement this machine allows (JSON)
//	selftest --judge-role                                          the judge role this identity declares (two lines)
//	selftest --judge-memory                                        the judge's memory mode and abstentions (four lines)
//
// A refusal (an argument, another self-test running) is 2.
func selftestCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner selftest", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "one JSON document")
	host := flags.Bool("host", false, "the host health check's line protocol")
	quick := flags.Bool("quick", false, "skip the model probe (C7) and the relay check (C6)")
	write := flags.Bool("write", false, "let C6 re-deposit, signed, the key the chain anchors (not ported yet: unmeasured)")
	noWrite := flags.Bool("no-write", false, "skip C6")
	deadline := flags.Float64("deadline-s", 0, "the self-test's own bound, in seconds (at least 1)")
	only := flags.String("only", "\x00", "run these checks only, separated by commas")
	reference := flags.String("reference-rpc", "", "the network's public RPC, for C2")
	capacityURL := flags.String("capacity-url", "", "the capacity registry, for C8")
	nodeID := flags.String("node-id", "", "the name this machine publishes its capacity under, for C8")
	id := flags.String("id", "", "the miner identity (default: what the daemon resolved)")
	keydir := flags.String("keydir", "/data/keys", "the miner's key directory")
	heightWait := flags.Float64("height-wait", 30, "how long C1 waits for a new block, in seconds (at least 1)")
	compose := flags.String("compose", "", "the command that reaches this miner's compose project, for the fixes")
	statusPath := flags.String("status", status.DefaultPath, "the state document (the daemon's heartbeat)")
	guard := flags.Bool("serve-guard", false, "the serve guard: no mining model on the CPU")
	kitMode := flags.Bool("kit", false, "the kit against the network's, and the floor in force (JSON)")
	configURL := flags.String("config-url", os.Getenv("DENDRA_CONFIG_URL"), "the network-info URL, for --kit")
	networkInfo := flags.String("network-info", "", "a network-info text already fetched, read instead of the URL, for --kit")
	nowFlag := flags.Int64("now", 0, "the instant of --kit, in UTC seconds (default: now)")
	confinement := flags.Bool("confinement", false, "apply the process confinement to this process and print what held (JSON)")
	judgeRole := flags.Bool("judge-role", false, "the judge role this identity declares, two lines")
	judgeMemory := flags.Bool("judge-memory", false, "the judge's memory mode and memory-guard abstentions, four lines")
	procRoot := flags.String("proc-root", "/proc", "the directory the processes are read under (--judge-role; the equivalence bench's fabricated one)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitStopped
		}
		return exitRefused
	}
	refuse := func(why string) int {
		fmt.Fprintln(os.Stderr, "selftest:", why)
		fmt.Fprintln(os.Stderr, "Check for missing or conflicting options with "+hostcmd.Miner("selftest --help")+", then retry with one check mode.")
		return exitRefused
	}
	// A --deadline-s that is given is at least one second, 0 included (miner_selftest.py::parse_args); only an
	// absent one means no deadline.
	deadlineGiven := false
	flags.Visit(func(f *flag.Flag) { deadlineGiven = deadlineGiven || f.Name == "deadline-s" })
	modes := 0
	for _, on := range []bool{*asJSON, *host, *guard, *kitMode, *confinement, *judgeRole, *judgeMemory} {
		if on {
			modes++
		}
	}
	switch {
	case flags.NArg() != 0:
		return refuse(fmt.Sprintf("got %d positional arguments, expected none", flags.NArg()))
	case modes > 1:
		return refuse("--json, --host, --serve-guard, --kit, --confinement, --judge-role and --judge-memory are seven answers to one question: pick one")
	case strings.ContainsAny(*compose, "\r\n"):
		return refuse("--compose is one command line")
	case *heightWait < 1 || math.IsNaN(*heightWait) || math.IsInf(*heightWait, 0):
		return refuse(fmt.Sprintf("--height-wait must be at least 1 second, got %g", *heightWait))
	case deadlineGiven && (*deadline < 1 || math.IsNaN(*deadline) || math.IsInf(*deadline, 0)):
		return refuse(fmt.Sprintf("--deadline-s must be at least 1 second, got %g", *deadline))
	case *write && *noWrite:
		return refuse("--write and --no-write are two answers to one question: pick one")
	}
	env := processEnv()
	if *kitMode {
		return kitCLI(*configURL, *networkInfo, *nowFlag)
	}
	if *confinement {
		b, _ := json.Marshal(confine.Apply(confine.MlockallRequested(os.Getenv)))
		fmt.Println(string(b))
		return exitStopped
	}
	opts := selftest.Options{Quick: *quick, Write: *write, NoWrite: *noWrite, ReferenceRPC: *reference,
		CapacityURL: *capacityURL, NodeID: *nodeID, ID: *id, Keydir: *keydir, StatusPath: *statusPath, Compose: *compose,
		HeightWait: selftest.Seconds(*heightWait), Deadline: selftest.Seconds(*deadline)}
	if verbSettings != nil {
		settingsSelftestEnv(env, opts, verbSettings)
	}
	if *guard {
		code := selftest.GuardFromEnv(env).Decide(os.Stdout, nil)
		if code != selftest.GuardOK {
			fmt.Fprintln(os.Stderr, "Work needs a model on the card. Check nvidia-smi and Docker GPU access, then run "+hostcmd.Miner("selftest --serve-guard")+" again and check for a positive GPU share.")
		}
		return code
	}
	if verbSettings != nil && verbDeclaration != nil {
		hourly := hourlyOptions(opts, env, verbDeclaration, nil)
		if opts.ReferenceRPC == "" {
			opts.ReferenceRPC = hourly.ReferenceRPC
		}
		if opts.NodeID == "" {
			opts.NodeID, opts.InventoryError = hourly.NodeID, hourly.InventoryError
		}
		opts.PrivateCapacity = hourly.PrivateCapacity && opts.CapacityURL == ""
	}
	if verbNodes != nil {
		if opts.CapacityURL == "" {
			opts.CapacityURL, _ = capacity.RegistryURL(env)
		}
		env[config.NodeEnv] = verbNodes.Node()
	}
	// The two probes run before the one-at-a-time lock, as miner_selftest.py::main runs them: a reading of the
	// container, not a self-test.
	if *judgeRole || *judgeMemory {
		if runner, err := chaincli.NewRunner(); err == nil {
			chaincli.Use(runner)
		}
		if *judgeRole {
			return selftest.JudgeRoleProbe(os.Stdout, opts, env, *procRoot)
		}
		return selftest.JudgeMemoryProbe(os.Stdout, opts, env)
	}
	if *only != "\x00" {
		set, err := selftest.ParseOnly(*only)
		if err != nil {
			return refuse(err.Error())
		}
		opts.Only = set
	}
	lock, release := selftest.OneAtATime(env, *keydir)
	defer release()
	if lock == selftest.Busy {
		msg := "another self-test is already running in this container"
		if *host {
			msg = "DENDRA_SELFTEST_BUSY " + msg
		} else {
			msg += ". Only one check can run at a time. Wait for the scheduled check to finish and run " + hostcmd.Miner("selftest --quick") + " to check again."
		}
		fmt.Println(msg)
		return exitRefused
	}
	if runner, err := chaincli.NewRunner(); err == nil {
		chaincli.Use(runner)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report := selftest.Run(ctx, opts, env)
	report.Retarget(*compose)
	switch {
	case *asJSON:
		b, _ := json.Marshal(report)
		fmt.Println(string(b))
	case *host:
		report.WriteHost(os.Stdout)
	default:
		who, source := report.MinerID, report.IdentitySource
		if who == "" {
			who = "?"
		}
		if source == "" {
			source = "identity unknown"
		}
		fmt.Printf("== Dendra miner self-test: %s (%s) ==\n", who, source)
		for _, line := range report.TextLines() {
			fmt.Println(line)
		}
		if report.RC != selftest.ExitOK {
			fmt.Fprintln(os.Stderr, "A service may still be starting. Check "+hostcmd.Docker("ps -a")+" on the host. After the fixes above, run "+hostcmd.Miner("selftest")+" again and check that each required test passes.")
		}
	}
	return report.RC
}

func settingsSelftestEnv(e selftest.Env, opts selftest.Options, s *config.Settings) {
	defaults := map[string]string{"OLLAMA_ENDPOINT": s.Engine, "DENDRA_JUDGE_ENDPOINT": s.JudgeEngine,
		"DENDRA_MINER_OWNER": s.Owner, "DENDRA_EMBED_MODE": deployedEmbedMode, "DENDRA_EMBED_API_MODEL": deployedEmbedModel}
	if len(s.Models) != 0 {
		defaults["OLLAMA_MODEL"] = s.Models[0]
	}
	if s.CPUJudgeOnly() {
		defaults["DENDRA_JUDGE_MODEL_ID"] = judgerole.DefaultModel
	}
	for k, v := range defaults {
		if _, ok := e[k]; !ok {
			e[k] = v
		}
	}
	if _, ok := e["DENDRA_MINER_JUDGE"]; ok {
		return
	}
	role := judgerole.Role(s.Judge)
	if s.Judge == "auto" {
		role = judgerole.Unread
		id := capacity.Identity(opts.Keydir, opts.ID)
		if safeKey.MatchString(id) {
			rec, _ := judgerole.ReadRecord(judgerole.RecordPath(opts.StatusPath, id))
			switch rec {
			case judgerole.RecordOn:
				role = judgerole.On
			case judgerole.RecordOff:
				role = judgerole.Off
			}
		}
	}
	setSelftestRole(e, role)
}

func setSelftestRole(e selftest.Env, role judgerole.Role) {
	switch role {
	case judgerole.On:
		e["DENDRA_MINER_JUDGE"] = "1"
	case judgerole.Off:
		e["DENDRA_MINER_JUDGE"] = "0"
	default:
		e["DENDRA_MINER_JUDGE"] = "?"
	}
}

// kitCLI prints this kit against the network's (miner.py::kit_status, kit_banner) and the floor the
// published policy holds it to (modea/kit_floor.py), as the health task publishes them in the kit block.
func kitCLI(url, infoFile string, nowUnix int64) int {
	now := time.Now()
	if nowUnix != 0 {
		now = time.Unix(nowUnix, 0)
	}
	fetch := kit.Fetch
	if infoFile != "" {
		fetch = func(string) (string, error) {
			b, err := os.ReadFile(infoFile)
			return strings.ToValidUTF8(string(b), string(rune(0xfffd))), err
		}
	}
	mine := kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))
	st := kit.StatusOf(mine, url, fetch, now)
	out := map[string]any{"status": st, "banner": kit.Banner(st, os.Getenv("DENDRA_KIT_UPDATE")), "floor": kit.Floor(st, now)}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	if st.Behind == nil {
		return exitUnproven
	}
	return exitStopped
}
