// Command dendra-genesis-models writes the records of the mainnet genesis model registry (step 4, G7).
//
// Each record is written from the decided tables of chain/app alone: the weights pins (decidedModelWeights and
// decidedServiceWeights: repository, revision, file, SHA-256), the prices and card classes (decidedModelPrices) and the
// other fields (decidedModelRecords). The measures file of step 0 (--measures, written by dendra-genesis-weights)
// gives the size and the merkle root of each file, and nothing else
// (app/genesis_mainnet_records.go::MainnetGenesisModels). Refused, nothing written: a missing measures file, an id
// measured and not decided, a decided id not measured, a SHA-256 other than the pin, a record the module would
// refuse, an output that exists. The output (--output, mode 0644) is the JSON array the input table of
// `dendrad genesis mainnet-build` carries as modelregistry_models (dendra_genesis_builder_table.py --models).
// It is its own binary for the reason dendra-genesis-weights is: a run of dendrad writes in its home first.
package main

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/app"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run is the command, its exit code returned: 0 written, 1 refused, 2 a usage error.
func run(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("dendra-genesis-models", flag.ContinueOnError)
	fs.SetOutput(out)
	measures := fs.String("measures", "", "the measures file of step 0")
	output := fs.String("output", "", "the models file written, which must not exist")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *measures == "" || *output == "" {
		fmt.Fprintln(out, "--measures and --output are required, and nothing else")
		return 2
	}
	data, n, err := app.WriteMainnetGenesisModels(*measures, *output)
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	fmt.Fprintf(out, "written: %s, %d records, sha256 %x\n", *output, n, sha256.Sum256(data))
	return 0
}
