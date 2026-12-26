package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

func judgeCLI(args []string) int {
	if code, refused := rootRefusal("judge"); refused {
		return code
	}
	flags := flag.NewFlagSet("dendra-miner judge", flag.ContinueOnError)
	id := flags.String("id", "", "registered miner acting as a juror")
	relay := flags.String("relay", "", "relay URL")
	dir := flags.String("keydir", "", "existing miner keys directory")
	defaultNetwork := "mainnet"
	if verbSettings != nil {
		defaultNetwork = verbSettings.Network
	}
	network := flags.String("network", defaultNetwork, "signed network declaration for telemetry")
	networks := flags.String("networks", networksForVerbs, "directory of the kit's network files")
	poll := flags.Float64("poll", 4, "seconds between passes")
	once := flags.Bool("once", false, "run one pass")
	passes := flags.Int("passes", 0, "number of passes, or zero to keep running")
	pause := flags.Float64("retry-pause", 60, "initial retry delay in seconds")
	abandon := flags.Float64("abandon-after", 0, "unreadable reveal horizon in seconds")
	grace := flags.Int("reveal-grace", 5, "reveal attempts before applying the absence policy")
	epoch := flags.Int("epoch-blocks", 600, "blocks per reveal-marker epoch")
	model := flags.String("model-id", "", "override the judge model")
	adjudicate := flags.Bool("adjudicate", false, "attempt adjudication after a verdict")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	validSeconds := func(n float64) bool { return n >= 0 && !math.IsInf(n, 0) }
	if !safeKey.MatchString(*id) || *relay == "" || *dir == "" || flags.NArg() != 0 || *passes < 0 ||
		*epoch <= 0 || !validSeconds(*poll) || !validSeconds(*pause) || !validSeconds(*abandon) {
		fmt.Fprintln(os.Stderr, "invalid judge arguments. Check --id, --relay and --keydir with "+hostcmd.Miner("judge --help")+". Durations and pass counts must be nonnegative and --epoch-blocks must be positive.")
		return 2
	}
	if *once {
		*passes = 1
	}
	w, err := openJudge(*id, *relay, *dir, judgeOptions{*model, *passes, *grace, *epoch, judgeDuration(*pause), judgeDuration(*abandon), *adjudicate})
	if err != nil {
		fmt.Fprintln(os.Stderr, "judge startup:", err)
		fmt.Fprintln(os.Stderr, "Check the original key mount and model settings. Run "+hostcmd.Miner("selftest --only C10,C11,C12")+" and check the judge results.")
		var usage judgeUsageError
		if errors.As(err, &usage) {
			return 2
		}
		return 3
	}
	defer w.close()
	if n, err := config.LoadNetwork(*networks, *network); err == nil {
		defer startJudgeTelemetry(context.Background(), n, w, func(s string) { fmt.Println(s) })()
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	var told adviceMemo
	for pass := 1; ; pass++ {
		if err := w.pass(); err != nil {
			fmt.Fprintln(os.Stderr, "judge pass:", err)
			told.tell(err, "Run "+hostcmd.Miner("selftest --only C10,C11,C12")+" to check the judge engine, role and memory.")
		} else {
			told.tell(nil, "")
		}
		if w.options.passes != 0 && pass >= w.options.passes {
			return 0
		}
		select {
		case <-stop:
			return 0
		case <-time.After(judgeDuration(*poll)):
		}
	}
}
