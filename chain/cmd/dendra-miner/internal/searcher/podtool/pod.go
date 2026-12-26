package podtool

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// MinerUser is the user of the miner in the image of the pod (docker/cloud-start.sh).
const MinerUser = 65532

const (
	machinesMost = 1_000_000 // the searcher takes no more
	lineLongest  = 4096      // of the models that the pod names
	stateMax     = 128 << 20 // the receipts of 90 days, at the full pace, take about 85 MB
)

type podOptions struct {
	sources  bool // without the web engines
	machines int  // behind the internet address, or 0
	image    string
	root     string // the files of the search tool
	run      string // the folder of the sockets
	state    string // the counts and the receipts, on the volume
	models   string // those that may search, for the log
}

// Pod runs the search of a rented machine until ctx ends: the door, the searcher and the search tool. It reads one line first, the
// models of the pod, because the pod starts it before it has chosen them. Whatever stops the search is one sentence in the log and
// no error: the pod mines without it. able keeps, of some models, those that this image lets search.
func Pod(ctx context.Context, args []string, in io.Reader, out io.Writer, able func(models []string) []string) error {
	say := said{out}
	ctx, stop := withParent(ctx)
	defer stop()
	f := flag.NewFlagSet(PodVerb, flag.ContinueOnError)
	f.SetOutput(out)
	o := podOptions{}
	choice := f.String("choice", "on", "DENDRA_WEB_SEARCH of the pod: on, sources or off")
	machines := f.String("machines", "", "DENDRA_WEB_SEARCH_MACHINES of the pod: machines that share its internet address, empty when nobody said")
	f.StringVar(&o.image, "image", "", "the image that the files of the search tool come from, with its digest")
	f.StringVar(&o.root, "root", toolRoot, "the folder with the files of the search tool's image")
	f.StringVar(&o.run, "run", "/run/dendra-search", "the folder of the sockets")
	f.StringVar(&o.state, "state", "/workspace/dendra-mainnet-search", "the folder of the counts and of the receipts, on the volume")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("it takes no argument beside its options, and was given %d: remove them", f.NArg())
	}
	switch *choice {
	case "on":
	case "sources":
		o.sources = true
	case "off":
		fmt.Fprintln(say, "off, as DENDRA_WEB_SEARCH=off asks.")
		return nil
	default:
		fmt.Fprintf(say, "not started. DENDRA_WEB_SEARCH is %q, and it takes on, sources or off: correct it in the settings of the pod, then restart the pod. The miner runs without the search.\n", *choice)
		return nil
	}
	var err error
	if o.machines, err = strconv.Atoi(*machines); *machines != "" && (err != nil || o.machines < 1 || o.machines > machinesMost) {
		fmt.Fprintf(say, "not started. DENDRA_WEB_SEARCH_MACHINES is %q, and it takes the number of machines behind the internet address of this pod, from 1 to %d: correct it in the settings of the pod, then restart the pod. The miner runs without the search.\n", *machines, machinesMost)
		return nil
	}
	named := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(io.LimitReader(in, lineLongest)).ReadString('\n')
		named <- line
	}()
	var models []string
	select {
	case line := <-named:
		models = strings.Fields(line)
	case <-ctx.Done():
	}
	if len(models) == 0 {
		return nil // the pod stopped before it had a model
	}
	if o.models = strings.Join(able(models), " "); o.models == "" {
		fmt.Fprintf(say, "nothing to start, this version lets no model of this pod (%s) search yet.\n", strings.Join(models, " "))
		return nil
	}
	if err := keepPod(ctx, o, say); err != nil {
		fmt.Fprintf(say, "not running: %v. The miner runs without the search.\n", err)
	}
	return nil
}

// withParent ends with ctx, or with the process that started this one: the script of the pod. The kernel has a signal for that, and
// forgets it when a thread takes another number for files (nameless). A script that is not the first process of its container would
// leave the search behind.
func withParent(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := context.WithCancel(ctx)
	parent := os.Getppid()
	go func() {
		look := time.NewTicker(between)
		defer look.Stop()
		for os.Getppid() == parent {
			select {
			case <-ctx.Done():
				return
			case <-look.C:
			}
		}
		stop()
	}()
	return ctx, stop
}

// said marks each line of the search in the log of the pod.
type said struct{ to io.Writer }

func (s said) Write(b []byte) (int, error) {
	if _, err := s.to.Write(append([]byte("[pod] Web search: "), b...)); err != nil {
		return 0, err
	}
	return len(b), nil
}
