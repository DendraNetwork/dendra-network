package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func init() { verbs["observe-node"] = observeCLI }

func observeCLI(args []string) int {
	f := flag.NewFlagSet("dendra-miner observe-node", flag.ContinueOnError)
	network := f.String("network", "", "name of the signed network declaration")
	nets := f.String("networks", config.NetworkDir, "directory of signed network declarations")
	state := f.String("state", "/data/observer", "private observer state")
	link := f.String("machine", machineLink, "shared machine and enrollment directory")
	if f.Parse(args) != nil || f.NArg() != 0 {
		return exitRefused
	}
	n, err := config.LoadNetwork(*nets, *network)
	if err != nil {
		fmt.Fprintln(os.Stderr, "observer could not verify the network declaration")
		return exitRefused
	}
	scope, target, ok := telemetryTarget(n)
	if !ok {
		// The profile can accompany a network whose signed declaration has no collector.
		return exitStopped
	}
	q, err := telemetry.OpenSharedQueue(scope.StateDir(*state), scope.StateDir(*link), "node", telemetry.Node)
	if err != nil {
		fmt.Fprintln(os.Stderr, "observer queue could not be opened")
		return exitFailed
	}
	defer q.Close()
	if err := writeTelemetryJSON(filepath.Join(scope.StateDir(*link), "node-enrollment.json"), q.Enrollment(scope)); err != nil {
		fmt.Fprintln(os.Stderr, "observer enrollment could not be written")
		return exitFailed
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reader := &telemetry.NodeReader{Scope: scope, Local: "http://127.0.0.1:26657", Reference: n.Node, REST: "http://127.0.0.1:1317"}
	agent := &telemetry.Agent{Scope: scope, Queue: q, Endpoint: target, DeliveryStatus: telemetry.DeliveryStatus(*link), Collect: func(ctx context.Context, k telemetry.Kind) telemetry.Payload {
		probe := readTelemetryProbe(hwsend.DetailDirDefault, time.Now())
		if k != telemetry.Inventory {
			sample := reader.Read(ctx, time.Now())
			if k == telemetry.Measurements {
				for _, m := range probe.Metrics {
					if m.Source == "host" {
						sample.Metrics = append(sample.Metrics, m)
					}
				}
			}
			return sample
		}
		h := telemetry.BasicHardware("/")
		if probe.Inventory != nil {
			h = *probe.Inventory
		}
		reader.Versions(ctx, &h)
		return telemetry.Payload{Inventory: &h}
	}, Log: func(s string) { fmt.Println(s) }}
	if path := os.Getenv("DENDRA_NODE_PROGRESS"); path != "" {
		agent.NodeStatus = func() telemetry.Payload { return telemetry.ReadNodeProgress(path, time.Now()).Payload() }
	}
	agent.Run(ctx)
	return exitStopped
}
