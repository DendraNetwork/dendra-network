package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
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
	f.Bool("once", false, "write one capacity snapshot and exit")
	if f.Parse(args) != nil || f.NArg() != 0 {
		return exitRefused
	}
	n, err := config.LoadNetwork(config.NetworkDir, *network)
	if err != nil {
		fmt.Fprintln(os.Stderr, "inventory could not verify the network declaration")
		return exitRefused
	}
	scope, _, on := telemetryTarget(n)
	if !on {
		return exitStopped
	}
	model := os.Getenv("DENDRA_MODEL_ID")
	if err = refreshCapacity(scope, *keys, model); err != nil {
		fmt.Fprintln(os.Stderr, "capacity inventory could not be written")
		return exitFailed
	}
	return exitStopped
}
