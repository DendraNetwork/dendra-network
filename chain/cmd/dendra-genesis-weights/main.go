// Command dendra-genesis-weights measures one decided weights file of the mainnet genesis, read on stdin.
//
// It reads on stdin, to its end, the weights file of one decided model of the mainnet genesis (--id, an id of
// app/genesis_mainnet_models.go::decidedModelWeights, the work models, or decidedServiceWeights, the judge and the
// embedder) and measures it in one pass that keeps only hashes: its SHA-256, its size and its merkle root (chunks of 1 MiB, x/modelregistry/types/merkle.go::WeightsMerkleRoot). The SHA-256 must
// be the pinned one, or nothing is written and the command fails: another file, or a download cut short. Then one
// line, {"id","sha256","size_bytes","merkle_root"}, is appended to the measures file (--measures, mode 0644, made if
// missing). An id already in that file is refused before any byte is read. Meant for a download piped in, one id at a
// time: the measures file is the one file it writes. It is its own binary and not a command of dendrad because every
// run of dendrad writes the client configuration in its home before reading a flag
// (cmd/dendrad/cmd/root.go::ProvideClientContext).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/app"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stderr))
}

// run is the command, its exit code returned: 0 measured and appended, 1 refused, 2 a usage error.
func run(args []string, in io.Reader, out io.Writer) int {
	fs := flag.NewFlagSet("dendra-genesis-weights", flag.ContinueOnError)
	fs.SetOutput(out)
	id := fs.String("id", "", "the decided model id whose weights file is read on stdin")
	path := fs.String("measures", "", "the measures file the line is appended to")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *id == "" || *path == "" {
		fmt.Fprintln(out, "--id and --measures are required, and nothing else")
		return 2
	}
	if err := app.CheckMainnetWeightsAppendable(*path, *id); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	m, err := app.MeasureMainnetWeights(*id, in)
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	if err := app.AppendMainnetWeightsMeasure(*path, m); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	fmt.Fprintf(out, "measured: %s sha256 %s size_bytes %s merkle_root %s, appended to %s\n", m.ID, m.Sha256, m.SizeBytes, m.MerkleRoot, *path)
	return 0
}
