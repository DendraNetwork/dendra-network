package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher/podtool"
)

func init() {
	verbs["searcher"] = func(args []string) int { return searcherCLI(args, os.Stdout, os.Stderr) }
	verbs["search-door"] = func(args []string) int { return searchDoorCLI(args, os.Stdout, os.Stderr) }
	verbs[podtool.Verb] = func(args []string) int {
		return untilStopped(os.Stderr, podtool.Verb, func(ctx context.Context) error { return podtool.Run(ctx, args, os.Stderr) })
	}
	verbs[podtool.PodVerb] = func(args []string) int {
		return untilStopped(os.Stderr, podtool.PodVerb, func(ctx context.Context) error {
			return podtool.Pod(ctx, args, os.Stdin, os.Stderr, searchable)
		})
	}
	for _, name := range []string{"searcher", "search-door", podtool.Verb, podtool.PodVerb} {
		verbsWithoutNetwork[name] = true
	}
}

// The folders of the web search in the image (docker/Dockerfile.miner-go). Each is a volume that one program writes and the
// others mount read-only (deploy/mainnet-miner/docker-compose.yml).
const (
	searchAskSocket     = "/data/search/ask/ask.sock"
	searchOpenSocket    = "/data/search/open/door.sock"
	searchLeaseSocket   = "/data/search/lease/lease.sock"
	searchEnginesSocket = "/data/search/engines/door.sock"
	searchToolSocket    = "/data/search/tool/ask.sock"
	searchStateFolder   = "/data/search/state"
)

// searcherCLI runs the program that searches for every miner of the machine, in a container without network. With "status" it
// prints how the search goes, as JSON, with "receipts" what left the machine in the last 90 days, and with "models" which models
// may search. No line it prints holds a word of a query.
func searcherCLI(args []string, out, diagnostic io.Writer) int {
	if len(args) > 0 && args[0] == "models" {
		return searchModelsCLI(args[1:], out, diagnostic)
	}
	what := ""
	if len(args) > 0 && (args[0] == "status" || args[0] == "receipts") {
		what, args = args[0], args[1:]
	}
	f := flag.NewFlagSet("searcher", flag.ContinueOnError)
	f.SetOutput(diagnostic)
	o := searcher.Options{}
	f.StringVar(&o.Ask, "ask", searchAskSocket, "the socket the miners ask")
	f.StringVar(&o.Door, "door", searchOpenSocket, "the socket of the search door")
	f.StringVar(&o.Lease, "lease", searchLeaseSocket, "the socket of the search door that opens a web engine")
	f.StringVar(&o.Tool, "tool", searchToolSocket, "the socket of the search tool")
	f.StringVar(&o.State, "state", searchStateFolder, "the folder of the counts and of the receipts")
	f.IntVar(&o.Cards, "cards", 1, "cards of this machine")
	f.IntVar(&o.Machines, "machines", 0, "machines that share this internet address, 0 when the miner did not say")
	f.BoolVar(&o.Pod, "pod", false, "this is a rented machine")
	f.Usage = func() {
		fmt.Fprintln(diagnostic, "usage: dendra-miner searcher [status | receipts | models <model>...] [options]")
		f.PrintDefaults()
		fmt.Fprint(diagnostic, "\n", searcher.PlacesLicense)
	}
	if err := f.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return exitRefused
	}
	if f.NArg() != 0 {
		fmt.Fprintf(diagnostic, "searcher takes no argument beside its options, status and receipts, and was given %d: remove them\n", f.NArg())
		return exitRefused
	}
	switch what {
	case "status":
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		st, err := searcher.AskStatus(ctx, o.Ask)
		if err != nil {
			fmt.Fprintln(diagnostic, "the searcher does not answer:", err)
			return exitUnproven
		}
		e := json.NewEncoder(out)
		e.SetIndent("", "  ")
		if e.Encode(st) != nil || st.Error != "" {
			return exitUnproven
		}
		return 0
	case "receipts":
		if err := searcher.Receipts(o.State, out); err != nil {
			fmt.Fprintln(diagnostic, "the receipts cannot be read:", err)
			return exitUnproven
		}
		return 0
	}
	return untilStopped(diagnostic, "searcher", func(ctx context.Context) error { return searcher.Run(ctx, o, out) })
}

// searchDoorCLI runs the only program of the web search that has a network.
func searchDoorCLI(args []string, out, diagnostic io.Writer) int {
	f := flag.NewFlagSet("search-door", flag.ContinueOnError)
	f.SetOutput(diagnostic)
	p := searchdoor.Paths{}
	f.StringVar(&p.Open, "open", searchOpenSocket, "the socket to the open sources, for the searcher")
	f.StringVar(&p.Lease, "lease", searchLeaseSocket, "the socket that opens one search engine, for the searcher")
	f.StringVar(&p.Engines, "engines", searchEnginesSocket, "the socket to that engine, for the search tool")
	if err := f.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return exitRefused
	}
	if f.NArg() != 0 {
		fmt.Fprintf(diagnostic, "search-door takes no argument beside its options, and was given %d: remove them\n", f.NArg())
		return exitRefused
	}
	return untilStopped(diagnostic, "search-door", func(ctx context.Context) error { return searchdoor.Run(ctx, p, out) })
}

func untilStopped(diagnostic io.Writer, name string, run func(context.Context) error) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintf(diagnostic, "%s did not start or stopped: %v\n", name, err)
		return exitUnproven
	}
	return 0
}
