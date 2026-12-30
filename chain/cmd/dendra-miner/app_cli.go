//go:build linux

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/minerapp"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func init() {
	verbsWithoutNetwork["app-notice"] = true
	verbs["app-notice"] = func(args []string) int {
		if len(args) != 1 {
			return exitRefused
		}
		return minerapp.ForwardNotice(args[0], os.Stdin)
	}
	verbsWithoutNetwork["app"] = true
	verbs["app"] = appCLI
	verbsWithoutNetwork["app-monitor"] = true
	verbs["app-monitor"] = monitorCLI
	for _, verb := range []string{"app-sample", "app-releases"} {
		verbsWithoutNetwork[verb] = true
		verbs[verb] = func(args []string) int {
			raw, err := os.ReadFile(status.DefaultPath)
			if err != nil {
				return exitUnproven
			}
			var doc map[string]any
			if verb == "app-sample" && len(args) > 0 && len(args) <= 128 {
				doc = minerapp.SampleIncome(raw, args)
			} else if verb == "app-releases" && len(args) == 0 {
				doc = minerapp.Releases(raw)
			} else {
				return exitRefused
			}
			if doc == nil || json.NewEncoder(os.Stdout).Encode(doc) != nil {
				return exitUnproven
			}
			return exitStopped
		}
	}
	verbsWithoutNetwork["app-peers"] = true
	verbs["app-peers"] = func(args []string) int {
		if len(args) != 0 {
			return exitRefused
		}
		if err := minerapp.WritePeerCounts(os.Stdout); err != nil {
			return exitUnproven
		}
		return exitStopped
	}

	verbsWithoutNetwork["app-held"] = true
	verbs["app-held"] = func(args []string) int {
		if len(args) != 3 {
			return exitRefused
		}
		n, err := minerapp.HeldFee(args[0], args[1], args[2], jobstypes.HeldFeeKey.Bytes())
		if err != nil {
			return exitUnproven
		}
		if json.NewEncoder(os.Stdout).Encode(map[string]uint64{"amount": n}) != nil {
			return exitFailed
		}
		return exitStopped
	}
}
func appCLI(args []string) int {
	f := flag.NewFlagSet("dendra-miner app", flag.ContinueOnError)
	dir := f.String("installation", "", "mainnet chain directory on this host")
	listen := f.String("listen", "", "private interface or loopback address")
	judgeWorker := f.Bool("judge-worker", false, "process a queued judge switch")
	if f.Parse(args) != nil || *dir == "" || f.NArg() != 0 || (*judgeWorker && *listen != "") {
		return exitRefused
	}
	if *judgeWorker {
		if err := minerapp.RunJudge(*dir); err != nil {
			fmt.Fprintln(os.Stderr, "Judge worker:", err)
			return exitFailed
		}
		return exitStopped
	}
	if err := minerapp.Serve(*dir, *listen); err != nil {
		fmt.Fprintln(os.Stderr, "Miner app:", err)
		return exitFailed
	}
	return exitStopped
}

// Read the engine from inside the verified miner. Only the two services in
// the kit are eligible. No request parameter can supply an endpoint.
func monitorCLI(args []string) int {
	if len(args) != 0 {
		return exitRefused
	}
	var hourly json.RawMessage
	if raw, err := os.ReadFile(hourlyHealthPath(status.DefaultPath)); err == nil && json.Valid(raw) {
		hourly = raw
	}
	var loaded []string
	var role string
	s, err := config.Load(config.DefaultPath)
	if err == nil {
		role = registrationRole(s)
	}
	if err == nil && (s.Engine == "http://ollama:11434" || s.Engine == "http://ollama-cpu:11434") {
		ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		defer cancel()
		var doc struct{ Models []struct{ Name string } }
		if telemetry.ReadJSON(ctx, s.Engine, "/api/ps", &doc) == nil && doc.Models != nil && len(doc.Models) <= 64 {
			loaded = make([]string, len(doc.Models))
			for k, m := range doc.Models {
				loaded[k] = m.Name
			}
		}
	}
	doc := map[string]any{"schema": 1, "hourly": hourly, "loaded": loaded, "role": role}
	if notice := cardMemoryNotice(); notice.Message != "" {
		doc["card_memory"] = notice.Message
	}
	if budget := diskBudget(); budget != nil {
		doc["local_node_budget"] = budget
	}
	if d, err := readMinerStatus(status.DefaultPath); err == nil {
		doc["status"] = d
		raw, _ := json.Marshal(d)
		minerapp.MonitorStake(doc, raw, role)
	}
	if json.NewEncoder(os.Stdout).Encode(doc) != nil {
		return exitFailed
	}
	return exitStopped
}
