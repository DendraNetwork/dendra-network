//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/modelfetch"
)

func init() {
	verbs["model-fetch"] = modelFetchCLI
	verbsWithoutNetwork["model-fetch"] = true
}

func modelFetchCLI(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runModelFetch(ctx, args, "/model-import", os.Stderr)
}

func runModelFetch(ctx context.Context, args []string, mount string, log io.Writer) int {
	if len(args) < 5 {
		fmt.Fprintln(log, "model-fetch takes the model store, the pinned tag, the weights digest, the index digest and the manifest blob digests")
		return exitRefused
	}
	importDir := ""
	if source := os.Getenv("DENDRA_MODEL_IMPORT"); source != "" {
		info, err := os.Stat(mount)
		if err != nil {
			fmt.Fprintln(log, modelfetch.ImportUnavailable(source, err))
		} else if !info.IsDir() {
			fmt.Fprintln(log, modelfetch.ImportUnavailable(source, fmt.Errorf("%s is not a directory", mount)))
		} else {
			importDir = mount
		}
	}
	err := modelfetch.Install(ctx, args[0], importDir, os.Getenv("DENDRA_MODEL_MIRRORS"), args[1], args[2], args[3], args[4:], log)
	if err != nil {
		fmt.Fprintln(log, "model-fetch:", err)
		return exitRefused
	}
	return 0
}
