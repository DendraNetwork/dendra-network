package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
)

// openReveal opens the reveal worker of one identity, as reveal_worker.py::main does before its loop: the
// X25519 key is opened with the keyring's passphrase and never sealed again from here.
func openReveal(id, relayURL, dir string, epochBlocks uint64, noMarker bool, poll float64) (*reveal.Worker, error) {
	if _, err := os.Stat(filepath.Join(dir, id+".sk")); err != nil {
		return nil, fmt.Errorf("X25519 key %s is missing", filepath.Join(dir, id+".sk"))
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return nil, err
	}
	chaincli.Use(runner)
	c, sk, err := openJudgeIdentity(id, dir)
	if err != nil {
		return nil, err
	}
	o, _, err := command(c.input(), append([]string{"keys", "show", id, "-a"}, c.keyFlags()...)...)
	address := strings.TrimSpace(o)
	if err != nil || !regexp.MustCompile(`^dendra1[0-9a-z]+$`).MatchString(address) {
		clear(sk)
		return nil, fmt.Errorf("signing identity %s unreadable", id)
	}
	ch := c.Chain
	w := &reveal.Worker{ID: id, SK: sk, Chain: &ch, Relay: &relay.Client{URL: strings.TrimRight(relayURL, "/"), ID: id},
		Signer: &relay.Signer{Chain: &ch, Address: address, Dir: dir}, EpochBlocks: epochBlocks, NoMarker: noMarker,
		Poll: poll, Log: os.Stdout, Kit: kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))}
	// The marker names the judge in force with its registered weights and configuration (models.MarkerJudge):
	// the chain refuses a marker that names another model once the registry is enforced. Model and Endpoint keep
	// the served model's weights reading of reveal_worker.py::main, which the marker no longer names.
	w.Anchor = &reveal.ModelAnchor{Model: os.Getenv("DENDRA_MODEL_ID"), Endpoint: os.Getenv("OLLAMA_ENDPOINT"),
		Judge: func() (string, string, string, error) { return models.MarkerJudge(&ch) }}
	if !noMarker {
		w.Anchor.Refresh()
	}
	return w, nil
}

func revealCLI(args []string) int {
	if code, refused := rootRefusal("reveal"); refused {
		return code
	}
	flags := flag.NewFlagSet("dendra-miner reveal", flag.ContinueOnError)
	id := flags.String("id", "", "registered miner, the primary")
	relayURL := flags.String("relay", "", "relay URL")
	dir := flags.String("keydir", "", "existing miner keys directory")
	poll := flags.Float64("poll", 4, "seconds between rounds")
	once := flags.Bool("once", false, "run one round")
	passes := flags.Int("passes", 0, "number of rounds, or zero to keep running")
	epoch := flags.Int("epoch-blocks", reveal.EpochBlocksDefault, "blocks per reveal-marker epoch")
	noMarker := flags.Bool("no-marker", false, "anchor no marker")
	// The back-off of an unsealed job follows --poll; --pause only sets the sleep between rounds, so a
	// bench can run several rounds at once without shortening any back-off.
	pause := flags.Float64("pause", -1, "seconds between rounds (default: --poll)")
	// G127: the deliveries and the jobs owed to a marker, kept across a restart; `run` always keeps one, in the
	// data volume. Without it the worker keeps them in memory, as reveal_worker.py does.
	state := flags.String("state", "", "reveal state file, kept across restarts (default: none)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitStopped
		}
		return exitRefused
	}
	if !safeKey.MatchString(*id) || *relayURL == "" || *dir == "" || flags.NArg() != 0 || *passes < 0 || *epoch <= 0 ||
		*poll < 0 || math.IsInf(*poll, 0) || math.IsNaN(*poll) {
		fmt.Fprintln(os.Stderr, "invalid reveal arguments")
		return exitRefused
	}
	if *once {
		*passes = 1
	}
	if *pause < 0 || math.IsNaN(*pause) || math.IsInf(*pause, 0) {
		*pause = *poll
	}
	w, err := openReveal(*id, *relayURL, *dir, uint64(*epoch), *noMarker, *poll)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reveal startup:", err)
		return exitUnproven
	}
	defer clear(w.SK)
	w.StatePath = *state
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	for pass := 1; ; pass++ {
		w.Pass(time.Now())
		if *passes != 0 && pass >= *passes {
			return exitStopped
		}
		select {
		case <-stop:
			return exitStopped
		case <-time.After(time.Duration(*pause * float64(time.Second))):
		}
	}
}
