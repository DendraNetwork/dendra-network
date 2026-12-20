package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

var safeKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func env(name, fallback string) string { return config.Env(name, fallback) }

// verbs holds the verbs a later step registers from its own file (func init), so that two steps written in
// parallel never edit the same lines of main.go.
var verbs = map[string]func([]string) int{}

// verbsWithoutNetwork are the verbs that read no declared network: `run` and `exit` resolve their own from their flags
// (run_verb.go::runCLI), `status` and `reading` read the state document and the judge state only, and
// `probe` runs in the hw-reader container, which has neither a settings file nor a network; `fit` reads the
// cards and the model registry (through --node or DENDRA_NODE, never the declared network), or a catalog file the
// operator names; `tune` reads the cards and the local engine, never the network, and signs nothing.
var verbsWithoutNetwork = map[string]bool{"run": true, "exit": true, "status": true, "reading": true, "inventory": true, "node-disk-usage": true, "probe": true, "fit": true, "tune": true, "observe-node": true}

// The settings file and the network declarations a verb started on its own reads; variables so that a test
// can point them at a fabricated tree.
var settingsForVerbs, networksForVerbs = config.DefaultPath, config.NetworkDir

var verbSettings *config.Settings
var verbNodes *chaincli.NodeChoice
var verbDeclaration *config.Network

// applyNetwork sets, for every other verb, the environment its readers take the network from, out of the
// declaration the settings file names (config.NetworkEnv): a `docker exec` of `keys` or `selftest` in the
// image then signs for, and checks, the declared chain, never one the environment alone names.
func applyNetwork(verb string) error {
	if verbsWithoutNetwork[verb] {
		return nil
	}
	network, err := config.ResolveVerbNetwork(settingsForVerbs, networksForVerbs, os.Getenv)
	if err != nil {
		return err
	}
	if network.DeclaredRelay != "" && networksForVerbs == config.NetworkDir {
		if err := relay.ConfigureToken(relay.TokenFile, network.DeclaredRelay); err != nil {
			return err
		}
	}
	for k, v := range network.Env {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	verbSettings = network.Settings
	verbDeclaration = network.Declaration
	verbNodes = minerNodes(os.Getenv(config.NodeEnv), network.LocalNode, os.Getenv(config.ChainIDEnv), nil)
	chaincli.Choose(verbNodes)
	return nil
}

func main() {
	if os.Getenv("DENDRA_RELAY_TOKEN") != "" {
		fmt.Fprintln(os.Stderr, "refused: DENDRA_RELAY_TOKEN is set; mount a private relay-token file in the kit secrets directory")
		os.Exit(exitRefused)
	}
	verb := ""
	if len(os.Args) > 1 {
		verb = os.Args[1]
	}
	if err := applyNetwork(verb); err != nil {
		fmt.Fprintln(os.Stderr, "refused: network:", err)
		os.Exit(exitRefused)
	}
	if len(os.Args) > 1 {
		if run, ok := verbs[os.Args[1]]; ok {
			os.Exit(run(os.Args[2:]))
		}
		switch verb := os.Args[1]; verb {
		case "judge":
			os.Exit(judgeCLI(os.Args[2:]))
		case "run":
			os.Exit(runCLI(os.Args[2:]))
		case "status":
			os.Exit(statusCLI(os.Args[2:]))
		case "reveal":
			os.Exit(revealCLI(os.Args[2:]))
		default:
			if step, later := laterVerbs[verb]; later {
				fmt.Fprintf(os.Stderr, "%s is not in this version yet: %s\n", verb, step)
				os.Exit(exitUnproven)
			}
		}
	}
	// Without a verb, the flags of port steps 1 and 2: the equivalence benches drive the daemon so.
	id := flag.String("id", "", "registered miner identifier")
	relay := flag.String("relay", "", "relay URL")
	dir := flag.String("keydir", "", "existing miner keys directory")
	backend := flag.String("backend", "ollama", "ollama or mock")
	poll := flag.Float64("poll", 3, "seconds between passes")
	once := flag.Bool("once", false, "run one pass")
	flag.Parse()
	if *id == "" || *relay == "" || *dir == "" || !safeKey.MatchString(*id) || *poll <= 0 {
		fmt.Fprintln(os.Stderr, "--id, --relay, --keydir and a positive --poll are required")
		os.Exit(2)
	}
	if !strings.HasPrefix(*id, "dm1") {
		for _, name := range []string{"resolved-identity", "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"} {
			if b, err := os.ReadFile(*dir + "/" + name); err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), "dm1") {
				*id = strings.TrimSpace(string(b))
				break
			}
		}
	}
	if !safeKey.MatchString(*id) {
		fmt.Fprintln(os.Stderr, "invalid resolved identity")
		os.Exit(2)
	}
	service, err := beginMinerRun(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "miner startup:", err)
		os.Exit(exitRefused)
	}
	defer service.release()
	m, err := openMiner(*id, *relay, *dir, *backend)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer clear(m.sk)
	defer clear(m.vsk)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	for {
		if err := m.pass(); err != nil {
			fmt.Fprintln(os.Stderr, "miner pass:", err)
		}
		if *once {
			return
		}
		select {
		case <-stop:
			service.acknowledgeStop()
			return
		case <-time.After(time.Duration(*poll * float64(time.Second))):
		}
	}
}
