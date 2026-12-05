//go:build linux

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/minerapp"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func init() {
	verbsWithoutNetwork["app"] = true
	verbs["app"] = appCLI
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
	listen := f.String("listen", "", "private interface IP (default: detected)")
	if f.Parse(args) != nil || *dir == "" || f.NArg() != 0 {
		return exitRefused
	}
	if err := minerapp.Serve(*dir, *listen); err != nil {
		fmt.Fprintln(os.Stderr, "Miner app:", err)
		return exitFailed
	}
	return exitStopped
}
