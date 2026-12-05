package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	f := flag.NewFlagSet("dendra-observer", flag.ContinueOnError)
	dir := f.String("state", "/data/observer", "private queue and signing key directory")
	network := f.String("network", os.Getenv("DENDRA_TELEMETRY_NETWORK"), "chain ID")
	genesis := f.String("genesis", os.Getenv("DENDRA_TELEMETRY_GENESIS"), "trusted genesis SHA-256")
	target := f.String("endpoint", os.Getenv("DENDRA_TELEMETRY_ENDPOINT"), "HTTPS hardware report endpoint")
	local := f.String("rpc", env("DENDRA_OBSERVER_RPC", "http://127.0.0.1:26657"), "local CometBFT RPC")
	ref := f.String("reference", os.Getenv("DENDRA_OBSERVER_REFERENCE"), "independent CometBFT RPC")
	rest := f.String("rest", env("DENDRA_OBSERVER_REST", "http://127.0.0.1:1317"), "local node REST endpoint")
	socket := f.String("socket", os.Getenv("DENDRA_OBSERVER_SOCKET"), "private Unix socket to send through")
	forward := f.Bool("forward", false, "forward signed reports from the private Unix socket")
	identity := f.Bool("enrollment", false, "write the public enrollment document and exit")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected observer arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *forward {
		return forwardReports(ctx, *socket, *target)
	}
	scope := telemetry.Scope{Network: *network, Genesis: *genesis}
	if !scope.Valid() {
		return errors.New("observer needs a chain ID and a trusted genesis digest")
	}
	state, err := telemetry.OpenQueue(scope.StateDir(*dir), telemetry.Node)
	if err != nil {
		return errors.New("observer could not open its private queue")
	}
	defer state.Close()
	if *identity {
		return json.NewEncoder(os.Stdout).Encode(state.Enrollment(scope))
	}
	if !telemetry.LocalNode(*local, *ref) || (*rest != "" && !telemetry.LocalNode(*rest, "")) ||
		(*ref != "" && !telemetry.Destination(*ref)) || !telemetry.Destination(*target) {
		return errors.New("observer needs a local node and trusted reporting and reference endpoints")
	}
	reader := &telemetry.NodeReader{Scope: scope, Local: *local, Reference: *ref, REST: *rest}
	collect := func(ctx context.Context, k telemetry.Kind) telemetry.Payload {
		probe := telemetry.ReadSnapshot("/data/hw", time.Now())
		if k != telemetry.Inventory {
			readings := reader.Read(ctx, time.Now())
			if k == telemetry.Measurements {
				readings.Metrics = append(readings.Metrics, probe.Metrics...)
			}
			return readings
		}
		h := telemetry.BasicHardware("/")
		if probe.Inventory != nil {
			h = *probe.Inventory
		}
		reader.Versions(ctx, &h)
		return telemetry.Payload{Inventory: &h}
	}
	a := telemetry.Agent{Scope: scope, Queue: state, Endpoint: *target, Socket: *socket, Collect: collect, Log: func(s string) { fmt.Println(s) }}
	a.Run(ctx)
	return nil
}

func env(key, defaultValue string) string {
	if s := os.Getenv(key); s != "" {
		return s
	}
	return defaultValue
}
