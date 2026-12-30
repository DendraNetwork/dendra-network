package main

import (
	"fmt"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() { verbs["judge-check"] = judgeCheckCLI }

// The host probes before starting the large download and again after the
// initializer has verified the pinned layers. Only the second pass asks Ollama.
func judgeCheckCLI(args []string) int {
	c := chain{chaincli.Chain{Node: os.Getenv(config.NodeEnv)}}
	if len(args) == 1 && args[0] == "seated" {
		doc, err := status.Read(status.DefaultPath)
		if err != nil {
			return exitRefused
		}
		id := wire.Text(docBlock(doc, "identity")["id"])
		if !safeKey.MatchString(id) {
			return exitRefused
		}
		rec, _ := judgerole.ReadRecord(judgerole.RecordPath(status.DefaultPath, id))
		if rec != judgerole.RecordOn {
			return exitRefused
		}
		state, _, _ := judgeseat.ReadDeclaration(runAnswer, &presence.KitCLI{Run: runAnswer}, c.NodeFlags(), id)
		if state != judgeseat.Declared {
			return exitRefused
		}
		return 0
	}
	if len(args) == 1 && args[0] == "withdraw" {
		if err := withdrawJudge(&c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitRefused
		}
		return 0
	}
	endpoint := ""
	node := false
	switch {
	case len(args) == 2 && args[0] == "ram" && (args[1] == "on" || args[1] == "off"):
		node = args[1] == "on"
	case len(args) == 1 && args[0] == "model":
		endpoint = verbSettings.JudgeEngine
		if endpoint != config.Defaults["judge_engine"] {
			return exitRefused
		}
	default:
		return exitRefused
	}
	probe := switchModelReady(func() (string, string, error) { return c.judgeModel("") }, judgeseat.EngineReady)
	err := checkJudgeSwitch(judgerole.MemTotalMB("/"), os.Getenv, node, verbSettings.Network, endpoint, probe)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitRefused
	}
	return 0
}

func checkJudgeSwitch(ram *int64, get func(string) string, node bool, network, endpoint string, ready func(string, string) (bool, string)) error {
	if err := judgerole.CheckRAMFloor(get); err != nil {
		return err
	}
	if gate, why := judgerole.ReadGate(ram, get); gate != judgerole.GateTrue {
		return fmt.Errorf("%s", why)
	}
	// The installer applies the combined node and judge floor outside mainnet.
	if network != "mainnet" && node && *ram < 29*1024 {
		return fmt.Errorf("the local node and the judge together need 29 GiB of system memory")
	}
	if endpoint != "" {
		model := get(judgerole.ModelEnv)
		if model == "" {
			model = judgerole.DefaultModel
		}
		if ok, why := ready(endpoint, model); !ok {
			return fmt.Errorf("%s", why)
		}
	}
	return nil
}

func switchModelReady(read func() (string, string, error), engine func(string, string) (bool, string)) func(string, string) (bool, string) {
	return func(endpoint, model string) (bool, string) {
		registered, source, err := read()
		if err != nil {
			return false, fmt.Sprintf("read current judge model: %v", err)
		}
		if source != "chain" || registered != model {
			return false, fmt.Sprintf("the model registry must name %s before this judge can serve", model)
		}
		return engine(endpoint, model)
	}
}
