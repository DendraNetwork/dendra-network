package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func init() { verbs["inventory"] = inventoryCLI }

func refreshCapacity(scope telemetry.Scope, keys, model string) error {
	p := readTelemetryProbe(os.Getenv(hwsend.DetailDirEnv), time.Now())
	machine, err := telemetry.MachineID(telemetryMachineDir(scope, keys))
	if err != nil {
		return err
	}
	return writeCapacityInventory(keys, machine, model, p.Inventory)
}

func inventoryCLI(args []string) int {
	f := flag.NewFlagSet("inventory", flag.ContinueOnError)
	network := f.String("network", "", "name of the signed network declaration")
	keys := f.String("keydir", "/data/keys", "capacity inventory directory")
	pod := f.Bool("cloud", false, "use the legacy cloud compatibility mode")
	once := f.Bool("once", false, "write capacity from the reader's latest snapshot and exit")
	if f.Parse(args) != nil || f.NArg() != 0 {
		return exitRefused
	}
	var n *config.Network
	var err error
	if *pod {
		// The packaged pod pins its chain's genesis before it starts a worker.
		// This is the private testnet destination used by the pod's hardware sender.
		n = &config.Network{ChainID: "dendra-testnet", GenesisSHA256: os.Getenv("DENDRA_POD_GENESIS"), HWReportURL: "https://testnet-api.dendranetwork.com/hw-report"}
	} else {
		n, err = config.LoadNetwork(config.NetworkDir, *network)
		if err != nil {
			fmt.Fprintln(os.Stderr, "inventory could not verify the network declaration")
			return exitRefused
		}
	}
	scope, _, on := telemetryTarget(n)
	if !on {
		if *pod {
			return exitUnproven
		}
		return exitStopped
	}
	model := os.Getenv("DENDRA_MODEL_ID")
	if err = refreshCapacity(scope, *keys, model); err != nil {
		fmt.Fprintln(os.Stderr, "capacity inventory could not be written")
		return exitFailed
	}
	if !*pod || *once {
		return exitStopped
	}
	if runner, err := chaincli.NewRunner(); err == nil {
		chaincli.Use(runner)
	}
	sign := hwsendSign(*keys)
	proof := func(kind string, body []byte) (map[string]string, error) {
		return sign(body, capacity.Identity(*keys, os.Getenv("DENDRA_SIGN_KEY")), kind, 0, os.Getenv("DENDRA_NODE"))
	}
	q := processProbe{endpoint: "http://127.0.0.1:11434", model: model, source: "pod_settings", chainRPC: os.Getenv("DENDRA_NODE"),
		samples: new(telemetry.Samples), version: kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile)), cloud: true, cardEngine: true}
	collect := func(ctx context.Context, k telemetry.Kind) telemetry.Payload {
		if k == telemetry.Inventory {
			if err := refreshCapacity(scope, *keys, model); err != nil {
				fmt.Fprintln(os.Stderr, "capacity inventory refresh failed")
			}
		}
		return q.collect(ctx, k)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runTelemetry(ctx, n, *keys, "miner", telemetry.Miner, proof, collect, func(s string) { fmt.Println(s) })
	return exitStopped
}
